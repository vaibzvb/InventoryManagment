// Package cache implements the read-through Redis cache for products.
//
// # Caching strategy: read-through + invalidate-on-write
//
// Read path (GetProduct):
//
//	1. Try Redis. Hit → return.
//	2. Miss → read Postgres, populate Redis with TTL, return.
//
// Write path (ReserveStock, ReleaseStock, product updates):
//
//	1. Mutate Postgres (source of truth).
//	2. DELETE the cache key (do NOT write the new value back).
//
// Why delete-on-write, not write-through?
//
//   - Two concurrent writes can race the cache-fill: writer A writes v1 to PG,
//     writer B writes v2 to PG and then to cache; A then writes v1 to cache,
//     overwriting the newer value. Delete-on-write doesn't have this race
//     because the next reader simply re-populates from the (already-consistent)
//     DB.
//   - Cheaper writes (one DEL vs. SERIALIZE + SET).
//
// # Staleness budget
//
// A `GetProduct` may return a snapshot up to `TTL` old (default 60s) and may
// also briefly show "yesterday's" stock immediately after a write, between the
// PG commit and the cache delete landing (typically <1ms; bounded by Redis
// round-trip). For *browsing* product pages this is fine.
//
// For *ordering* we never trust the cached stock — `inventory.ReserveStock`
// re-reads inside its CAS loop. The cache is a UX accelerant for read-mostly
// endpoints, not the system of record. This separation is what makes the
// design correct under concurrency: the cache can lie, but only about
// "approximate" quantities that aren't load-bearing.
package cache

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/vaibzvb/InventoryManagment/internal/domain"
)

const productKeyPrefix = "product:"

type ProductCache struct {
	rdb *redis.Client
	ttl time.Duration
	log *slog.Logger
}

func NewProductCache(rdb *redis.Client, ttl time.Duration, log *slog.Logger) *ProductCache {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	return &ProductCache{rdb: rdb, ttl: ttl, log: log}
}

func productKey(id string) string { return productKeyPrefix + id }

// GetProduct returns (product, true) on hit, (nil, false) on miss or any
// error. A cache failure must never break the request — it's a read-through
// optimisation, not a correctness mechanism.
func (c *ProductCache) GetProduct(ctx context.Context, id string) (*domain.Product, bool) {
	if c == nil || c.rdb == nil {
		return nil, false
	}
	raw, err := c.rdb.Get(ctx, productKey(id)).Bytes()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			c.log.Warn("redis get failed; falling back to db", "err", err, "key", id)
		}
		return nil, false
	}
	var p domain.Product
	if err := json.Unmarshal(raw, &p); err != nil {
		c.log.Warn("malformed cache entry; evicting", "err", err, "key", id)
		_ = c.rdb.Del(ctx, productKey(id)).Err()
		return nil, false
	}
	return &p, true
}

// SetProduct populates the cache. Failures are logged and swallowed.
func (c *ProductCache) SetProduct(ctx context.Context, p *domain.Product) {
	if c == nil || c.rdb == nil || p == nil {
		return
	}
	raw, err := json.Marshal(p)
	if err != nil {
		c.log.Warn("marshal cache entry failed", "err", err)
		return
	}
	if err := c.rdb.Set(ctx, productKey(p.ID.String()), raw, c.ttl).Err(); err != nil {
		c.log.Warn("redis set failed", "err", err, "key", p.ID.String())
	}
}

// InvalidateProduct deletes the cached entry. Called on every write that
// could change the product's visible state (stock changes, price updates).
func (c *ProductCache) InvalidateProduct(ctx context.Context, id string) {
	if c == nil || c.rdb == nil {
		return
	}
	if err := c.rdb.Del(ctx, productKey(id)).Err(); err != nil {
		c.log.Warn("redis del failed", "err", err, "key", id)
	}
}

// Open builds a Redis client from a redis://… URL or host:port.
func Open(ctx context.Context, addr string) (*redis.Client, error) {
	opts, err := redis.ParseURL(addr)
	if err != nil {
		opts = &redis.Options{Addr: addr}
	}
	rdb := redis.NewClient(opts)
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		_ = rdb.Close()
		return nil, err
	}
	return rdb, nil
}
