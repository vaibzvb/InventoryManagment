package order_test

import (
	"context"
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
	"github.com/vaibzvb/InventoryManagment/internal/order"
)

func startPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	t.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")
	ctx := context.Background()
	pg, err := tcpostgres.RunContainer(ctx,
		testcontainers.WithImage("postgres:16-alpine"),
		tcpostgres.WithDatabase("inventory"),
		tcpostgres.WithUsername("app"),
		tcpostgres.WithPassword("app"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60*time.Second)),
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

func seedProduct(t *testing.T, pool *pgxpool.Pool, stock int32, priceCents int64) uuid.UUID {
	t.Helper()
	q := sqlcdb.New(pool)
	p, err := q.CreateProduct(context.Background(), sqlcdb.CreateProductParams{
		Sku:        "SKU-" + uuid.NewString()[:8],
		Name:       "test",
		PriceCents: priceCents,
	})
	require.NoError(t, err)
	require.NoError(t, q.SeedInventory(context.Background(), sqlcdb.SeedInventoryParams{
		ProductID: p.ID,
		Stock:     stock,
	}))
	return db.PgToUUID(p.ID)
}

func newServices(t *testing.T, pool *pgxpool.Pool) (*inventory.Service, *order.Service) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	inv := inventory.NewService(pool, nil, log, inventory.DefaultConfig())
	ord := order.NewService(pool, inv, log)
	return inv, ord
}

func TestCreateOrder_Success_ReservesStock(t *testing.T) {
	pool := startPostgres(t)
	pid := seedProduct(t, pool, 10, 1500)
	_, ord := newServices(t, pool)

	o, err := ord.CreateOrder(context.Background(), "key-1", []domain.OrderLine{{ProductID: pid, Qty: 3}})
	require.NoError(t, err)
	require.Equal(t, domain.StatePending, o.State)
	require.EqualValues(t, 4500, o.TotalCents)
	require.Len(t, o.Lines, 1)

	row, err := sqlcdb.New(pool).GetInventoryRow(context.Background(), db.UUIDToPg(pid))
	require.NoError(t, err)
	require.EqualValues(t, 7, row.Stock, "stock should have dropped by 3")
}

// TestCreateOrder_Idempotency_SameKeyReturnsSameOrder covers the true-replay
// path: a client retried CreateOrder with identical body; we return the
// original order, charge once, reserve once.
func TestCreateOrder_Idempotency_SameKeyReturnsSameOrder(t *testing.T) {
	pool := startPostgres(t)
	pid := seedProduct(t, pool, 10, 100)
	_, ord := newServices(t, pool)

	a, err := ord.CreateOrder(context.Background(), "dup-key", []domain.OrderLine{{ProductID: pid, Qty: 2}})
	require.NoError(t, err)
	b, err := ord.CreateOrder(context.Background(), "dup-key", []domain.OrderLine{{ProductID: pid, Qty: 2}})
	require.NoError(t, err)

	require.Equal(t, a.ID, b.ID, "replay must return the same order id")

	row, err := sqlcdb.New(pool).GetInventoryRow(context.Background(), db.UUIDToPg(pid))
	require.NoError(t, err)
	require.EqualValues(t, 8, row.Stock, "stock must be reserved exactly once across replays")
}

// TestCreateOrder_IdempotencyConflict catches the dangerous case: same key,
// different payload. We must refuse rather than silently alias unrelated
// requests.
func TestCreateOrder_IdempotencyConflict(t *testing.T) {
	pool := startPostgres(t)
	pidA := seedProduct(t, pool, 10, 100)
	pidB := seedProduct(t, pool, 10, 100)
	_, ord := newServices(t, pool)

	_, err := ord.CreateOrder(context.Background(), "shared-key", []domain.OrderLine{{ProductID: pidA, Qty: 1}})
	require.NoError(t, err)
	_, err = ord.CreateOrder(context.Background(), "shared-key", []domain.OrderLine{{ProductID: pidB, Qty: 1}})
	require.ErrorIs(t, err, domain.ErrIdempotencyConflict)
}

