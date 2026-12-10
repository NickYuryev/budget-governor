#!/usr/bin/env python3
"""Fire a burst of concurrent LLM calls at a small budget and report how far
spend went past the cap.

A gateway that checks spend *after* each call lets every request in a burst
through while the counter still says "budget left", so a fan-out of agents
overshoots. Budget Governor reserves the worst-case cost *before* forwarding,
so it cannot. This script measures both the same way.

  # against this repo's gateway (make up first)
  python3 scripts/overshoot.py governor --cap 0.50 --burst 300

  # against a LiteLLM proxy (see loadtest/litellm/README.md)
  python3 scripts/overshoot.py litellm --cap 0.50 --burst 300

Spend is measured client-side from the `usage` block of every successful
response, priced by the model that served it, so both systems are judged by
the same yardstick (LiteLLM's /key/info lags because it batches DB writes).
The system's own figure is printed alongside as `reported_usd`.

Stdlib only. Prints one JSON line at the end so results can be appended to
docs/evidence/overshoot.jsonl.
"""
from __future__ import annotations

import argparse
import json
import os
import threading
import time
import urllib.error
import urllib.request
from collections import Counter
from concurrent.futures import ThreadPoolExecutor

# USD per 1M tokens (input, output), from gateway/internal/provider/pricing.go.
# The gateway may reroute an over-budget call to a cheaper model, so each
# response is priced by the model it reports.
PRICES = {"mock-large": (5.00, 25.00), "mock-medium": (1.00, 5.00), "mock-small": (0.15, 0.60)}

PROMPT = "Write a detailed 3-page grant proposal narrative covering program design and evaluation."


def call(method: str, url: str, headers: dict | None = None, body: dict | None = None, timeout: float = 30) -> tuple[int, dict]:
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("Content-Type", "application/json")
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode()
            return resp.status, json.loads(raw) if raw else {}
    except urllib.error.HTTPError as e:
        raw = e.read().decode()
        try:
            return e.code, json.loads(raw)
        except ValueError:
            return e.code, {"raw": raw[:200]}
    except (urllib.error.URLError, TimeoutError) as e:
        return 0, {"error": str(e)}


def burst(url: str, headers: dict, model: str, n: int, max_tokens: int) -> list[tuple[int, dict]]:
    """Send n requests that all start at the same instant."""
    start = threading.Barrier(n)

    def one(_: int) -> tuple[int, dict]:
        start.wait()
        return call("POST", url, headers, {
            "model": model, "max_tokens": max_tokens,
            "messages": [{"role": "user", "content": PROMPT}],
        })

    with ThreadPoolExecutor(max_workers=n) as pool:
        return list(pool.map(one, range(n)))


def client_cost(results: list[tuple[int, dict]]) -> float:
    """USD for every 200 response, from its usage block and serving model."""
    total = 0.0
    for status, body in results:
        if status == 200:
            price_in, price_out = PRICES[body["model"]]
            u = body["usage"]
            total += (u["prompt_tokens"] * price_in + u["completion_tokens"] * price_out) / 1e6
    return total


def create_tenant(cp: str, prefix: str, budget: dict) -> tuple[str, str]:
    """Create a throwaway tenant with the given budget; returns (tenant_id, admin_key)."""
    token = os.environ.get("PLATFORM_BOOTSTRAP_TOKEN", "dev-only-change-me")
    name = f"{prefix}-{int(time.time() * 1000)}"
    s, tenant = call("POST", f"{cp}/v1/tenants", {"X-Platform-Token": token}, {"name": name})
    assert s == 201, (s, tenant)
    tid = tenant["id"]
    s, key = call("POST", f"{cp}/v1/tenants/{tid}/api-keys", {"X-Platform-Token": token}, {"scopes": ["admin"], "label": prefix})
    assert s == 201, (s, key)
    s, b = call("POST", f"{cp}/v1/budgets/{tid}", {"Authorization": f"Bearer {key['api_key']}"}, budget)
    assert s == 200, (s, b)
    return tid, key["api_key"]


def setup_governor(cp: str, cap: float) -> tuple[dict, callable]:
    tid, key = create_tenant(cp, "overshoot", {"dollar_limit": cap, "refill_rate_per_min": 0})
    admin = {"Authorization": f"Bearer {key}"}

    def spent() -> float:
        s, body = call("GET", f"{cp}/v1/spend/{tid}?window=1h", admin)
        assert s == 200, (s, body)
        return float(body["total_cost_usd"])

    return admin, spent


def setup_litellm(base: str, cap: float) -> tuple[dict, callable]:
    master = {"Authorization": f"Bearer {os.environ.get('LITELLM_MASTER_KEY', 'sk-overshoot-master')}"}
    s, key = call("POST", f"{base}/key/generate", master, {"max_budget": cap})
    assert s == 200, (s, key)
    k = key["key"]

    def spent() -> float:
        s, body = call("GET", f"{base}/key/info?key={k}", master)
        assert s == 200, (s, body)
        return float(body["info"]["spend"] or 0)

    return {"Authorization": f"Bearer {k}"}, spent


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("target", choices=["governor", "litellm"])
    ap.add_argument("--cap", type=float, default=0.50, help="budget in USD")
    ap.add_argument("--burst", type=int, default=300, help="concurrent requests")
    ap.add_argument("--model", default="mock-large")
    ap.add_argument("--max-tokens", type=int, default=800)
    ap.add_argument("--gateway", default=os.environ.get("GATEWAY_URL", "http://localhost:8080"))
    ap.add_argument("--controlplane", default=os.environ.get("CONTROLPLANE_URL", "http://localhost:8081"))
    ap.add_argument("--litellm", default=os.environ.get("LITELLM_URL", "http://localhost:4000"))
    ap.add_argument("--settle", type=float, default=8.0, help="seconds to wait for async spend writes")
    args = ap.parse_args()

    if args.target == "governor":
        headers, spent = setup_governor(args.controlplane, args.cap)
        url = f"{args.gateway}/v1/chat/completions"
        time.sleep(6)  # gateway refreshes budget config every few seconds
    else:
        headers, spent = setup_litellm(args.litellm, args.cap)
        url = f"{args.litellm}/v1/chat/completions"

    t0 = time.perf_counter()
    results = burst(url, headers, args.model, args.burst, args.max_tokens)
    elapsed = time.perf_counter() - t0
    statuses = Counter(s for s, _ in results)
    total = client_cost(results)
    time.sleep(args.settle)
    reported = spent()

    result = {
        "target": args.target, "cap_usd": args.cap, "burst": args.burst,
        # LiteLLM answers an exhausted key with 400/401/422 depending on version; the gateway with 429.
        "allowed": statuses.get(200, 0),
        "served_by": dict(Counter(b["model"] for st, b in results if st == 200)),
        "blocked": sum(v for k, v in statuses.items() if k in (400, 401, 422, 429)),
        "other": {str(k): v for k, v in statuses.items() if k not in (200, 400, 401, 422, 429)},
        "errors": dict(Counter(str(b.get("error", b))[:120] for st, b in results if st != 200).most_common(3)),
        "spent_usd": round(total, 6), "reported_usd": round(reported, 6), "overshoot_usd": round(max(0.0, total - args.cap), 6),
        "overshoot_pct": round(max(0.0, total - args.cap) / args.cap * 100, 1),
        "burst_seconds": round(elapsed, 2),
    }
    print(f"{args.target}: cap ${args.cap:.2f}, {args.burst} concurrent calls -> "
          f"{result['allowed']} allowed, {result['blocked']} blocked, spent ${total:.4f} "
          f"({result['overshoot_pct']}% over cap)")
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
