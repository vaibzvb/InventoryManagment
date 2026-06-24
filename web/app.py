"""Streamlit demo UI for the inventory-mgmt backend.

Four tabs:
  1. Products  — list/seed/refresh products from the Go backend.
  2. Place order — buy from a product, watch the order state advance.
  3. Overselling demo — fire N concurrent reservations against stock=1; chart
     the outcome. This is the visual proof that the CAS retry loop works.
  4. About — short explanation of the engineering stories the demo shows off.

Streamlit is intentionally thin: it never holds business state, never touches
Postgres directly. Everything flows through the gRPC-backed REST gateway.
"""

from __future__ import annotations

import time
import uuid
from concurrent.futures import ThreadPoolExecutor, as_completed
from typing import Any

import pandas as pd
import streamlit as st

import api

st.set_page_config(
    page_title="Inventory & Order — Demo",
    page_icon="📦",
    layout="wide",
)


def _money(cents: int) -> str:
    return f"${cents / 100:,.2f}"


def _backend_status_banner() -> None:
    """Top-of-page banner: green if backend reachable, red with hint if not."""
    if api.healthy():
        st.success(f"Backend healthy → `{api.BASE_URL}`", icon="✅")
    else:
        st.error(
            f"Backend at `{api.BASE_URL}` not reachable. Start the stack:\n\n"
            "```bash\nmake run\n```",
            icon="❌",
        )
        st.stop()


def render_products_tab() -> None:
    st.subheader("Products")
    cols = st.columns([1, 1, 3])
    if cols[0].button("Refresh", use_container_width=True):
        st.cache_data.clear()

    if cols[1].button("Seed demo data", use_container_width=True, type="primary"):
        seeded = []
        for sku, name, price, stock in [
            ("SKU-WIDGET", "Widget", 1999, 25),
            ("SKU-GADGET", "Gadget", 4999, 10),
            ("SKU-GIZMO", "Gizmo", 999, 100),
            ("SKU-LAST-ONE", "Limited Edition (stock=1)", 2999, 1),
        ]:
            try:
                p = api.create_product(sku, name, price, stock)
                seeded.append(p.sku)
            except api.APIError as e:
                if e.status == 409 or "duplicate" in e.message.lower() or "unique" in e.message.lower():
                    continue  # idempotent re-seed
                st.warning(f"could not seed {sku}: {e}")
        if seeded:
            st.success(f"seeded: {', '.join(seeded)}")
        else:
            st.info("All demo products already exist.")
        st.cache_data.clear()

    with st.expander("Add a custom product", expanded=False):
        with st.form("add_product"):
            c1, c2, c3, c4 = st.columns(4)
            sku = c1.text_input("SKU", value=f"SKU-{uuid.uuid4().hex[:6]}")
            name = c2.text_input("Name", value="My Product")
            price = c3.number_input("Price (cents)", min_value=0, value=1999, step=100)
            stock = c4.number_input("Initial stock", min_value=0, value=10, step=1)
            if st.form_submit_button("Create", type="primary"):
                try:
                    p = api.create_product(sku, name, int(price), int(stock))
                    st.success(f"created: {p.sku}  •  id `{p.id}`")
                    st.cache_data.clear()
                except api.APIError as e:
                    st.error(str(e))

    products = _load_products()
    if not products:
        st.info("No products yet — click *Seed demo data* above.")
        return
    df = pd.DataFrame(
        [
            {
                "id": p.id,
                "sku": p.sku,
                "name": p.name,
                "price": _money(p.price_cents),
                "stock": p.stock,
            }
            for p in products
        ]
    )
    st.dataframe(df, use_container_width=True, hide_index=True)


@st.cache_data(ttl=5)
def _load_products() -> list[api.Product]:
    return api.list_products(limit=100)


