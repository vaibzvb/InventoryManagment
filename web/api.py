"""Thin client over the REST gateway exposed by the Go backend.

The Go service is the system of record; this module is a transport adapter
only. Keeping it stateless means the Streamlit app can be torn down /
restarted with no consequences.
"""

from __future__ import annotations

import os
import uuid
from dataclasses import dataclass
from typing import Any

import requests

BASE_URL = os.environ.get("API_BASE", "http://localhost:8080")
TIMEOUT = float(os.environ.get("API_TIMEOUT", "5"))


class APIError(RuntimeError):
    """Raised when the backend returns a non-2xx or an error body."""

    def __init__(self, status: int, code: str, message: str) -> None:
        super().__init__(f"{status} {code}: {message}")
        self.status = status
        self.code = code
        self.message = message


@dataclass
class Product:
    id: str
    sku: str
    name: str
    price_cents: int
    stock: int

    @classmethod
    def from_dict(cls, d: dict[str, Any]) -> "Product":
        return cls(
            id=d.get("id", ""),
            sku=d.get("sku", ""),
            name=d.get("name", ""),
            price_cents=int(d.get("priceCents", d.get("price_cents", 0))),
            stock=int(d.get("stock", 0)),
        )


def _post(path: str, body: dict[str, Any]) -> dict[str, Any]:
    r = requests.post(f"{BASE_URL}{path}", json=body, timeout=TIMEOUT)
    return _decode(r)


def _get(path: str, params: dict[str, Any] | None = None) -> dict[str, Any]:
    r = requests.get(f"{BASE_URL}{path}", params=params or {}, timeout=TIMEOUT)
    return _decode(r)


def _decode(r: requests.Response) -> dict[str, Any]:
    # The backend uses two shapes:
    #   - gRPC-mapped errors → non-2xx with JSON {"code": ..., "message": ...}
    #   - "business" errors (insufficient stock, contended) → 200 with
    #     {"ok": false, "error": {"code": ..., "message": ...}}
    # Both surface as APIError so the caller doesn't have to remember which.
    #
    # Note on `ok`: grpc-gateway with default protojson options DROPS fields
    # at their zero value, so `ok=false` may be absent in the JSON. We detect
    # business errors by the presence of a populated `error` object, not by
    # `ok == false`. The server is also configured with EmitUnpopulated, but
    # this client check is defence-in-depth in case a caller points at a
    # gateway without that option.
    try:
        body = r.json() if r.text else {}
    except Exception:
        body = {"message": r.text}

    if r.status_code >= 400:
        raise APIError(r.status_code, body.get("code", "HTTP_ERROR"), body.get("message", "request failed"))
    if isinstance(body, dict):
        err = body.get("error") or {}
        if isinstance(err, dict) and err.get("code"):
            raise APIError(r.status_code, err.get("code", "BUSINESS_ERROR"), err.get("message", "request failed"))
    return body


# --- Products ---------------------------------------------------------------


def list_products(limit: int = 50, offset: int = 0) -> list[Product]:
    data = _get("/v1/products", {"limit": limit, "offset": offset})
    return [Product.from_dict(p) for p in data.get("products", [])]


def get_product(product_id: str) -> Product:
    data = _get(f"/v1/products/{product_id}")
    return Product.from_dict(data["product"])


def create_product(sku: str, name: str, price_cents: int, initial_stock: int) -> Product:
    data = _post(
        "/v1/products",
        {"sku": sku, "name": name, "priceCents": price_cents, "initialStock": initial_stock},
    )
    return Product.from_dict(data["product"])


# --- Inventory --------------------------------------------------------------


def reserve_stock(product_id: str, qty: int, order_id: str | None = None) -> dict[str, Any]:
    """Returns the raw decoded body on success. Raises APIError on any failure
    (including the business-error case)."""
    return _post(
        "/v1/inventory:reserve",
        {
            "orderId": order_id or str(uuid.uuid4()),
            "items": [{"productId": product_id, "quantity": qty}],
        },
    )


# --- Orders -----------------------------------------------------------------


def create_order(idempotency_key: str, lines: list[tuple[str, int]]) -> dict[str, Any]:
    body = {
        "idempotencyKey": idempotency_key,
        "lines": [{"productId": pid, "qty": qty} for pid, qty in lines],
    }
    return _post("/v1/orders", body)["order"]


def get_order(order_id: str) -> dict[str, Any]:
    return _get(f"/v1/orders/{order_id}")["order"]


def advance_order(order_id: str, target_state: str) -> dict[str, Any]:
    return _post(f"/v1/orders/{order_id}:advance", {"targetState": target_state})["order"]


# --- Health -----------------------------------------------------------------


def healthy() -> bool:
    try:
        r = requests.get(f"{BASE_URL}/healthz", timeout=1.0)
        return r.status_code == 200
    except Exception:
        return False
