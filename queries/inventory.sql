-- name: GetInventoryRow :one
-- Single read of (stock, version) used by the CAS retry loop. Not FOR UPDATE
-- by design: the whole point of optimistic locking is to NOT hold row locks.
SELECT product_id, stock, version, updated_at
FROM inventory_items
WHERE product_id = $1;

-- name: CASDecrementStock :execrows
-- The atomic compare-and-set. Updates iff version still matches what the
-- caller read; returns the row count, which the service uses to decide
-- success (=1) vs lost-race-retry (=0).
UPDATE inventory_items
SET stock      = stock - $2,
    version    = version + 1,
    updated_at = now()
WHERE product_id = $1
  AND version    = $3
  AND stock     >= $2;

-- name: IncrementStock :exec
-- ReleaseStock path. No CAS needed: incrementing is monotonic and never fails
-- the CHECK (stock >= 0) constraint, so a plain update is correct.
UPDATE inventory_items
SET stock      = stock + $2,
    version    = version + 1,
    updated_at = now()
WHERE product_id = $1;
