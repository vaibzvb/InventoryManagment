# Inventory & Order Backend (Go)

A production-style e-commerce backend in Go. Three load-bearing engineering stories:

1. **Optimistic-lock CAS prevents overselling** under concurrent demand.
2. **An idempotent order state machine** makes retries and double-submits safe.
3. **Containerized + observable**: one-command `docker compose up`, gRPC + REST, Prometheus metrics, Grafana dashboard.

---

## Quick start

```bash
# Run the full stack (app + postgres + redis + prometheus + grafana):
make run                  # docker compose up --build

# In another terminal: tail logs / hit the API
make logs
curl http://localhost:8080/healthz

# Lint, test (with race detector), build:
make test                 # spins up testcontainers
make lint
make build

# Regenerate gRPC + sqlc Go code from proto/SQL:
make tools                # one-time: installs buf, sqlc, migrate, protoc plugins
make generate

# Run the overselling load test:
PRODUCT_ID=<uuid> make load
```

After `make run`, services are reachable at:

| Service          | URL/Port                                |
| ---------------- | --------------------------------------- |
| **Demo UI**      | **http://localhost:8501 (Streamlit)**   |
| REST API         | http://localhost:8080/v1                |
| gRPC             | localhost:9090                          |
| /metrics         | http://localhost:9091/metrics           |
| Prometheus       | http://localhost:9095                   |
| Grafana          | http://localhost:3000 (anonymous Admin) |

The Streamlit UI (in `web/`) is a thin demo client. Three tabs:

1. **Products** — list/seed/add products, see live stock.
2. **Place order** — buy, watch the order state advance; try a double-submit (idempotent no-op) or an illegal transition.
3. **🔥 Overselling demo** — fire N concurrent reservations against `stock=1`; the UI charts the outcome. **Exactly one** must succeed — this is the visual proof that the CAS retry loop works.

---

## Architecture

```mermaid
flowchart LR
  client[Client]
  rest[REST gateway<br/>:8080]
  grpc[gRPC server<br/>:9090]
  inv[InventoryService<br/>+ CAS retry loop]
  ord[OrderService<br/>+ state machine]
  cache[(Redis<br/>product cache)]
  pg[(Postgres<br/>source of truth)]
  prom[(Prometheus)]
  graf[Grafana]

  client -- HTTP/JSON --> rest
  client -- gRPC --> grpc
  rest --> grpc
  grpc --> inv
  grpc --> ord
  ord --> inv
  inv -. read-through .-> cache
  inv --> pg
  ord --> pg
  grpc -- /metrics --> prom
  prom --> graf
```

Layered as **clean/hexagonal**:

- `cmd/server` — composition root only.
- `internal/domain` — pure types + sentinel errors. No I/O.
- `internal/inventory`, `internal/order` — application services. Talk to repos via interfaces.
- `internal/db/sqlcdb` — sqlc-generated persistence adapter.
- `internal/cache` — Redis read-through cache.
- `internal/transport/{grpcserver,httpgateway}` — protocol adapters.
- `internal/observability` — slog + Prometheus interceptors.
- `api/proto/v1` — `.proto` source of truth. `gen/go/v1` is committed generated output.

---

## The three resume-defensible cores

### 1. Optimistic locking prevents overselling

Hot inventory rows can't tolerate `SELECT FOR UPDATE` — one buyer would serialise every other buyer behind a row lock and collapse throughput to `O(1/latency)`. We use **optimistic concurrency control** instead:

```go
// internal/inventory/service.go (excerpt — full version is heavily commented)
for attempt := 0; attempt < cfg.MaxAttempts; attempt++ {
    row := SELECT stock, version FROM inventory_items WHERE product_id=$1
    if row.stock < qty { return ErrInsufficientStock }
    n := UPDATE inventory_items
         SET   stock=stock-qty, version=version+1
         WHERE product_id=$1 AND version=$row.version AND stock >= $qty
    if n == 1 { return nil }           // CAS won
    sleepFullJitterBackoff(attempt)    // CAS lost — retry
}
return ErrContended
```

**Why this is correct:** the `WHERE version=$old` filter is atomic with the update — Postgres guarantees at-most-one writer wins for any given `(product_id, version)` pair. Losers see `n=0` and retry; only one goroutine ever decrements stock at a given version.

**Belt-and-suspenders:** the schema has `CHECK (stock >= 0)`. Even if the app had a bug, the DB physically cannot store negative stock.

**Backoff policy:** full-jitter exponential (Marc Brooker / AWS Architecture Blog 2015) — de-synchronises the herd; without jitter contending goroutines wake at the same instant and immediately collide again.

The concurrency test (`internal/inventory/service_test.go::TestReserveStock_NoOversell_UnderConcurrency`):

> 50 goroutines race to buy the last unit. Assert: **exactly one** success; the other 49 fail with `INSUFFICIENT_STOCK` or `CONTENDED`; final stock is `0`, never negative. Runs under `go test -race`.

### 2. Idempotent order state machine

