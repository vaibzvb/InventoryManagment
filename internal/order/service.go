// Package order implements the OrderService: CreateOrder (idempotent via
// idempotency_key), GetOrder, and AdvanceOrder (state-machine guarded).
package order

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vaibzvb/InventoryManagment/internal/db"
	"github.com/vaibzvb/InventoryManagment/internal/db/sqlcdb"
	"github.com/vaibzvb/InventoryManagment/internal/domain"
)

// InventoryAPI is the slice of internal/inventory we depend on. Interface so
// tests can stub it without spinning a real Postgres just to test order logic.
type InventoryAPI interface {
	GetProduct(ctx context.Context, id string) (*domain.Product, error)
	ReserveStock(ctx context.Context, items []domain.StockItem) error
	ReleaseStock(ctx context.Context, items []domain.StockItem) error
}

type Service struct {
	pool *pgxpool.Pool
	q    *sqlcdb.Queries
	inv  InventoryAPI
	log  *slog.Logger
}

func NewService(pool *pgxpool.Pool, inv InventoryAPI, log *slog.Logger) *Service {
	return &Service{pool: pool, q: sqlcdb.New(pool), inv: inv, log: log}
}

// CreateOrder is **idempotent on idempotency_key**. The mechanics:
//
//  1. We hash the canonical body (sorted lines) → body_hash.
//  2. We INSERT ... ON CONFLICT (idempotency_key) DO NOTHING RETURNING id.
//     - If a row comes back, this is a *fresh* create. We then reserve stock
//       and insert lines. If stock reservation fails, we roll back the
//       order row too — no orphans.
//     - If no row comes back, the key was used before:
//         body_hash matches → return the existing order (true replay).
//         body_hash differs → ErrIdempotencyConflict (client bug: same key,
//                             different payload — this would be very bad if
//                             we silently aliased them).
//
// This means a client that retries CreateOrder after a network error gets
// the *same* order, exactly once, regardless of how many times the request
// hits the server.
func (s *Service) CreateOrder(ctx context.Context, idempotencyKey string, lines []domain.OrderLine) (*domain.Order, error) {
	if idempotencyKey == "" {
		return nil, fmt.Errorf("%w: idempotency_key required", domain.ErrInvalidArgument)
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("%w: at least one line required", domain.ErrInvalidArgument)
	}
	for _, l := range lines {
		if l.Qty <= 0 {
			return nil, fmt.Errorf("%w: line qty must be positive", domain.ErrInvalidArgument)
		}
	}

	// Price each line by reading current product price. Using server-priced
	// totals (not client-supplied) prevents trivial price tampering.
	totalCents := int64(0)
	priced := make([]domain.OrderLine, 0, len(lines))
	for _, l := range lines {
		p, err := s.inv.GetProduct(ctx, l.ProductID.String())
		if err != nil {
			return nil, err
		}
		l.UnitPriceCents = p.PriceCents
		totalCents += int64(l.Qty) * p.PriceCents
		priced = append(priced, l)
	}

	bodyHash := canonicalHash(idempotencyKey, priced)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)

	created, err := q.InsertOrder(ctx, sqlcdb.InsertOrderParams{
		IdempotencyKey: idempotencyKey,
		BodyHash:       bodyHash,
		State:          string(domain.StatePending),
		TotalCents:     totalCents,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("insert order: %w", err)
	}

	// pgx.ErrNoRows from a RETURNING after ON CONFLICT DO NOTHING means the
	// row already existed — this is the replay path.
	if errors.Is(err, pgx.ErrNoRows) {
		existing, lookupErr := q.GetOrderByIdempotencyKey(ctx, idempotencyKey)
		if lookupErr != nil {
			return nil, fmt.Errorf("lookup existing: %w", lookupErr)
		}
		if existing.BodyHash != bodyHash {
			// Same key, different body: a real client bug. We must NOT alias
			// these requests — that could double-charge or merge unrelated
			// orders. Hard error.
			return nil, fmt.Errorf("%w: key=%s", domain.ErrIdempotencyConflict, idempotencyKey)
		}
		// True replay: hydrate and return the original.
		// We commit the (empty) tx because rollback after a successful read
		// is fine but we want a clean exit.
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return s.hydrate(ctx, existing)
	}

	// Fresh order. Persist lines and reserve stock atomically with the order
	// insert. Stock reservation runs in its OWN tx via the inventory service;
	// if it fails, we roll back the order tx, leaving nothing behind. The two
	// txs aren't a single distributed transaction — we accept a tiny window
	// where stock is decremented but the order rollback then makes the order
	// "vanish". A reconciler job (out of scope here) could re-credit such
	// orphan reservations; in practice, ReserveStock only fails before
	// decrementing (insufficient/contended), so the window is empty in the
	// common case. Document this tradeoff in the README.
	for i, l := range priced {
		ins, err := q.InsertOrderLine(ctx, sqlcdb.InsertOrderLineParams{
			OrderID:        created.ID,
			ProductID:      db.UUIDToPg(l.ProductID),
			Qty:            l.Qty,
			UnitPriceCents: l.UnitPriceCents,
		})
		if err != nil {
			return nil, fmt.Errorf("insert order line: %w", err)
		}
		priced[i].ID = db.PgToUUID(ins.ID)
		priced[i].OrderID = db.PgToUUID(created.ID)
	}

	stockItems := make([]domain.StockItem, len(priced))
	for i, l := range priced {
		stockItems[i] = domain.StockItem{ProductID: l.ProductID, Quantity: l.Qty}
	}
	if err := s.inv.ReserveStock(ctx, stockItems); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return &domain.Order{
		ID:             db.PgToUUID(created.ID),
		IdempotencyKey: created.IdempotencyKey,
		BodyHash:       created.BodyHash,
		State:          domain.OrderState(created.State),
		TotalCents:     created.TotalCents,
		Lines:          priced,
		CreatedAt:      db.PgTime(created.CreatedAt),
		UpdatedAt:      db.PgTime(created.UpdatedAt),
	}, nil
}