def render_order_tab() -> None:
    st.subheader("Place an order")
    products = _load_products()
    if not products:
        st.info("No products — seed some first from the *Products* tab.")
        return

    options = {f"{p.sku} — {p.name} ({p.stock} in stock @ {_money(p.price_cents)})": p for p in products}
    pick = st.selectbox("Product", list(options.keys()))
    chosen = options[pick]

    cols = st.columns([1, 1, 2])
    qty = cols[0].number_input("Quantity", min_value=1, max_value=max(1, chosen.stock), value=1, step=1)
    key = cols[1].text_input("Idempotency key", value=f"order-{uuid.uuid4().hex[:8]}")
    cols[2].caption(
        "Reusing the same key with the same body returns the same order — "
        "the **idempotency contract**. Reusing it with a different body is rejected."
    )

    if st.button("Buy", type="primary"):
        try:
            order = api.create_order(key, [(chosen.id, int(qty))])
            st.success("Order created")
            st.json(order)
            st.session_state["last_order_id"] = order["id"]
        except api.APIError as e:
            st.error(f"{e.code}: {e.message}")

    st.markdown("---")
    st.subheader("Advance an existing order")
    oid = st.text_input("Order ID", value=st.session_state.get("last_order_id", ""))
    target = st.selectbox("Target state", ["PAID", "SHIPPED", "CANCELLED"])
    if st.button("Advance", disabled=not oid):
        try:
            order = api.advance_order(oid, target)
            st.success(f"State: {order['state']}")
            st.json(order)
        except api.APIError as e:
            st.error(f"{e.code}: {e.message}")
    st.caption(
        "Try clicking *Advance* twice in a row with the same target — "
        "the second call is an **idempotent no-op**, not an error. "
        "Try an illegal transition (e.g. PENDING → SHIPPED) and see "
        "`ILLEGAL_TRANSITION`."
    )


def render_oversell_tab() -> None:
    st.subheader("Overselling demo")
    st.markdown(
        """
This is the visual proof of the **optimistic-lock CAS** story.

We pick a product with stock = 1, then fire **N concurrent reservation
requests**. The system must let **exactly one** succeed; the rest must fail
cleanly with `INSUFFICIENT_STOCK` or `CONTENDED`. No 5xx. No negative stock.

If you see N successes, the lock is broken. If you see zero, the system is
down. The correct answer is always **1**.
        """
    )

    products = _load_products()
    if not products:
        st.info("Seed products first from the *Products* tab.")
        return

    racey = [p for p in products if p.stock == 1]
    if not racey:
        st.warning(
            "No product currently has stock = 1. Either seed *Limited Edition (stock=1)* "
            "from the Products tab, or run this demo after another buyer has bought one down."
        )
        st.caption("Tip: clicking *Seed demo data* creates `SKU-LAST-ONE` with stock=1.")
        return

    pick = st.selectbox("Race product", racey, format_func=lambda p: f"{p.sku} — {p.name}")
    n = st.slider("Concurrent buyers (N)", min_value=5, max_value=200, value=50, step=5)
    if st.button("Race!", type="primary"):
        result = _run_race(pick.id, n)
        _render_race_result(result)


def _run_race(product_id: str, n: int) -> dict[str, Any]:
    """Fire N reservation requests in parallel. Returns counts + latencies."""
    successes = 0
    insufficient = 0
    contended = 0
    unexpected: list[str] = []
    latencies: list[float] = []

    def one_buyer(_i: int) -> tuple[str, float]:
        t0 = time.perf_counter()
        try:
            api.reserve_stock(product_id, 1)
            return ("ok", time.perf_counter() - t0)
        except api.APIError as e:
            return (e.code, time.perf_counter() - t0)
        except Exception as e:  # noqa: BLE001
            return (f"UNEXPECTED:{e}", time.perf_counter() - t0)

    progress = st.progress(0.0, text=f"firing {n} concurrent buyers…")
    with ThreadPoolExecutor(max_workers=min(n, 64)) as pool:
        futs = [pool.submit(one_buyer, i) for i in range(n)]
        for i, f in enumerate(as_completed(futs), 1):
            code, dt = f.result()
            latencies.append(dt)
            if code == "ok":
                successes += 1
            elif code == "INSUFFICIENT_STOCK":
                insufficient += 1
            elif code == "CONTENDED":
                contended += 1
            else:
                unexpected.append(code)
            progress.progress(i / n, text=f"{i}/{n} done")
    progress.empty()

    return {
        "n": n,
        "successes": successes,
        "insufficient": insufficient,
        "contended": contended,
        "unexpected": unexpected,
        "p50_ms": _percentile(latencies, 50) * 1000,
        "p95_ms": _percentile(latencies, 95) * 1000,
        "p99_ms": _percentile(latencies, 99) * 1000,
        "max_ms": max(latencies) * 1000 if latencies else 0,
    }


