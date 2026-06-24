-- name: GetOrderByIdempotencyKey :one
SELECT id, idempotency_key, body_hash, state, total_cents, created_at, updated_at
FROM orders
WHERE idempotency_key = $1;

-- name: GetOrder :one
SELECT id, idempotency_key, body_hash, state, total_cents, created_at, updated_at
FROM orders
WHERE id = $1;

-- name: GetOrderForUpdate :one
-- Used by AdvanceOrder. SELECT FOR UPDATE serialises concurrent advances on
-- the same order, so the transition guard sees a consistent current state.
SELECT id, idempotency_key, body_hash, state, total_cents, created_at, updated_at
FROM orders
WHERE id = $1
FOR UPDATE;

-- name: InsertOrder :one
-- ON CONFLICT DO NOTHING + RETURNING gives us "insert iff not exists" in a
-- single round trip. If no row is returned, the caller looks up the existing
-- order by idempotency_key and decides replay vs. conflict by body_hash.
INSERT INTO orders (idempotency_key, body_hash, state, total_cents)
VALUES ($1, $2, $3, $4)
ON CONFLICT (idempotency_key) DO NOTHING
RETURNING id, idempotency_key, body_hash, state, total_cents, created_at, updated_at;

-- name: InsertOrderLine :one
INSERT INTO order_lines (order_id, product_id, qty, unit_price_cents)
VALUES ($1, $2, $3, $4)
RETURNING id, order_id, product_id, qty, unit_price_cents;

-- name: ListOrderLines :many
SELECT id, order_id, product_id, qty, unit_price_cents
FROM order_lines
WHERE order_id = $1
ORDER BY id;

-- name: UpdateOrderState :exec
UPDATE orders
SET state = $2, updated_at = now()
WHERE id = $1;
