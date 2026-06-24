// Package inventory implements the InventoryService. The defining piece is
// ReserveStock: a compare-and-set retry loop that prevents overselling under
// concurrent demand without holding row locks.
package inventory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vaibzvb/InventoryManagment/internal/db"
	"github.com/vaibzvb/InventoryManagment/internal/db/sqlcdb"
	"github.com/vaibzvb/InventoryManagment/internal/domain"
)

// ProductCache is the (read-through) cache contract. Defined here as an
// interface so the cache package can implement it without inventory taking
// a dep on Redis directly. nil is a valid value — see NewService.
type ProductCache interface {
	GetProduct(ctx context.Context, id string) (*domain.Product, bool)
	SetProduct(ctx context.Context, p *domain.Product)
	InvalidateProduct(ctx context.Context, id string)
}

// Config tunes the CAS retry loop. Defaults are picked for an interactive
// API: ~25ms worst-case extra latency under heavy contention.
type Config struct {
	MaxAttempts    int           // total CAS attempts before returning ErrContended
	BaseBackoff    time.Duration // base for exponential backoff
	MaxBackoff     time.Duration // ceiling on a single sleep
}

func DefaultConfig() Config {
	return Config{
		MaxAttempts: 8,
		BaseBackoff: 500 * time.Microsecond,
		MaxBackoff:  10 * time.Millisecond,
	}
}

type Service struct {
	pool  *pgxpool.Pool
	q     *sqlcdb.Queries
	cache ProductCache
	log   *slog.Logger
	cfg   Config
	rng   *rand.Rand
}

