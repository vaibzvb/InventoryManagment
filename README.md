<p align="center">
  <img src="docs/assets/banner.svg" alt="Inventory & Order Backend: 50 buyers, 1 unit in stock, exactly 1 order" width="100%">
</p>

<p align="center">
  <a href="https://github.com/vaibzvb/InventoryManagment/actions/workflows/ci.yml"><img src="https://github.com/vaibzvb/InventoryManagment/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <img src="https://img.shields.io/badge/go-1.22-0B1120?style=flat-square&logo=go&logoColor=34D399" alt="Go 1.22">
  <img src="https://img.shields.io/badge/tests-go_test_--race-0B1120?style=flat-square&logoColor=34D399" alt="go test -race">
  <img src="https://img.shields.io/badge/deploy-compose_%7C_k8s-0B1120?style=flat-square" alt="compose | k8s">
</p>

<p align="center">
  <b>Run it</b> → <a href="#run-it-in-one-command">one command</a> &nbsp;·&nbsp;
  <b>Understand it</b> → <a href="#the-three-guarantees">three guarantees</a> &nbsp;·&nbsp;
  <b>Break it</b> → <a href="#try-to-break-it">try to oversell</a> &nbsp;·&nbsp;
  <b>Look things up</b> → <a href="#reference">reference</a>
</p>

---

Picture a flash sale: one unit left and fifty people press **Buy** in the same instant. A naive backend reads `stock = 1` fifty times, decrements it fifty times, and sells one item to fifty customers.

This service is a Go backend for products, stock and orders that **refuses to let that happen**. It doesn't do it by queueing every buyer behind a lock. It lets them race and makes the database pick exactly one winner. It also handles the other common distributed-systems mistakes in an order flow: retried requests, double-clicked buttons and stale caches.

## Run it in one command

```bash
make run
```

That starts six containers: the Go service, Postgres, Redis, Prometheus, Grafana, and a small Streamlit UI for poking at it. Open **http://localhost:8501** and you're in.

> [!TIP]
> Only Docker is required. You need Go 1.22 only to build or test outside containers.

---

## The three guarantees

### ① You can't sell what you don't have

<table>
<tr>
<td width="50%" valign="top">

**Without protection.** Two buyers read the same stock, and both writes succeed:

```mermaid
sequenceDiagram
    participant A as Buyer A
    participant DB as Postgres
    participant B as Buyer B
    A->>DB: read stock → 1
    B->>DB: read stock → 1
    A->>DB: stock = 0 ✅
    B->>DB: stock = 0 ✅
    Note over A,B: 2 orders, 1 item 💥
```

</td>
<td width="50%" valign="top">

**This service.** Every write is a compare-and-swap on a `version` column:

```mermaid
sequenceDiagram
    participant A as Buyer A
    participant DB as Postgres
    participant B as Buyer B
    A->>DB: read (stock 1, v7)
    B->>DB: read (stock 1, v7)
    A->>DB: update if v = 7 → 1 row ✅
    B->>DB: update if v = 7 → 0 rows
    B->>DB: re-read (stock 0, v8)
    Note over B: INSUFFICIENT_STOCK
```

</td>
</tr>
</table>

The heart of it lives in `internal/inventory/service.go` → `reserveOne`:

```sql
UPDATE inventory_items
SET    stock = stock - $qty, version = version + 1
WHERE  product_id = $id AND version = $seen_version AND stock >= $qty
```

The update and its `version` check happen as one atomic step, so only one writer can win each version. Losers back off with **full jitter**, which stops them waking up in lockstep and colliding again, then retry a bounded number of times before answering `CONTENDED`. Underneath it all, the schema says `CHECK (stock >= 0)`, so a buggy app still couldn't store negative stock.

> **Proof:** `TestReserveStock_NoOversell_UnderConcurrency` runs 50 goroutines against 1 unit under `-race`. Exactly one wins and stock ends at 0.

### ② Pressing the button twice is harmless

Networks fail halfway, and clients retry. Every `CreateOrder` carries an **idempotency key**, and the service remembers a hash of the request body that came with it:

```mermaid
flowchart LR
    req([CreateOrder<br/>key = order-42]) --> ins{"INSERT … ON CONFLICT<br/>(idempotency_key) DO NOTHING"}
    ins -- new key --> created([✅ order created])
    ins -- key exists --> cmp{same body hash?}
    cmp -- yes --> replay([↩️ return the original order])
    cmp -- no --> conflict([⛔ IDEMPOTENCY_CONFLICT])
```

Orders then move through a deliberately small state machine:

```mermaid
stateDiagram-v2
    direction LR
    [*] --> PENDING
    PENDING --> PAID
    PENDING --> CANCELLED
    PAID --> SHIPPED
    PAID --> CANCELLED
    SHIPPED --> [*]
    CANCELLED --> [*]
```

- **Moving to the state you're already in is a no-op, not an error.** Retries just succeed.
- **Every arrow not drawn above is rejected** with `ILLEGAL_TRANSITION`.
- **Cancelling releases the reserved stock,** and cancelling twice releases nothing extra.

