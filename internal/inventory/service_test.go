package inventory_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/vaibzvb/InventoryManagment/internal/db"
	"github.com/vaibzvb/InventoryManagment/internal/db/sqlcdb"
	"github.com/vaibzvb/InventoryManagment/internal/domain"
	"github.com/vaibzvb/InventoryManagment/internal/inventory"
)

// startPostgres spins up a fresh Postgres in Docker for one test. testcontainers
// handles teardown. It's slow (~5s cold start), so the test is gated behind
// -short.
func startPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	// testcontainers' Ryuk reaper has an internal data race that trips
	// `-race`; disable it for tests. t.Cleanup below terminates containers
	// directly so Ryuk isn't needed for clean teardown.
	t.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")
	ctx := context.Background()

	pg, err := tcpostgres.RunContainer(ctx,
		testcontainers.WithImage("postgres:16-alpine"),
		tcpostgres.WithDatabase("inventory"),
		tcpostgres.WithUsername("app"),
		tcpostgres.WithPassword("app"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(ctx) })

	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	pool, err := db.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, db.EnsureSchema(ctx, pool))
	return pool
}

// seedProduct inserts a product with a given starting stock and returns its id.
func seedProduct(t *testing.T, pool *pgxpool.Pool, stock int32) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	q := sqlcdb.New(pool)
	p, err := q.CreateProduct(ctx, sqlcdb.CreateProductParams{
		Sku:        "SKU-" + uuid.NewString()[:8],
		Name:       "test product",
		PriceCents: 1999,
	})
	require.NoError(t, err)
	require.NoError(t, q.SeedInventory(ctx, sqlcdb.SeedInventoryParams{
		ProductID: p.ID,
		Stock:     stock,
	}))
	return db.PgToUUID(p.ID)
}

// readStock returns the current stock for a product (read straight from DB,
// bypassing any cache).
func readStock(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) int32 {
	t.Helper()
	row, err := sqlcdb.New(pool).GetInventoryRow(context.Background(), db.UUIDToPg(id))
	require.NoError(t, err)
	return row.Stock
}

// TestReserveStock_NoOversell_UnderConcurrency is the headline test. It fires
// N goroutines that each try to reserve the one remaining unit. Exactly one
// must succeed; the rest must fail with ErrInsufficientStock or ErrContended.
// Final stock must be 0 — overselling would leave it negative, which the DB
// CHECK would also reject, but we assert at the application boundary.
func TestReserveStock_NoOversell_UnderConcurrency(t *testing.T) {
	pool := startPostgres(t)
	pid := seedProduct(t, pool, 1) // one unit, many buyers

	svc := inventory.NewService(pool, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), inventory.DefaultConfig())

	const N = 50
	var successes int64
	var insufficient int64
	var contended int64

	var wg sync.WaitGroup
	start := make(chan struct{}) // release all goroutines at once for maximum collision
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			<-start
			err := svc.ReserveStock(context.Background(), []domain.StockItem{{ProductID: pid, Quantity: 1}})
			switch {
			case err == nil:
				atomic.AddInt64(&successes, 1)
			case errors.Is(err, domain.ErrInsufficientStock):
				atomic.AddInt64(&insufficient, 1)
			case errors.Is(err, domain.ErrContended):
				atomic.AddInt64(&contended, 1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	require.EqualValues(t, 1, successes, "exactly one reservation must win")
	require.EqualValues(t, 0, readStock(t, pool, pid), "final stock must be zero, never negative")
	require.EqualValues(t, N-1, insufficient+contended, "every loser must be insufficient or contended")
	t.Logf("N=%d successes=%d insufficient=%d contended=%d", N, successes, insufficient, contended)
}

// TestReserveStock_PartialReservation_LeavesNoSideEffects asserts atomicity
// across lines: if any line is insufficient, no stock anywhere is decremented.
func TestReserveStock_PartialReservation_LeavesNoSideEffects(t *testing.T) {
	pool := startPostgres(t)
	a := seedProduct(t, pool, 10) // plenty
	b := seedProduct(t, pool, 0)  // none

	svc := inventory.NewService(pool, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), inventory.DefaultConfig())
	err := svc.ReserveStock(context.Background(), []domain.StockItem{
		{ProductID: a, Quantity: 1},
		{ProductID: b, Quantity: 1},
	})
	require.ErrorIs(t, err, domain.ErrInsufficientStock)
	require.EqualValues(t, 10, readStock(t, pool, a), "product A stock must be untouched after rollback")
	require.EqualValues(t, 0, readStock(t, pool, b))
}

// TestReserveStock_SequentialBuys_ConsumesAll verifies the happy path and
// that version increments each successful reservation.
func TestReserveStock_SequentialBuys_ConsumesAll(t *testing.T) {
	pool := startPostgres(t)
	pid := seedProduct(t, pool, 3)

	svc := inventory.NewService(pool, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), inventory.DefaultConfig())
	for i := 0; i < 3; i++ {
		require.NoError(t, svc.ReserveStock(context.Background(),
			[]domain.StockItem{{ProductID: pid, Quantity: 1}}))
	}
	require.ErrorIs(t,
		svc.ReserveStock(context.Background(), []domain.StockItem{{ProductID: pid, Quantity: 1}}),
		domain.ErrInsufficientStock,
	)
	require.EqualValues(t, 0, readStock(t, pool, pid))
}

// TestReleaseStock_RestoresInventory covers the compensating action.
func TestReleaseStock_RestoresInventory(t *testing.T) {
	pool := startPostgres(t)
	pid := seedProduct(t, pool, 5)

	svc := inventory.NewService(pool, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), inventory.DefaultConfig())
	require.NoError(t, svc.ReserveStock(context.Background(), []domain.StockItem{{ProductID: pid, Quantity: 3}}))
	require.EqualValues(t, 2, readStock(t, pool, pid))
	require.NoError(t, svc.ReleaseStock(context.Background(), []domain.StockItem{{ProductID: pid, Quantity: 3}}))
	require.EqualValues(t, 5, readStock(t, pool, pid))
}