// TestCreateOrder_ConcurrentReplaysAreSafe fires N goroutines with the same
// idempotency key. Exactly one must succeed-as-create; the rest must succeed
// as replays returning the same id; stock must be reserved exactly once.
func TestCreateOrder_ConcurrentReplaysAreSafe(t *testing.T) {
	pool := startPostgres(t)
	pid := seedProduct(t, pool, 10, 100)
	_, ord := newServices(t, pool)

	const N = 20
	var wg sync.WaitGroup
	wg.Add(N)
	ids := make([]uuid.UUID, N)
	var errs int64

	start := make(chan struct{})
	for i := 0; i < N; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			o, err := ord.CreateOrder(context.Background(), "race-key",
				[]domain.OrderLine{{ProductID: pid, Qty: 1}})
			if err != nil {
				atomic.AddInt64(&errs, 1)
				return
			}
			ids[i] = o.ID
		}()
	}
	close(start)
	wg.Wait()

	require.EqualValues(t, 0, errs, "no replay should fail")
	first := ids[0]
	for _, id := range ids {
		require.Equal(t, first, id, "every replay must return the same order id")
	}
	row, err := sqlcdb.New(pool).GetInventoryRow(context.Background(), db.UUIDToPg(pid))
	require.NoError(t, err)
	require.EqualValues(t, 9, row.Stock, "stock must be reserved exactly once across N concurrent replays")
}

func TestAdvanceOrder_LegalTransitionsAndIdempotency(t *testing.T) {
	pool := startPostgres(t)
	pid := seedProduct(t, pool, 10, 100)
	_, ord := newServices(t, pool)
	o, err := ord.CreateOrder(context.Background(), "adv-1", []domain.OrderLine{{ProductID: pid, Qty: 1}})
	require.NoError(t, err)

	o2, err := ord.AdvanceOrder(context.Background(), o.ID.String(), domain.StatePaid)
	require.NoError(t, err)
	require.Equal(t, domain.StatePaid, o2.State)

	// Same transition again is an idempotent no-op, not an error.
	o3, err := ord.AdvanceOrder(context.Background(), o.ID.String(), domain.StatePaid)
	require.NoError(t, err)
	require.Equal(t, domain.StatePaid, o3.State)
	require.Equal(t, o2.UpdatedAt, o3.UpdatedAt, "no-op transition must not bump updated_at")

	o4, err := ord.AdvanceOrder(context.Background(), o.ID.String(), domain.StateShipped)
	require.NoError(t, err)
	require.Equal(t, domain.StateShipped, o4.State)
}

func TestAdvanceOrder_IllegalTransitionRejected(t *testing.T) {
	pool := startPostgres(t)
	pid := seedProduct(t, pool, 10, 100)
	_, ord := newServices(t, pool)
	o, err := ord.CreateOrder(context.Background(), "ill-1", []domain.OrderLine{{ProductID: pid, Qty: 1}})
	require.NoError(t, err)

	// PENDING -> SHIPPED is not legal (must go through PAID).
	_, err = ord.AdvanceOrder(context.Background(), o.ID.String(), domain.StateShipped)
	require.ErrorIs(t, err, domain.ErrIllegalTransition)

	// Stock should still be reserved (no rollback of original reservation).
	row, err := sqlcdb.New(pool).GetInventoryRow(context.Background(), db.UUIDToPg(pid))
	require.NoError(t, err)
	require.EqualValues(t, 9, row.Stock)
}

func TestAdvanceOrder_CancelReleasesStock(t *testing.T) {
	pool := startPostgres(t)
	pid := seedProduct(t, pool, 10, 100)
	_, ord := newServices(t, pool)
	o, err := ord.CreateOrder(context.Background(), "cancel-1", []domain.OrderLine{{ProductID: pid, Qty: 4}})
	require.NoError(t, err)

	row, err := sqlcdb.New(pool).GetInventoryRow(context.Background(), db.UUIDToPg(pid))
	require.NoError(t, err)
	require.EqualValues(t, 6, row.Stock)

	_, err = ord.AdvanceOrder(context.Background(), o.ID.String(), domain.StateCancelled)
	require.NoError(t, err)

	row, err = sqlcdb.New(pool).GetInventoryRow(context.Background(), db.UUIDToPg(pid))
	require.NoError(t, err)
	require.EqualValues(t, 10, row.Stock, "cancel must release reserved stock")

	// Idempotent cancel: calling again is a no-op, does NOT release a second time.
	_, err = ord.AdvanceOrder(context.Background(), o.ID.String(), domain.StateCancelled)
	require.NoError(t, err)
	row, err = sqlcdb.New(pool).GetInventoryRow(context.Background(), db.UUIDToPg(pid))
	require.NoError(t, err)
	require.EqualValues(t, 10, row.Stock, "idempotent cancel must not double-release stock")
}
