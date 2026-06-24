// Steady-state order creation load test. Useful for measuring the system's
// throughput on the happy path (no contention) and validating idempotency
// under retries.
//
//   PRODUCT_ID=<uuid> k6 run loadtest/orders.js
//
// Each iteration generates a unique idempotency_key, so retries do NOT
// double-create (test that separately by running with REPLAY=true).

import http from "k6/http";
import { check } from "k6";
import { uuidv4 } from "https://jslib.k6.io/k6-utils/1.4.0/index.js";

const BASE = __ENV.BASE || "http://localhost:8080";
const PRODUCT_ID = __ENV.PRODUCT_ID;
const REPLAY = __ENV.REPLAY === "true";

export const options = {
  vus: 20,
  duration: "30s",
  thresholds: {
    http_req_failed: ["rate<0.01"],
    http_req_duration: ["p(95)<200", "p(99)<400"],
  },
};

const SHARED_KEY = "shared-idempotency-key-load";

export default function () {
  if (!PRODUCT_ID) throw new Error("set PRODUCT_ID");
  const key = REPLAY ? SHARED_KEY : uuidv4();
  const body = JSON.stringify({
    idempotency_key: key,
    lines: [{ product_id: PRODUCT_ID, qty: 1 }],
  });
  const res = http.post(`${BASE}/v1/orders`, body, {
    headers: { "Content-Type": "application/json" },
  });
  check(res, { "2xx": (r) => r.status >= 200 && r.status < 300 });
}
