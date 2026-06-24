-- name: GetProduct :one
SELECT p.id, p.sku, p.name, p.price_cents, i.stock, i.version, p.created_at, p.updated_at
FROM products p
JOIN inventory_items i ON i.product_id = p.id
WHERE p.id = $1;

-- name: ListProducts :many
SELECT p.id, p.sku, p.name, p.price_cents, i.stock, i.version, p.created_at, p.updated_at
FROM products p
JOIN inventory_items i ON i.product_id = p.id
ORDER BY p.created_at DESC
LIMIT $1 OFFSET $2;

-- name: CreateProduct :one
INSERT INTO products (sku, name, price_cents)
VALUES ($1, $2, $3)
RETURNING id, sku, name, price_cents, created_at, updated_at;

-- name: SeedInventory :exec
INSERT INTO inventory_items (product_id, stock, version)
VALUES ($1, $2, 0);