func NewService(pool *pgxpool.Pool, cache ProductCache, log *slog.Logger, cfg Config) *Service {
	if cfg.MaxAttempts <= 0 {
		cfg = DefaultConfig()
	}
	return &Service{
		pool:  pool,
		q:     sqlcdb.New(pool),
		cache: cache,
		log:   log,
		cfg:   cfg,
		// Process-local PRNG for jitter. Seeded once; we don't need cryptographic
		// randomness, only de-synchronisation across competing goroutines.
		rng: rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

// GetProduct is read-through: check cache, fall back to Postgres, populate
// cache on a hit-miss. See cache package for invalidation semantics.
func (s *Service) GetProduct(ctx context.Context, id string) (*domain.Product, error) {
	if s.cache != nil {
		if p, ok := s.cache.GetProduct(ctx, id); ok {
			return p, nil
		}
	}
	pgID, err := parseUUID(id)
	if err != nil {
		return nil, fmt.Errorf("%w: product_id", domain.ErrInvalidArgument)
	}
	row, err := s.q.GetProduct(ctx, db.UUIDToPg(pgID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	p := &domain.Product{
		ID:         db.PgToUUID(row.ID),
		SKU:        row.Sku,
		Name:       row.Name,
		PriceCents: row.PriceCents,
		Stock:      row.Stock,
		Version:    row.Version,
		CreatedAt:  db.PgTime(row.CreatedAt),
		UpdatedAt:  db.PgTime(row.UpdatedAt),
	}
	if s.cache != nil {
		s.cache.SetProduct(ctx, p)
	}
	return p, nil
}

// ListProducts returns a page of products with their current stock. Reads
// straight from Postgres (not cache) so the displayed stock is fresh —
// this is the listing UX, but cached listings would risk showing sold-out
// items as in-stock and we'd rather pay the DB round trip.
func (s *Service) ListProducts(ctx context.Context, limit, offset int32) ([]domain.Product, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.q.ListProducts(ctx, sqlcdb.ListProductsParams{Limit: limit, Offset: offset})
	if err != nil {
		return nil, err
	}
	out := make([]domain.Product, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.Product{
			ID:         db.PgToUUID(r.ID),
			SKU:        r.Sku,
			Name:       r.Name,
			PriceCents: r.PriceCents,
			Stock:      r.Stock,
			Version:    r.Version,
			CreatedAt:  db.PgTime(r.CreatedAt),
			UpdatedAt:  db.PgTime(r.UpdatedAt),
		})
	}
	return out, nil
}

// CreateProduct inserts a product row and its initial inventory in one tx
// so a successful response always means both exist. Thin admin endpoint;
// production would gate this behind authn/authz.
func (s *Service) CreateProduct(ctx context.Context, sku, name string, priceCents int64, initialStock int32) (*domain.Product, error) {
	if sku == "" || name == "" {
		return nil, fmt.Errorf("%w: sku and name required", domain.ErrInvalidArgument)
	}
	if priceCents < 0 || initialStock < 0 {
		return nil, fmt.Errorf("%w: price and stock must be non-negative", domain.ErrInvalidArgument)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)

	p, err := q.CreateProduct(ctx, sqlcdb.CreateProductParams{
		Sku:        sku,
		Name:       name,
		PriceCents: priceCents,
	})
	if err != nil {
		return nil, fmt.Errorf("create product: %w", err)
	}
	if err := q.SeedInventory(ctx, sqlcdb.SeedInventoryParams{
		ProductID: p.ID,
		Stock:     initialStock,
	}); err != nil {
		return nil, fmt.Errorf("seed inventory: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &domain.Product{
		ID:         db.PgToUUID(p.ID),
		SKU:        p.Sku,
		Name:       p.Name,
		PriceCents: p.PriceCents,
		Stock:      initialStock,
		Version:    0,
		CreatedAt:  db.PgTime(p.CreatedAt),
		UpdatedAt:  db.PgTime(p.UpdatedAt),
	}, nil
}

// ReserveStock decrements stock for every line in `items` atomically, using
// **optimistic locking**: we read each row's (stock, version), compute the
// target, then UPDATE WHERE version=$old. If a concurrent writer already
// bumped version, the UPDATE affects zero rows; we re-read and retry with
// jittered backoff. After N failed attempts we give up with ErrContended.
//
// Why optimistic, not SELECT FOR UPDATE?
//
//   - FOR UPDATE serialises everyone behind one row lock, so throughput on
//     a hot item collapses to O(1/latency). Optimistic locking lets the DB
//     run reservations in parallel; only the loser of a race pays a retry.
//   - The DB's own CHECK (stock >= 0) constraint is a second line of defence:
//     even if a bug let us subtract too much, the row would be rejected.
//
// Why a transaction at all?
//
//   - When the request reserves multiple distinct products, the *set* of
//     decrements must be atomic — either all lines reserve, or none do. We
//     run the loop per-line inside a single tx; on irrecoverable per-line
//     failure we roll the whole thing back, releasing nothing because nothing
//     was committed.
//
// Failure modes the caller can observe:
//
//   - domain.ErrInsufficientStock: a product has < qty stock. Permanent for
//     this call; the client should not retry without restocking.
//   - domain.ErrContended: every CAS attempt lost its race. Transient; a
//     well-behaved client may retry the whole RPC. We expose this as a
//     distinct error so an operator can alert on it (sustained contention =
//     a real production problem, not a logic bug).
func (s *Service) ReserveStock(ctx context.Context, items []domain.StockItem) error {
	if len(items) == 0 {
		return fmt.Errorf("%w: items must not be empty", domain.ErrInvalidArgument)
	}
	for _, it := range items {
		if it.Quantity <= 0 {
			return fmt.Errorf("%w: quantity must be positive", domain.ErrInvalidArgument)
		}
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	// Roll back on any non-nil return; safe even after Commit (becomes a no-op).
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)

	for _, item := range items {
		if err := s.reserveOne(ctx, q, item); err != nil {
			return err
		}
		// Best-effort cache eviction. Stock visible via GetProduct should drop
		// after a successful reservation; doing it inside the tx is fine because
		// a worst-case race (read-old-cache after invalidation) merely returns
		// stale data, never wrong data, and is bounded by TTL.
		if s.cache != nil {
			s.cache.InvalidateProduct(ctx, item.ProductID.String())
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// reserveOne runs the CAS retry loop for a single product. This is the hot
// path of the whole service; understand this and you understand the system.
func (s *Service) reserveOne(ctx context.Context, q *sqlcdb.Queries, item domain.StockItem) error {
	pgID := db.UUIDToPg(item.ProductID)

	for attempt := 0; attempt < s.cfg.MaxAttempts; attempt++ {
		// 1. Read current (stock, version). NOT a locking read — this is the
		//    whole point of optimistic concurrency. Two readers see the same
		//    snapshot and race in step 3; only one wins.
		row, err := q.GetInventoryRow(ctx, pgID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: product %s", domain.ErrNotFound, item.ProductID)
			}
			return fmt.Errorf("read inventory: %w", err)
		}

		// 2. Cheap check: if stock is already short, fail fast. The DB will
		//    also reject the UPDATE thanks to AND stock >= $qty in the WHERE
		//    clause, but doing the check here avoids a wasted round trip and
		//    gives us a clean ErrInsufficientStock vs. the ambiguous "CAS
		//    didn't match" of step 3.
		if row.Stock < item.Quantity {
			return fmt.Errorf("%w: product %s has %d, need %d",
				domain.ErrInsufficientStock, item.ProductID, row.Stock, item.Quantity)
		}

		// 3. The compare-and-set: update iff (version, stock>=qty) still match.
		//    Returns affected-rows; exactly one of:
		//      n == 1 → we won the race; commit and return.
		//      n == 0 → either another tx bumped version (lost race; retry)
		//               or stock fell below qty between read and write
		//               (lost race AND now also insufficient; loop will
		//               re-read and either retry or return ErrInsufficientStock).
		n, err := q.CASDecrementStock(ctx, sqlcdb.CASDecrementStockParams{
			ProductID: pgID,
			Stock:     item.Quantity,
			Version:   row.Version,
		})
		if err != nil {
			return fmt.Errorf("cas decrement: %w", err)
		}
		if n == 1 {
			return nil // success
		}

		// 4. Lost the race. Sleep with full-jitter exponential backoff —
		//    "Exponential Backoff and Jitter" (AWS Architecture Blog, 2015).
		//    Full jitter de-synchronises the herd; without it, contending
		//    goroutines wake at the same time and immediately collide again.
		s.sleepBackoff(ctx, attempt)
		// loop continues; next iteration re-reads and tries again.
	}

	return fmt.Errorf("%w: product %s after %d attempts",
		domain.ErrContended, item.ProductID, s.cfg.MaxAttempts)
}

// sleepBackoff implements full-jitter exponential backoff: pick a uniform
// random sleep in [0, min(maxBackoff, base*2^attempt)]. Returns early if
// ctx is cancelled (so callers waiting on a closed connection don't pay
// the full backoff before erroring).
func (s *Service) sleepBackoff(ctx context.Context, attempt int) {
	ceil := s.cfg.BaseBackoff << attempt
	if ceil > s.cfg.MaxBackoff {
		ceil = s.cfg.MaxBackoff
	}
	d := time.Duration(s.rng.Int63n(int64(ceil) + 1))
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// ReleaseStock returns reserved stock to inventory. Used when an order that
// already reserved stock is cancelled. Idempotency is the caller's problem:
// calling this twice for the same line doubles the credit. In practice
// AdvanceOrder(..., CANCELLED) is wrapped so a redundant cancel doesn't
// release twice (see internal/order).
func (s *Service) ReleaseStock(ctx context.Context, items []domain.StockItem) error {
	if len(items) == 0 {
		return fmt.Errorf("%w: items must not be empty", domain.ErrInvalidArgument)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)

	for _, item := range items {
		if item.Quantity <= 0 {
			return fmt.Errorf("%w: quantity must be positive", domain.ErrInvalidArgument)
		}
		if err := q.IncrementStock(ctx, sqlcdb.IncrementStockParams{
			ProductID: db.UUIDToPg(item.ProductID),
			Stock:     item.Quantity,
		}); err != nil {
			return err
		}
		if s.cache != nil {
			s.cache.InvalidateProduct(ctx, item.ProductID.String())
		}
	}
	return tx.Commit(ctx)
}