```mermaid
stateDiagram-v2
    [*]      --> PENDING
    PENDING  --> PAID
    PENDING  --> CANCELLED
    PAID     --> SHIPPED
    PAID     --> CANCELLED
    SHIPPED  --> [*]
    CANCELLED --> [*]
```

Rules (`internal/order/statemachine.go`):

1. Only the transitions in the diagram are legal. Anything else is `ErrIllegalTransition` (permanent client error — do not retry).
2. **Same-state transitions are no-ops**, not errors. `AdvanceOrder(order_id, PAID)` called twice on an already-`PAID` order is idempotent.
3. Concurrent advances on the same order are serialised by `SELECT … FOR UPDATE` inside the tx — pessimistic locking is the right tool here because orders are low-write hotspots (2–3 advances per lifetime). Compare with the inventory path which is read-heavy on a hot row and uses CAS.

**`CreateOrder` idempotency by `idempotency_key`:**

- `INSERT ... ON CONFLICT (idempotency_key) DO NOTHING RETURNING id` in one round trip.
- If the row already exists, we look it up and compare `body_hash`:
  - **match** → return the original order (true replay).
  - **mismatch** → `ErrIdempotencyConflict` (client bug: same key, different payload — must never silently merge).

Tests cover legal transitions, illegal transitions, double-submits, idempotent cancel, concurrent replays (`TestCreateOrder_ConcurrentReplaysAreSafe`).

### 3. Caching strategy — read-through + invalidate-on-write

| Path        | Strategy                                                                                                            |
| ----------- | ------------------------------------------------------------------------------------------------------------------- |
| `GetProduct` | Try Redis. Miss → Postgres → populate Redis with 60s TTL.                                                          |
| Writes      | Mutate Postgres first (source of truth), then **DELETE** the cache key (do not write-through).                      |
| Stock reads on the order path | **Never** trust cache — `ReserveStock` re-reads stock+version inside the CAS loop. Cache is for browse/listing UX only. |

**Why delete-on-write, not write-through?** Two concurrent writers can interleave their cache writes and leave stale data:

```
T1: PG write v1   →   PG write v2 (T2)  →  cache=v2 (T2)  →  cache=v1 (T1)  ❌
```

Delete-on-write avoids this — the next reader re-populates from the (already-consistent) DB.

**Staleness budget.** `GetProduct` can return up to 60s old. For browsing this is fine. For ordering we don't trust the cache at all: `ReserveStock` always re-reads `(stock, version)` inside the CAS loop, so the cache cannot cause overselling — only stale-looking product prices on a listing page, which a refresh fixes.

---

## API reference

REST routes come from `google.api.http` annotations on the `.proto` files; gRPC is the primary contract, REST is generated.

| Method | Path                                      | gRPC RPC                              |
| ------ | ----------------------------------------- | ------------------------------------- |
| GET    | `/v1/products`                            | `InventoryService.ListProducts`       |
| GET    | `/v1/products/{product_id}`               | `InventoryService.GetProduct`         |
| POST   | `/v1/products`                            | `InventoryService.CreateProduct`      |
| POST   | `/v1/inventory:reserve`                   | `InventoryService.ReserveStock`       |
| POST   | `/v1/inventory:release`                   | `InventoryService.ReleaseStock`       |
| POST   | `/v1/orders`                              | `OrderService.CreateOrder`            |
| GET    | `/v1/orders/{order_id}`                   | `OrderService.GetOrder`               |
| POST   | `/v1/orders/{order_id}:advance`           | `OrderService.AdvanceOrder`           |

Stable error codes returned in `error.code`:

`INSUFFICIENT_STOCK`, `CONTENDED`, `IDEMPOTENCY_CONFLICT`, `ILLEGAL_TRANSITION`, `NOT_FOUND`, `INVALID_ARGUMENT`.

Sample:

```bash
# Create an order (server prices it from current product price):
curl -s -X POST http://localhost:8080/v1/orders \
  -H "Content-Type: application/json" \
  -d '{
        "idempotency_key": "order-42",
        "lines": [{"product_id": "<uuid>", "qty": 2}]
      }'

# Advance it (idempotent — retries are safe):
curl -s -X POST http://localhost:8080/v1/orders/<order_id>:advance \
  -H "Content-Type: application/json" \
  -d '{"target_state": "PAID"}'
```

---

## Tests

`make test` runs everything with `-race`. Concurrency tests use **testcontainers-go** to spin up a fresh Postgres per package; they're skipped under `-short`.

```bash
make test         # full suite, requires Docker
make test-short   # unit-only (no testcontainers)
```

Key tests to call out:

- `TestReserveStock_NoOversell_UnderConcurrency` — 50 goroutines, 1 unit, exactly 1 wins, final stock = 0.
- `TestReserveStock_PartialReservation_LeavesNoSideEffects` — atomicity across lines.
- `TestCreateOrder_ConcurrentReplaysAreSafe` — same idempotency key, N concurrent requests, exactly one create + N-1 replays returning the same id.
- `TestAdvanceOrder_LegalTransitionsAndIdempotency` — same-state advance is a no-op, not an error.
- `TestAdvanceOrder_CancelReleasesStock` + idempotent cancel does not double-release.