> **Proof:** `TestCreateOrder_ConcurrentReplaysAreSafe` sends the same key from N goroutines and gets one order and N−1 replays. `TestAdvanceOrder_CancelReleasesStock` covers the double cancel.

### ③ The cache can't lie about stock

Redis speeds up product browsing (`GetProduct`, 60 s TTL), but it is **never consulted when money is involved**. `ReserveStock` always reads stock and version fresh from Postgres inside the compare-and-swap loop.

On writes the cache key is **deleted, not overwritten**. Overwriting lets two concurrent writers land in the wrong order and leave stale data cached indefinitely:

```text
 write-through:   T1 db←v1 ─ T2 db←v2 ─ T2 cache←v2 ─ T1 cache←v1   → cache says v1 forever ❌
 delete-on-write: T1 db←v1 ─ T2 db←v2 ─ cache key deleted         → next read loads v2  ✅
```

The worst a reader can see is a product listing up to a minute old. It can never cause an oversell.

---

## Try to break it

Once `make run` is up:

1. **Open the UI** at http://localhost:8501. On the **Products** tab, seed the demo products. One of them, *Limited Edition*, has `stock = 1`.
2. **Go to 🔥 Overselling demo** and fire 50 concurrent buys at it. The chart shows one success and every other buyer rejected cleanly.
3. **Go to Place order**, buy something, and advance it to `PAID` **twice**. The second advance is a quiet no-op. Then try `PENDING → SHIPPED` and watch it get refused.
4. **Open Grafana** at http://localhost:3000. `inventory_stock_cas_retries_total` spikes during step 2: that's the contention you just caused.

<details>
<summary><b>Prefer the terminal? The same experiment with <code>curl</code> and k6</b></summary>

```bash
# Create an order (the server prices it from the current product price)
curl -s -X POST http://localhost:8080/v1/orders \
  -H "Content-Type: application/json" \
  -d '{"idempotency_key": "order-42", "lines": [{"product_id": "<uuid>", "qty": 1}]}'

# Send it again: same key, same body → you get the same order back
# Change qty and send it again → IDEMPOTENCY_CONFLICT

# Advance it (safe to repeat)
curl -s -X POST "http://localhost:8080/v1/orders/<order_id>:advance" \
  -H "Content-Type: application/json" \
  -d '{"target_state": "PAID"}'

# Race VUS (default 50) virtual users at a stock=1 product.
# The k6 thresholds fail the run unless exactly one succeeds and there are zero 5xx.
PRODUCT_ID=<uuid> make load
```

</details>

---

## How it's built

```mermaid
flowchart TB
    subgraph edge [" Ways in "]
        direction LR
        ui[Streamlit UI · :8501]
        rest[REST gateway · :8080]
        grpc[gRPC · :9090]
    end
    subgraph core [" Application "]
        direction LR
        inv[InventoryService<br/><i>compare-and-swap</i>]
        ord[OrderService<br/><i>state machine + idempotency</i>]
    end
    subgraph data [" State "]
        direction LR
        pg[(Postgres<br/>source of truth)]
        redis[(Redis<br/>browse cache)]
    end
    subgraph watch [" Observability "]
        direction LR
        prom[(Prometheus · :9095)] --> graf[Grafana · :3000]
    end

    ui --> rest --> grpc
    grpc --> inv & ord
    ord --> inv
    inv --> pg
    ord --> pg
    inv -.-> redis
    grpc -. :9091/metrics .-> prom
```

The code is **hexagonal**: the domain (`internal/domain`) is pure types and errors. The services (`internal/inventory`, `internal/order`) see storage only through interfaces. Postgres access is generated by **sqlc**, and both gRPC and REST are generated from one set of `.proto` files with **buf** and **grpc-gateway**. `cmd/server` only wires things together.

---

## FAQ

<details>
<summary><b>Why not just <code>SELECT … FOR UPDATE</code> on the inventory row?</b></summary>
<br>
A best-seller's stock row is the hottest row in the database. A row lock makes every buyer wait for the one ahead of it, so throughput collapses to one transaction per round trip. Optimistic locking lets readers proceed in parallel and only makes the losers of an actual collision retry.
</details>

<details>
<summary><b>But orders <i>do</i> use <code>SELECT … FOR UPDATE</code>. Isn't that inconsistent?</b></summary>
<br>
It's deliberate. An order is written two or three times in its whole life, and almost never concurrently, so a pessimistic lock costs nothing and is simpler to reason about. Use the right lock for the access pattern.
</details>

<details>
<summary><b>What's the difference between <code>CONTENDED</code> and <code>INSUFFICIENT_STOCK</code>?</b></summary>
<br>
<code>INSUFFICIENT_STOCK</code> is a fact: there isn't enough. <code>CONTENDED</code> means stock may exist but the service lost the race for it on every bounded retry. A client may retry <code>CONTENDED</code>. Neither one ever oversells.
</details>

<details>
<summary><b>Why is generated code committed?</b></summary>
<br>
So the project builds with nothing but the Go toolchain. You need <code>make tools && make generate</code> only after editing a <code>.proto</code> or SQL query.
</details>

