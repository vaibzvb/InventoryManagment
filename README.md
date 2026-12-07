<div align="center">

# Inventory & Order Backend

**A production-style e-commerce backend in Go that cannot oversell, even with 50 buyers racing for the last unit.**

[![CI](https://github.com/vaibzvb/InventoryManagment/actions/workflows/ci.yml/badge.svg)](https://github.com/vaibzvb/InventoryManagment/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/Go-1.22-00ADD8?logo=go&logoColor=white)
![gRPC](https://img.shields.io/badge/gRPC-+_REST_gateway-244c5a)
![Postgres](https://img.shields.io/badge/PostgreSQL-source_of_truth-4169E1?logo=postgresql&logoColor=white)
![Redis](https://img.shields.io/badge/Redis-read--through_cache-DC382D?logo=redis&logoColor=white)
![Prometheus](https://img.shields.io/badge/Prometheus-+_Grafana-E6522C?logo=prometheus&logoColor=white)
![Kubernetes](https://img.shields.io/badge/Kubernetes-HPA_ready-326CE5?logo=kubernetes&logoColor=white)

[Quick start](#-quick-start) · [Architecture](#-architecture) · [Design decisions](#-design-decisions) · [API](#-api) · [Testing](#-testing) · [Observability](#-observability)

</div>

---

## ✨ Highlights

| | What | How |
|---|---|---|
| 🔒 | **No overselling under concurrency** | Optimistic-lock compare-and-swap on a `version` column, full-jitter retries, and a `CHECK (stock >= 0)` backstop in the schema |
| 🔁 | **Safe retries and double-submits** | Idempotency keys with body-hash conflict detection, plus an order state machine where same-state transitions are no-ops |
| 📦 | **One command to run, built to be observed** | `make run` starts the app, Postgres, Redis, Prometheus, Grafana and a Streamlit demo UI. The app speaks gRPC and REST and exports Prometheus metrics |

---

## 🚀 Quick start

**Prerequisites:** Docker. Go 1.22 is only needed to build or test outside containers.

```bash
make run            # docker compose up --build: the full stack
```

Then open the **demo UI at http://localhost:8501** and try the 🔥 *Overselling demo* tab. It fires N concurrent reservations at a product with `stock = 1`; exactly one succeeds.

| Service | Address |
|---|---|
| **Demo UI** (Streamlit) | **http://localhost:8501** |
| REST API | http://localhost:8080/v1 |
| gRPC | `localhost:9090` |
| Metrics | http://localhost:9091/metrics |
| Prometheus | http://localhost:9095 |
| Grafana (anonymous admin) | http://localhost:3000 |
| Health / readiness | http://localhost:8080/healthz · `/readyz` |

<details>
<summary><b>All Make targets</b></summary>

| Target | Does |
|---|---|
| `make run` / `run-detached` / `stop` / `logs` | Manage the docker-compose stack |
| `make test` | Unit + integration tests with `-race` (Docker needed for testcontainers) |
| `make test-short` | Fast unit tests only |
| `make lint` | golangci-lint |
| `make build` | Build the server binary |
| `make tools` | One-time install of buf, sqlc, migrate and the protoc plugins |
| `make generate` | Regenerate gRPC + sqlc code (`proto` + `sqlc`) |
| `make migrate-up` / `migrate-down` | Apply or roll back migrations against the compose Postgres |
| `make load` | k6 overselling load test (`PRODUCT_ID=<uuid>`) |
| `make docker-build` | Build the app image locally |

</details>

---

## 🏗 Architecture

```mermaid
flowchart LR
  client[Client]
  ui[Streamlit UI<br/>:8501]
  rest[REST gateway<br/>:8080]
  grpc[gRPC server<br/>:9090]
  inv[InventoryService<br/>CAS retry loop]
  ord[OrderService<br/>state machine]
  cache[(Redis<br/>product cache)]
  pg[(Postgres<br/>source of truth)]
  prom[(Prometheus)]
  graf[Grafana]

  ui -- HTTP/JSON --> rest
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

The code follows **clean / hexagonal** layering. Domain logic never imports transport or storage.

| Layer | Package | Role |
|---|---|---|
| Composition root | `cmd/server` | Wires everything together, nothing else |
| Domain | `internal/domain` | Pure types and sentinel errors. No I/O |
| Application | `internal/inventory`, `internal/order` | Business rules; talk to storage through interfaces |
| Persistence | `internal/db/sqlcdb`, `internal/cache` | sqlc-generated Postgres adapter; Redis read-through cache |
| Transport | `internal/transport/{grpcserver,httpgateway}` | gRPC handlers and the grpc-gateway REST proxy |
| Contract | `api/proto/v1` → `gen/go/v1` | `.proto` is the source of truth; generated code is committed |

---

## 🧠 Design decisions

### 1. Optimistic locking prevents overselling

A hot inventory row can't afford `SELECT … FOR UPDATE`: every buyer would queue behind one row lock. The service uses **optimistic concurrency control** instead.

```go
// internal/inventory/service.go (simplified)
for attempt := 0; attempt < cfg.MaxAttempts; attempt++ {
    row := SELECT stock, version FROM inventory_items WHERE product_id = $1
    if row.stock < qty { return ErrInsufficientStock }

    n := UPDATE inventory_items
         SET   stock = stock - qty, version = version + 1
         WHERE product_id = $1 AND version = $row.version AND stock >= $qty
    if n == 1 { return nil }          // CAS won
    sleepFullJitterBackoff(attempt)   // CAS lost: back off and retry
}
return ErrContended
```

- **Why it's correct:** the `version = $old` predicate is atomic with the update, so at most one writer wins per `(product_id, version)`. Losers see `n = 0` and retry.
- **Belt and braces:** the schema enforces `CHECK (stock >= 0)`. Even a bug in the app cannot store negative stock.
- **Full-jitter backoff** spreads out retries. Without jitter, the losers wake at the same instant and collide again.

### 2. Idempotent order state machine

```mermaid
stateDiagram-v2
    [*]       --> PENDING
    PENDING   --> PAID
    PENDING   --> CANCELLED
    PAID      --> SHIPPED
    PAID      --> CANCELLED
    SHIPPED   --> [*]
    CANCELLED --> [*]
```

- **Only the drawn transitions are legal.** Anything else returns `ILLEGAL_TRANSITION`, a permanent client error that should not be retried.
- **Same-state transitions are no-ops,** not errors. Advancing an order that is already `PAID` to `PAID` succeeds and changes nothing.
- **Cancelling releases reserved stock exactly once,** even when the cancel is repeated.
- **Concurrent advances are serialised** with `SELECT … FOR UPDATE`. Pessimistic locking fits here: an order sees only 2–3 writes in its lifetime, unlike a hot inventory row.

**`CreateOrder` idempotency.** One round trip does `INSERT … ON CONFLICT (idempotency_key) DO NOTHING RETURNING id`. If the key already exists, the stored `body_hash` is compared:

| Replayed request | Result |
|---|---|
| Same key, same body | Returns the original order (a true replay) |
| Same key, different body | `IDEMPOTENCY_CONFLICT`. A client bug is never silently merged |

### 3. Caching: read-through, invalidate on write

| Path | Strategy |
|---|---|
| `GetProduct` | Read Redis; on a miss, read Postgres and cache it for 60 s |
| Writes | Write Postgres first, then **delete** the cache key (no write-through) |
| Stock on the order path | **Never read from cache.** `ReserveStock` re-reads `(stock, version)` inside the CAS loop |

Why delete instead of write-through? Two concurrent writers can interleave their cache writes and leave stale data behind:

```
T1: PG ← v1    T2: PG ← v2    T2: cache ← v2    T1: cache ← v1   ❌ stale
```

With delete-on-write, the next reader repopulates from the already-consistent database. The worst case is a product listing up to 60 s stale. The cache can never cause an oversell.

---

## 🔌 API

gRPC is the primary contract. REST routes are generated from `google.api.http` annotations in the `.proto` files.

| Method | Path | gRPC RPC |
|---|---|---|
| `GET` | `/v1/products` | `InventoryService.ListProducts` |
| `GET` | `/v1/products/{product_id}` | `InventoryService.GetProduct` |
| `POST` | `/v1/products` | `InventoryService.CreateProduct` |
| `POST` | `/v1/inventory:reserve` | `InventoryService.ReserveStock` |
| `POST` | `/v1/inventory:release` | `InventoryService.ReleaseStock` |
| `POST` | `/v1/orders` | `OrderService.CreateOrder` |
| `GET` | `/v1/orders/{order_id}` | `OrderService.GetOrder` |
| `POST` | `/v1/orders/{order_id}:advance` | `OrderService.AdvanceOrder` |

**Stable error codes** (in `error.code`): `INSUFFICIENT_STOCK` · `CONTENDED` · `IDEMPOTENCY_CONFLICT` · `ILLEGAL_TRANSITION` · `NOT_FOUND` · `INVALID_ARGUMENT`

```bash
# Create an order (the server prices it from the current product price)
curl -s -X POST http://localhost:8080/v1/orders \
  -H "Content-Type: application/json" \
  -d '{"idempotency_key": "order-42", "lines": [{"product_id": "<uuid>", "qty": 2}]}'

# Advance it (idempotent: retries are safe)
curl -s -X POST "http://localhost:8080/v1/orders/<order_id>:advance" \
  -H "Content-Type: application/json" \
  -d '{"target_state": "PAID"}'
```

---

## 🧪 Testing

```bash
make test         # full suite with -race; needs Docker
make test-short   # unit tests only, no containers
```

Integration tests use **testcontainers-go** to start a fresh Postgres per package. They are skipped under `-short`.

| Test | Proves |
|---|---|
| `TestReserveStock_NoOversell_UnderConcurrency` | 50 goroutines, 1 unit: exactly one wins, final stock is 0 |
| `TestReserveStock_PartialReservation_LeavesNoSideEffects` | Multi-line reservations are all-or-nothing |
| `TestCreateOrder_ConcurrentReplaysAreSafe` | N concurrent requests with one key → one create, N−1 replays of the same id |
| `TestCreateOrder_IdempotencyConflict` | Same key with a different body is rejected |
| `TestAdvanceOrder_LegalTransitionsAndIdempotency` | Same-state advance is a no-op, not an error |
| `TestAdvanceOrder_CancelReleasesStock` | Cancel returns stock, and a repeated cancel doesn't release it twice |
| `TestStateMachine_*` | The transition table, exhaustively |
| `TestProductCache_RoundTripAndInvalidate` | Cache population and invalidation |

### Load test

`loadtest/overselling.js` is a k6 script that sends `VUS` (default 50) virtual users at one product with `stock = 1`. Its thresholds **fail the run** unless exactly one reservation succeeds and no response is a 5xx.

```bash
make run-detached
# Seed a product with stock = 1 (or use the demo UI's "Products" tab), then:
PRODUCT_ID=<uuid> make load
```

---

## 📈 Observability

- **Logs:** structured `log/slog`, JSON by default (`LOG_FORMAT=text` for local use).
- **Metrics** on `:9091/metrics`:

  | Metric | Tells you |
  |---|---|
  | `inventory_grpc_requests_total{method,code}` | Traffic and error rate per RPC |
  | `inventory_grpc_request_duration_seconds` | Latency histogram per RPC |
  | `inventory_stock_cas_retries_total` | How hard buyers are contending |
  | `inventory_stock_reserved_total` | Units reserved |
  | `inventory_order_state_transitions_total{from,to}` | Order flow through the state machine |

- **Grafana** dashboard is provisioned automatically from `deploy/docker/grafana/dashboards/inventory.json`.
- **Probes:** `/healthz` for liveness (process up) and `/readyz` for readiness (database reachable).

---

## ☁️ Deployment

| Target | What you get |
|---|---|
| **docker-compose** (`make run`) | App, Postgres, Redis, Prometheus, Grafana and the Streamlit UI |
| **Kubernetes** (`deploy/k8s/`) | Namespace, Deployment (2 replicas, liveness/readiness probes), Service, ConfigMap, Secret, and a CPU-based HPA scaling 2–10 |
| **CI** (`.github/workflows/ci.yml`) | golangci-lint → `go vet` + `go test -race` → build → on `main`, push the image to GHCR |

The Docker image is a multi-stage build with a distroless final stage.

---

## 🗺 Code tour

| If you want to see… | Look at |
|---|---|
| Where overselling is prevented | `internal/inventory/service.go`, `reserveOne` |
| Why optimistic locking beats `FOR UPDATE` here | The comments above `reserveOne` |
| Proof the CAS loop holds under concurrency | `internal/inventory/service_test.go` |
| How the state machine is encoded | `internal/order/statemachine.go` |
| What a double `AdvanceOrder` does | `CanTransition` → the no-op branch |
| How a retried `CreateOrder` is replayed | `internal/order/service.go`, `CreateOrder` |
| How the cache relates to stock reservations | [Caching](#3-caching-read-through-invalidate-on-write) |

<details>
<summary><b>Full project layout</b></summary>

```
cmd/server/                  composition root (main.go)
internal/
  config/                    env-based config
  domain/                    pure types, sentinel errors
  inventory/                 ReserveStock + CAS retry loop
  order/                     state machine + idempotency
  cache/                     Redis read-through cache
  db/                        pgx pool, embedded migrator, sqlc-generated code
    migrations/              golang-migrate SQL files (embedded)
  observability/             slog + Prometheus interceptors
  transport/grpcserver/      proto ↔ domain adapters
  transport/httpgateway/     REST gateway via grpc-gateway
api/proto/v1/                .proto source of truth
gen/go/v1/                   generated pb.go, _grpc.pb.go, .pb.gw.go (committed)
queries/                     sqlc query files
web/                         Streamlit demo UI (Python)
deploy/
  docker/                    Dockerfile, prometheus.yml, Grafana provisioning
  compose/                   docker-compose.yml
  k8s/                       Deployment, Service, ConfigMap, Secret, HPA
loadtest/                    k6 scripts
.github/workflows/ci.yml     lint + test -race + build + docker
Makefile                     codegen, run, test, load
```

</details>