def _percentile(xs: list[float], p: int) -> float:
    if not xs:
        return 0.0
    s = sorted(xs)
    k = max(0, min(len(s) - 1, int(round((p / 100) * (len(s) - 1)))))
    return s[k]


def _render_race_result(r: dict[str, Any]) -> None:
    invariant_held = r["successes"] == 1 and not r["unexpected"]
    if invariant_held:
        st.success(
            f"✅ Invariant held: exactly **1** success out of {r['n']} concurrent buyers. "
            "Optimistic locking prevented overselling."
        )
    else:
        st.error(
            f"❌ Invariant violated: successes={r['successes']}, "
            f"unexpected={r['unexpected'][:5]}{'…' if len(r['unexpected']) > 5 else ''}"
        )

    cols = st.columns(4)
    cols[0].metric("Successes", r["successes"], help="Should be exactly 1")
    cols[1].metric("Insufficient stock", r["insufficient"], help="Stock check failed cleanly")
    cols[2].metric("Contended", r["contended"], help="CAS retries exhausted")
    cols[3].metric("Unexpected", len(r["unexpected"]), help="Should be 0 — anything here is a bug")

    st.bar_chart(
        pd.DataFrame(
            {
                "outcome": ["success", "insufficient", "contended", "unexpected"],
                "count": [r["successes"], r["insufficient"], r["contended"], len(r["unexpected"])],
            }
        ).set_index("outcome")
    )

    st.markdown("**Latency distribution (ms)**")
    lat_cols = st.columns(4)
    lat_cols[0].metric("p50", f"{r['p50_ms']:.1f}")
    lat_cols[1].metric("p95", f"{r['p95_ms']:.1f}")
    lat_cols[2].metric("p99", f"{r['p99_ms']:.1f}")
    lat_cols[3].metric("max", f"{r['max_ms']:.1f}")


def render_about_tab() -> None:
    st.markdown(
        """
### What this demo shows

This Streamlit UI is a thin client over a Go backend. The backend is the
story; the UI just makes the story visible.

#### 1. Optimistic-lock CAS prevents overselling

The *Overselling demo* tab fires N concurrent reservation requests at a
product with stock=1. The server uses a compare-and-set retry loop on
`inventory_items.version` — exactly one writer wins; the rest get clean
`INSUFFICIENT_STOCK` or `CONTENDED` responses. No 5xx. No negative stock.

Why optimistic, not `SELECT FOR UPDATE`? FOR UPDATE serialises every buyer
behind a row lock, collapsing throughput on hot items. CAS lets the DB run
reservations in parallel; only the loser of a race pays a retry.

#### 2. Idempotent order state machine

The *Place an order* tab demos:
- Reusing an idempotency key with the **same body** returns the original
  order (true replay).
- Reusing with a **different body** is rejected with `IDEMPOTENCY_CONFLICT`.
- `AdvanceOrder(PAID)` called twice on a `PAID` order is an idempotent no-op,
  not an error.
- Illegal transitions (e.g. `PENDING → SHIPPED`) return `ILLEGAL_TRANSITION`.

#### 3. Containerized + observable

The whole stack — app, Postgres, Redis, Prometheus, Grafana, this UI —
comes up with one `docker compose up`. Metrics on `:9091/metrics`,
Grafana dashboard provisioned at `http://localhost:3000`.
        """
    )


def main() -> None:
    st.title("📦 Inventory & Order — Demo")
    _backend_status_banner()

    tab1, tab2, tab3, tab4 = st.tabs(
        ["Products", "Place order", "🔥 Overselling demo", "About"]
    )
    with tab1:
        render_products_tab()
    with tab2:
        render_order_tab()
    with tab3:
        render_oversell_tab()
    with tab4:
        render_about_tab()


if __name__ == "__main__":
    main()