<details>
<summary><b>Where should I start reading the code?</b></summary>
<br>

1. `internal/inventory/service.go` → `reserveOne`, the compare-and-swap loop (heavily commented)
2. `internal/order/statemachine.go` → `CanTransition`, the whole state machine in one function
3. `internal/order/service.go` → `CreateOrder`, the idempotent replay path
4. `internal/inventory/service_test.go`, where the concurrency proof lives

</details>

---

## Reference

<details>
<summary><b>REST &amp; gRPC endpoints</b></summary>
<br>

| | REST | gRPC |
|---|---|---|
| List products | `GET /v1/products` | `InventoryService.ListProducts` |
| Get product | `GET /v1/products/{product_id}` | `InventoryService.GetProduct` |
| Create product | `POST /v1/products` | `InventoryService.CreateProduct` |
| Reserve stock | `POST /v1/inventory:reserve` | `InventoryService.ReserveStock` |
| Release stock | `POST /v1/inventory:release` | `InventoryService.ReleaseStock` |
| Create order | `POST /v1/orders` | `OrderService.CreateOrder` |
| Get order | `GET /v1/orders/{order_id}` | `OrderService.GetOrder` |
| Advance order | `POST /v1/orders/{order_id}:advance` | `OrderService.AdvanceOrder` |

Errors carry a stable `error.code`: `INSUFFICIENT_STOCK`, `CONTENDED`, `IDEMPOTENCY_CONFLICT`, `ILLEGAL_TRANSITION`, `NOT_FOUND`, `INVALID_ARGUMENT`.

</details>

<details>
<summary><b>Ports</b></summary>
<br>

| Port | Service |
|---|---|
| 8501 | Streamlit demo UI |
| 8080 | REST gateway, `/healthz` (liveness), `/readyz` (readiness: DB reachable) |
| 9090 | gRPC |
| 9091 | Prometheus `/metrics` |
| 9095 | Prometheus |
| 3000 | Grafana (anonymous admin, dashboard pre-provisioned) |

</details>

<details>
<summary><b>Metrics</b></summary>
<br>

| Metric | Meaning |
|---|---|
| `inventory_grpc_requests_total{method,code}` | Requests per RPC and status |
| `inventory_grpc_request_duration_seconds` | Latency histogram per RPC |
| `inventory_stock_cas_retries_total` | Lost compare-and-swaps: your contention gauge |
| `inventory_stock_reserved_total` | Units reserved |
| `inventory_order_state_transitions_total{from,to}` | Orders flowing through the state machine |

Logs are structured `log/slog`: JSON by default, `LOG_FORMAT=text` for humans.

</details>

<details>
<summary><b>Configuration</b></summary>
<br>

| Variable | Default |
|---|---|
| `GRPC_ADDR` / `HTTP_ADDR` / `METRICS_ADDR` | `:9090` / `:8080` / `:9091` |
| `POSTGRES_DSN` | `postgres://app:app@localhost:5432/inventory?sslmode=disable` |
| `REDIS_ADDR` | `redis://localhost:6379/0` |
| `CACHE_TTL` | `60s` |
| `RUN_MIGRATIONS` | `true` (embedded golang-migrate) |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `json` |
| `APP_ENV` | `dev` |

</details>

<details>
<summary><b>Make targets</b></summary>
<br>

```text
run · run-detached · stop · logs     the docker-compose stack
test                                 everything, with -race (testcontainers → needs Docker)
test-short                           unit tests only
lint                                 golangci-lint
build · docker-build                 binary / image
tools · generate (proto + sqlc)      codegen toolchain and regeneration
migrate-up · migrate-down            migrations against the compose Postgres
load                                 k6 overselling test (PRODUCT_ID=<uuid>)
```

</details>

<details>
<summary><b>Deployment &amp; CI</b></summary>
<br>

- **Image:** multi-stage build into `distroless/static:nonroot`, with no shell at runtime.
- **Kubernetes** (`deploy/k8s/`): Namespace, Deployment (2 replicas with liveness and readiness probes), Service, ConfigMap, Secret, and a CPU-based HPA from 2 to 10 replicas.
- **CI** (`.github/workflows/ci.yml`): golangci-lint → `go vet` + `go test -race` → build → on `main`, publish the image to GHCR.

</details>

<details>
<summary><b>Repository layout</b></summary>
<br>

```text
cmd/server/                 composition root
internal/domain/            pure types + sentinel errors
internal/inventory/         reservation + compare-and-swap loop
internal/order/             state machine + idempotency
internal/cache/             Redis read-through cache
internal/db/                pgx pool, migrations, sqlc output
internal/observability/     slog + Prometheus interceptors
internal/transport/         gRPC server + REST gateway
api/proto/v1/  →  gen/go/v1/  .proto contracts → generated code (committed)
queries/                    SQL for sqlc
web/                        Streamlit demo UI
loadtest/                   k6 scripts
deploy/                     docker, compose, k8s
```

</details>