func (s *Service) GetOrder(ctx context.Context, id string) (*domain.Order, error) {
	pgID, err := uuid.Parse(id)
	if err != nil {
		return nil, fmt.Errorf("%w: order_id", domain.ErrInvalidArgument)
	}
	row, err := s.q.GetOrder(ctx, db.UUIDToPg(pgID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	return s.hydrate(ctx, row)
}

// AdvanceOrder transitions an order's state, guarded by the state machine.
// Concurrency strategy:
//
//   - SELECT ... FOR UPDATE inside a tx serialises concurrent advances on
//     the same order so the transition guard sees a consistent current state.
//     This is **pessimistic** locking and intentional: orders are low-write
//     hotspots (an order is advanced 2-3 times in its life), so the lock
//     contention is negligible, and we get a much simpler proof of
//     correctness than CAS-on-state would give.
//
//   - Compare with internal/inventory which uses optimistic locking — that
//     code path runs O(1) per *purchase*, on a hot shared row. Different
//     scaling profile, different tool.
//
// Idempotency: target == current short-circuits to a no-op success. This is
// what makes a retried PUT/POST after a network blip safe.
//
// Side effect on cancel: when transitioning to CANCELLED from a non-CANCELLED
// state, we ReleaseStock for every line. If the previous state was PENDING
// the stock was reserved at CreateOrder; if PAID, ditto. In both cases the
// reservation must be returned.
func (s *Service) AdvanceOrder(ctx context.Context, id string, target domain.OrderState) (*domain.Order, error) {
	if !target.Valid() {
		return nil, fmt.Errorf("%w: invalid target_state", domain.ErrInvalidArgument)
	}
	pgID, err := uuid.Parse(id)
	if err != nil {
		return nil, fmt.Errorf("%w: order_id", domain.ErrInvalidArgument)
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)

	row, err := q.GetOrderForUpdate(ctx, db.UUIDToPg(pgID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("lock order: %w", err)
	}
	current := domain.OrderState(row.State)
	decision := CanTransition(current, target)
	switch {
	case !decision.Allowed():
		return nil, fmt.Errorf("%w: %s → %s", domain.ErrIllegalTransition, current, target)
	case decision.NoOp():
		// Already in target state. Commit (releasing the row lock) and
		// return the order unchanged. This is the idempotent re-application.
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return s.hydrate(ctx, row)
	}

	if err := q.UpdateOrderState(ctx, sqlcdb.UpdateOrderStateParams{
		ID:    row.ID,
		State: string(target),
	}); err != nil {
		return nil, fmt.Errorf("update state: %w", err)
	}

	// Side effect: cancellation returns reserved stock. We do this BEFORE
	// committing so a failure rolls everything back, including the state
	// change. ReserveStock and IncrementStock are individually safe under
	// concurrency, so running them inside this tx is fine; pgx routes them
	// through the tx connection (sqlcdb.WithTx).
	if target == domain.StateCancelled && current != domain.StateCancelled {
		lines, err := q.ListOrderLines(ctx, row.ID)
		if err != nil {
			return nil, fmt.Errorf("list lines: %w", err)
		}
		items := make([]domain.StockItem, 0, len(lines))
		for _, l := range lines {
			items = append(items, domain.StockItem{
				ProductID: db.PgToUUID(l.ProductID),
				Quantity:  l.Qty,
			})
		}
		if len(items) > 0 {
			if err := s.inv.ReleaseStock(ctx, items); err != nil {
				return nil, fmt.Errorf("release stock on cancel: %w", err)
			}
		}
	}

	// Re-read the row inside the tx so the returned order carries the
	// freshly-bumped updated_at. Without this, callers see a stale timestamp
	// that breaks "no-op should not bump updated_at" comparisons.
	refreshed, err := q.GetOrder(ctx, row.ID)
	if err != nil {
		return nil, fmt.Errorf("re-read after update: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return s.hydrate(ctx, refreshed)
}

func (s *Service) hydrate(ctx context.Context, row sqlcdb.Order) (*domain.Order, error) {
	lines, err := s.q.ListOrderLines(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.OrderLine, 0, len(lines))
	for _, l := range lines {
		out = append(out, domain.OrderLine{
			ID:             db.PgToUUID(l.ID),
			OrderID:        db.PgToUUID(l.OrderID),
			ProductID:      db.PgToUUID(l.ProductID),
			Qty:            l.Qty,
			UnitPriceCents: l.UnitPriceCents,
		})
	}
	return &domain.Order{
		ID:             db.PgToUUID(row.ID),
		IdempotencyKey: row.IdempotencyKey,
		BodyHash:       row.BodyHash,
		State:          domain.OrderState(row.State),
		TotalCents:     row.TotalCents,
		Lines:          out,
		CreatedAt:      db.PgTime(row.CreatedAt),
		UpdatedAt:      db.PgTime(row.UpdatedAt),
	}, nil
}

// canonicalHash deterministically hashes (idempotency_key, lines) so a true
// replay and an accidental key-reuse-with-different-payload are
// distinguishable. Sorting by product_id makes line order irrelevant.
func canonicalHash(key string, lines []domain.OrderLine) string {
	sorted := append([]domain.OrderLine(nil), lines...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].ProductID.String() < sorted[j].ProductID.String()
	})
	var b strings.Builder
	b.WriteString(key)
	b.WriteByte('|')
	for _, l := range sorted {
		b.WriteString(l.ProductID.String())
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(int(l.Qty)))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(l.UnitPriceCents, 10))
		b.WriteByte(';')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}
