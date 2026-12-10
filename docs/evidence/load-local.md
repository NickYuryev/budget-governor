# Gateway overhead under load (local)

**Question:** how much latency does the gateway add, and how much traffic
does one gateway take before it falls behind?

**Setup:** `make bench` (k6 `loadtest/fanout_burst.js`, 500 simulated agents,
`ramping-arrival-rate`, 20 s), with the mock provider's delay set to zero
(`MOCK_PROVIDER_LATENCY_MIN_MS=0 MOCK_PROVIDER_LATENCY_MAX_MS=0`) so the
measured time is the gateway's own work: auth, the Redis budget check,
proxying, and the async spend write. Each run uses a fresh tenant with a
5M-token / $100 budget. Everything ran on one laptop: k6, one gateway,
Redis, Postgres and the other services under Docker Desktop (8 CPU, 8 GB),
10 Dec 2026. These are not AWS numbers.

| Target rate | Achieved | Allowed-request latency: median / p90 / p95 / max |
|---|---|---|
| 200 req/s | 171 req/s | 0.87 ms / 1.8 ms / 25 ms / 281 ms |
| 1,000 req/s | 797 req/s | 0.26 ms / 0.58 ms / 40 ms / 265 ms |
| 2,500 req/s | 1,946 req/s | 0.28 ms / 0.54 ms / 58 ms / 618 ms |

**Reading it:**

- The typical request adds well under 1 ms. The p95 tail comes from each
  run's first ~250 ms: a brand-new key needs one bcrypt check before it is
  cached, and requests that arrive meanwhile wait for it.
- On this laptop one gateway tops out at roughly 1,900–2,000 req/s, with
  k6 and every other service competing for the same CPUs.
- The docs' earlier "5,000+ req/s" and "≤10 ms p99" were design targets,
  not measurements. The p99 target has not been shown; the p95 above is
  higher than 10 ms because of the cold-key wait.

**Before the auth fix** (same setup, 200 req/s): median 16 ms, p95 1.8 s,
max 8.6 s. Every concurrent request on a cold key ran its own Postgres
lookup and ~250 ms bcrypt check, and this repeated every time the cache
entry expired (60 s). Concurrent misses now share one lookup
(`gateway/internal/auth/auth.go`).

**Reproduce:**

```bash
MOCK_PROVIDER_LATENCY_MIN_MS=0 MOCK_PROVIDER_LATENCY_MAX_MS=0 make up
make seed
TARGET_RATE=1000 DURATION=20s make bench
```

The k6 threshold `allowed_request_duration p(99)<10` only makes sense in
this zero-delay mode; with the default 50–500 ms mock delay it always fails.
