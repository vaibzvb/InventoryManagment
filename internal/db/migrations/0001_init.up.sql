-- Initial schema. The version column on inventory_items is the load-bearing
-- bit: it's what the application CAS-updates to prevent overselling under
-- concurrency. The CHECK (stock >= 0) is the database's hard guarantee that
-- a bug in the application can never produce negative stock.

CREATE EXTENSION IF NOT EXISTS "pgcrypto";

CREATE TABLE products (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    sku         TEXT        NOT NULL UNIQUE,
    name        TEXT        NOT NULL,
    price_cents BIGINT      NOT NULL CHECK (price_cents >= 0),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE inventory_items (
    product_id UUID        PRIMARY KEY REFERENCES products(id) ON DELETE CASCADE,
    stock      INT         NOT NULL CHECK (stock >= 0),
    version    BIGINT      NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE orders (
    id              UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    idempotency_key TEXT        NOT NULL UNIQUE,
    body_hash       TEXT        NOT NULL,
    state           TEXT        NOT NULL CHECK (state IN ('PENDING','PAID','SHIPPED','CANCELLED')),
    total_cents     BIGINT      NOT NULL CHECK (total_cents >= 0),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE order_lines (
    id               UUID    PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id         UUID    NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    product_id       UUID    NOT NULL REFERENCES products(id),
    qty              INT     NOT NULL CHECK (qty > 0),
    unit_price_cents BIGINT  NOT NULL CHECK (unit_price_cents >= 0)
);

CREATE INDEX idx_order_lines_order_id ON order_lines(order_id);
CREATE INDEX idx_orders_state         ON orders(state);
