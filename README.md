# Inventory & Order Backend

A Go backend for products, stock and orders. I built it to work through the problems that show up once real traffic hits an order system: concurrent buyers fighting over the last unit, clients retrying requests, and caches serving stale data.

It exposes gRPC and a generated REST gateway, stores everything in Postgres, caches product reads in Redis, and exports Prometheus metrics. There's also a small Streamlit UI for trying things out.

## Running it

You need Docker.

```bash
make run
```

This starts the service along with Postgres, Redis, Prometheus, Grafana and the demo UI. Once it's up:

- Demo UI: http://localhost:8501
- REST API: http://localhost:8080/v1
- gRPC: localhost:9090
- Metrics: http://localhost:9091/metrics
- Prometheus: http://localhost:9095
- Grafana: http://localhost:3000

`make test` runs the test suite with the race detector. The integration tests use testcontainers, so Docker needs to be running. `make test-short` skips them. `make help` lists the other targets.

## Preventing overselling

If two requests both read `stock = 1` and then both decrement it, you've sold one item twice. The usual fix is `SELECT ... FOR UPDATE`, but on a popular product that makes every buyer wait in line behind a single row lock.

Instead, each inventory row has a `version` column, and a reservation only succeeds if the version hasn't changed since it was read:

```sql
UPDATE inventory_items
SET    stock = stock - $qty, version = version + 1
WHERE  product_id = $id AND version = $seen_version AND stock >= $qty
```

If the update touches zero rows, someone else got there first. The request re-reads the row and tries again, with jittered exponential backoff so the retries don't all collide again. After a fixed number of attempts it gives up with `CONTENDED`. If there's simply not enough stock, it returns `INSUFFICIENT_STOCK`. As a last line of defence, the table has a `CHECK (stock >= 0)` constraint.

The code is in `reserveOne` in `internal/inventory/service.go`. `TestReserveStock_NoOversell_UnderConcurrency` starts 50 goroutines buying the last unit and checks that exactly one succeeds and stock ends at zero.

## Safe retries

`CreateOrder` takes an idempotency key. The order is inserted with `ON CONFLICT (idempotency_key) DO NOTHING`, and a hash of the request body is stored alongside it. If the same key comes in again with the same body, you get the original order back. If the body is different, it fails with `IDEMPOTENCY_CONFLICT`, since that's almost certainly a client bug.

Orders go through a small set of states:

- `PENDING` → `PAID` or `CANCELLED`
- `PAID` → `SHIPPED` or `CANCELLED`

Any other move is rejected with `ILLEGAL_TRANSITION`. Asking for the state an order is already in is a no-op rather than an error, so retrying an `AdvanceOrder` call is safe. Cancelling releases the reserved stock, and cancelling twice doesn't release it twice.

Orders use `SELECT ... FOR UPDATE` while changing state. That's the opposite choice from inventory, but an order only gets written a few times and rarely concurrently, so a plain lock is the simpler option there.

## Caching

`GetProduct` reads through Redis with a 60 second TTL. On writes, the cache entry is deleted rather than updated. Updating it lets two concurrent writers finish in the wrong order and leave the older value cached.

Stock reservations never read from the cache. They always go to Postgres, so a stale cache can make a product page out of date but can't cause an oversell.

## API

| Method | Path | RPC |
|---|---|---|
| GET | `/v1/products` | `InventoryService.ListProducts` |
| GET | `/v1/products/{product_id}` | `InventoryService.GetProduct` |
| POST | `/v1/products` | `InventoryService.CreateProduct` |
| POST | `/v1/inventory:reserve` | `InventoryService.ReserveStock` |
| POST | `/v1/inventory:release` | `InventoryService.ReleaseStock` |
| POST | `/v1/orders` | `OrderService.CreateOrder` |
| GET | `/v1/orders/{order_id}` | `OrderService.GetOrder` |
| POST | `/v1/orders/{order_id}:advance` | `OrderService.AdvanceOrder` |

The REST routes are generated from the `google.api.http` annotations in `api/proto/v1`. Errors include a code in `error.code`: `INSUFFICIENT_STOCK`, `CONTENDED`, `IDEMPOTENCY_CONFLICT`, `ILLEGAL_TRANSITION`, `NOT_FOUND` or `INVALID_ARGUMENT`.

```bash
curl -X POST http://localhost:8080/v1/orders \
  -H "Content-Type: application/json" \
  -d '{"idempotency_key": "order-42", "lines": [{"product_id": "<uuid>", "qty": 2}]}'

curl -X POST "http://localhost:8080/v1/orders/<order_id>:advance" \
  -H "Content-Type: application/json" \
  -d '{"target_state": "PAID"}'
```

## Load test

`loadtest/overselling.js` is a k6 script that sends 50 concurrent reservations (change it with `VUS`) at a product with one unit in stock. The run fails unless exactly one succeeds and nothing returns a 5xx. The demo UI's Products tab can seed a product with stock 1 for this.

```bash
PRODUCT_ID=<uuid> make load
```

## Monitoring

Logs are structured JSON from `log/slog` (set `LOG_FORMAT=text` for local use). The metrics worth watching are `inventory_stock_cas_retries_total`, which shows how much contention there is, and `inventory_order_state_transitions_total`. There are also request counts and latency histograms per RPC. Grafana comes with a dashboard already set up. `/healthz` and `/readyz` are on port 8080.

## Configuration

Everything is set through environment variables. The defaults work with `make run`.

| Variable | Default |
|---|---|
| `POSTGRES_DSN` | `postgres://app:app@localhost:5432/inventory?sslmode=disable` |
| `REDIS_ADDR` | `redis://localhost:6379/0` |
| `GRPC_ADDR`, `HTTP_ADDR`, `METRICS_ADDR` | `:9090`, `:8080`, `:9091` |
| `CACHE_TTL` | `60s` |
| `RUN_MIGRATIONS` | `true` |
| `LOG_LEVEL`, `LOG_FORMAT` | `info`, `json` |

## Deployment

`deploy/k8s/` has manifests for a two-replica Deployment with health probes, a Service, a ConfigMap, a Secret and a CPU-based autoscaler (2 to 10 pods). The Docker image is a multi-stage build on a distroless base.

CI runs golangci-lint and the race-enabled tests, builds the binary, and on `main` pushes the image to GHCR.

## Project layout

```text
cmd/server/              entry point, wires everything together
internal/domain/         types and errors, no I/O
internal/inventory/      stock reservation
internal/order/          order service and state machine
internal/cache/          Redis cache
internal/db/             connection pool, migrations, sqlc-generated queries
internal/transport/      gRPC handlers and REST gateway
internal/observability/  logging and metrics
api/proto/v1/            protobuf definitions
gen/go/v1/               generated code (committed, so a plain go build works)
queries/                 SQL for sqlc
web/                     Streamlit demo UI
loadtest/                k6 scripts
deploy/                  Docker, Compose and Kubernetes files
```

If you change a `.proto` file or a query, run `make tools` once and then `make generate`.
