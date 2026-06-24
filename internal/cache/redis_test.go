package cache_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/vaibzvb/InventoryManagment/internal/cache"
	"github.com/vaibzvb/InventoryManagment/internal/domain"
)

func TestProductCache_RoundTripAndInvalidate(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	t.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")
	ctx := context.Background()
	c, err := tcredis.RunContainer(ctx,
		testcontainers.WithImage("redis:7-alpine"),
		testcontainers.WithWaitStrategy(wait.ForLog("Ready to accept connections").WithStartupTimeout(30*time.Second)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Terminate(ctx) })

	addr, err := c.ConnectionString(ctx)
	require.NoError(t, err)
	rdb, err := cache.Open(ctx, addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rdb.Close() })

	pc := cache.NewProductCache(rdb, 30*time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := &domain.Product{ID: uuid.New(), SKU: "A", Name: "n", PriceCents: 100, Stock: 5}

	_, ok := pc.GetProduct(ctx, p.ID.String())
	require.False(t, ok, "cold cache must miss")

	pc.SetProduct(ctx, p)
	got, ok := pc.GetProduct(ctx, p.ID.String())
	require.True(t, ok)
	require.Equal(t, p.SKU, got.SKU)
	require.Equal(t, p.Stock, got.Stock)

	pc.InvalidateProduct(ctx, p.ID.String())
	_, ok = pc.GetProduct(ctx, p.ID.String())
	require.False(t, ok, "invalidated key must miss")
}
