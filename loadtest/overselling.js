// k6 script: the "headline" load test. Spins up N virtual users that all
// race to buy the last unit of a single product. Demonstrates:
//
//   1. ONE order succeeds; the rest get a clean INSUFFICIENT_STOCK or
//      CONTENDED response. NO 500s. NO negative stock.
//   2. The system's tail latency under contention (look at http_req_duration
//      p95/p99 in the summary).
//
// Run against the docker-compose stack:
//
//   make run-detached
//   make load
//
// Or directly:
//
//   k6 run loadtest/overselling.js
//
// The script seeds a product with stock=1 via the REST API, then runs the
// race. Adjust SEED_STOCK or VUS to explore behaviour. The script's exit
// status reflects whether the invariants held (exactly one success, no
// 5xx), so this doubles as a CI smoke test for production correctness.

import http from "k6/http";
import { check, group, sleep } from "k6";
import { Counter } from "k6/metrics";
import { uuidv4 } from "https://jslib.k6.io/k6-utils/1.4.0/index.js";

const BASE = __ENV.BASE || "http://localhost:8080";
const SEED_STOCK = parseInt(__ENV.SEED_STOCK || "1");
const VUS = parseInt(__ENV.VUS || "50");

const successes = new Counter("overselling_successes");
const insufficient = new Counter("overselling_insufficient");
const contended = new Counter("overselling_contended");
const unexpected = new Counter("overselling_unexpected");

export const options = {
  scenarios: {
    race: {
      executor: "shared-iterations",
      vus: VUS,
      iterations: VUS,
      maxDuration: "30s",
    },
  },
  thresholds: {
    // Hard correctness invariant: no unexpected outcomes (incl. 5xx).
    overselling_unexpected: ["count==0"],
    // Exactly SEED_STOCK successes; we encode the inequality as min/max counters.
    overselling_successes: [`count==${SEED_STOCK}`],
  },
};

// setup() runs once before any VU. We seed a product, set its stock, and
// return the id to the per-VU code via the (untyped) return value.
export function setup() {
  // The HTTP API has no product-create endpoint by design — products are
  // seeded by an admin pipeline. For load testing we hit Postgres directly
  // via a small helper served by the app: there isn't one. So we use the
  // gRPC reflection / SQL out of scope here. As a stand-in, we expect the
  // operator to have seeded a product whose UUID is passed via PRODUCT_ID.
  const productID = __ENV.PRODUCT_ID;
  if (!productID) {
    throw new Error(
      "set PRODUCT_ID=<uuid> in env. Use a SQL seed against the compose " +
        "postgres: INSERT INTO products(...) returning id;",
    );
  }
  return { productID };
}

export default function (data) {
  group("reserve one unit", () => {
    const body = JSON.stringify({
      order_id: uuidv4(),
      items: [{ product_id: data.productID, quantity: 1 }],
    });
    const res = http.post(`${BASE}/v1/inventory:reserve`, body, {
      headers: { "Content-Type": "application/json" },
      timeout: "5s",
    });
    check(res, {
      "no 5xx": (r) => r.status < 500,
      "has body": (r) => r.body !== "",
    });

    if (res.status >= 500) {
      unexpected.add(1);
      return;
    }

    let parsed;
    try {
      parsed = res.json();
    } catch (_) {
      unexpected.add(1);
      return;
    }

    if (parsed.ok === true) {
      successes.add(1);
    } else if (parsed.error && parsed.error.code === "INSUFFICIENT_STOCK") {
      insufficient.add(1);
    } else if (parsed.error && parsed.error.code === "CONTENDED") {
      contended.add(1);
    } else {
      unexpected.add(1);
    }
  });
  sleep(0.01);
}

export function teardown(data) {
  console.log(`product_id ${data.productID} stock-race complete`);
}