---

## Observability

- **Structured logging** with `log/slog` (JSON by default; `LOG_FORMAT=text` for local).
- **Prometheus** metrics on `:9091/metrics`:
  - `inventory_grpc_requests_total{method,code}` and `inventory_grpc_request_duration_seconds_bucket{method}` (histogram).
  - `inventory_stock_cas_retries_total` — surface contention.
  - `inventory_order_state_transitions_total{from,to}`.
- **Grafana** dashboard provisioned from `deploy/docker/grafana/dashboards/inventory.json`. Visit http://localhost:3000.
- **Probes**: `/healthz` (liveness — process is up) and `/readyz` (readiness — db is reachable).

> _Grafana screenshot placeholder — fill after a real load run._
>
> ![Grafana dashboard](docs/grafana-screenshot.png)

---

## Deployment

- **docker-compose** (`make run`): full local stack.
- **Kubernetes** (`make k8s-deploy`): apply `deploy/k8s/`. Includes Deployment (2 replicas), Service, ConfigMap, Secret, HPA (CPU-based, 2–10 replicas), and liveness/readiness probes.
- **CI** (`.github/workflows/ci.yml`): lint (golangci-lint) → `go test -race` → build → on `main`, build & push Docker image to GHCR.

---

## Load testing

`loadtest/overselling.js` is a k6 script that fires N virtual users at the reservation endpoint for a single product whose stock is `1`. Thresholds **fail the run** unless exactly one VU succeeds and there are zero unexpected (5xx) responses.

```bash
# 1. seed a product with stock=1 (psql against the compose postgres):
make run-detached
docker compose -f deploy/compose/docker-compose.yml exec postgres \
  psql -U app -d inventory -c "
    INSERT INTO products(sku,name,price_cents) VALUES('SKU-RACE','race',1999) RETURNING id;
  "
docker compose -f deploy/compose/docker-compose.yml exec postgres \
  psql -U app -d inventory -c "
    INSERT INTO inventory_items(product_id,stock) SELECT id,1 FROM products WHERE sku='SKU-RACE';
  "

# 2. run the script
PRODUCT_ID=<paste-uuid> make load
```

> **Numbers are placeholders until you run it on your machine — do not commit fabricated load results.**
>
> ```
> Successes:           1   (target: exactly 1)
> Insufficient stock:  __  (clean rejections)
> Contended:           __  (clean rejections)
> Unexpected (5xx):    0   (must be 0)
> p95 latency:         __ ms
> p99 latency:         __ ms
> ```

---

## Layout

```
cmd/server/                  composition root (main.go)
internal/
  config/                    env-based config
  domain/                    pure types, sentinel errors
  inventory/                 ReserveStock + CAS retry loop (commented)
  order/                     state machine + idempotency
  cache/                     Redis read-through cache
  db/                        pgx pool + embedded migrator + sqlc-generated code
  observability/             slog + Prometheus interceptors
  transport/grpcserver/      proto ↔ domain adapters
  transport/httpgateway/     REST gateway via grpc-gateway
api/proto/v1/                .proto source of truth
gen/go/v1/                   generated pb.go, _grpc.pb.go, .pb.gw.go (committed)
internal/db/migrations/      golang-migrate SQL files (embedded too)
queries/                     sqlc query files
web/                         Streamlit demo UI (Python)
deploy/
  docker/Dockerfile          multi-stage, distroless final
  docker/prometheus.yml      scrape config
  docker/grafana/            provisioned datasource + dashboard
  compose/docker-compose.yml app + pg + redis + prom + grafana + web
  k8s/                       Deployment, Service, ConfigMap, Secret, HPA
loadtest/                    k6 scripts
.github/workflows/ci.yml     lint + test -race + build + docker
Makefile                     proto, run, test, load, k8s-deploy
```

---

## What an interviewer should ask, and what to answer

| Question                                                                 | Where to look                                  |
| ------------------------------------------------------------------------ | ---------------------------------------------- |
| "Show me where overselling is prevented."                                | `internal/inventory/service.go::reserveOne`    |
| "Why optimistic locking instead of SELECT FOR UPDATE?"                   | comments above `reserveOne` and in this README |
| "Prove your CAS loop is correct under concurrency."                      | `service_test.go::TestReserveStock_NoOversell_UnderConcurrency` |
| "How is the state machine encoded?"                                      | `internal/order/statemachine.go`               |
| "What if a client calls AdvanceOrder twice?"                             | `CanTransition` → `NoOp` branch                |
| "What if a CreateOrder is retried after a network blip?"                 | `internal/order/service.go::CreateOrder` (replay path) |
| "What if a CreateOrder reuses an idempotency key with a different body?" | `ErrIdempotencyConflict`                       |
| "How does the cache interact with stock reservations?"                   | the "Caching strategy" section above           |
