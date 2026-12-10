# Load test against the AWS deployment

**Question:** how much traffic does the deployed gateway take, and does
anything break?

**Setup, 10 Dec 2026 (~22:54–22:58 UTC):** k6 `loadtest/fanout_burst.js`
(500 simulated agents, `ramping-arrival-rate`, 30 s per run) from a laptop
in London against the public ALB in `eu-west-2`. Stack as deployed:

- **Gateway:** one Fargate Spot task, 0.25 vCPU / 512 MB, image `dfb821a`.
- **Spend records:** ElastiCache `cache.t4g.micro` for budgets, DynamoDB
  on-demand.
- **Traffic:** a fresh tenant with a large budget, mock models only (no
  LLM spend). The mock provider waits 50–500 ms per call, so most of the
  latency below is that simulated provider time, not the gateway.

| Target | Achieved (k6 average, incl. ramp-up) | Failed requests | Latency median / p90 / p95 / max | Gateway CPU (peak minute) |
|---|---|---|---|---|
| 200 req/s | 178 req/s | 0 | 289 / 469 / 490 ms / 1.4 s | 20% |
| 500 req/s | 422 req/s | 0 | 290 / 471 / 494 ms / 1.4 s | 44% |
| 1,000 req/s | 820 req/s | 0 | 290 / 477 / 499 ms / 2.3 s | 70% |
| 2,500 req/s | 1,935 req/s | 0 | 336 / 534 / 589 ms / 4.2 s | **99.5%** |

ALB: zero 5xx at any rate; p99 target response time 1.27 s in the busiest
minute. Redis engine CPU peaked at 10%.

**Reading it:**

- **One 0.25 vCPU task tops out at roughly 1.9–2k req/s.** At that point
  its CPU is pegged; Redis is nowhere near its limit. Above ~1k req/s the
  gateway starts adding visible latency (median +45 ms at the top rate).
- **Going faster means scaling the service out** (more tasks behind the
  ALB). Budgets stay correct across tasks because the check is one Redis
  script.

**Problem found: spend records are lost under load.**

- **DynamoDB throttled writes during the burst:** 964 in the 1,000 req/s
  minute, 3,417 in the 2,500 req/s minute.
- **Lost records:** the gateway logged 164 failed batches. DynamoDB holds
  107,260 spend records for the test tenant, against 153,245 successful
  calls, so **~46k (30%) are missing**.
- **Cause, in `DynamoSpendSink.WriteBatch`:** throttled items get one
  immediate retry with no backoff. If any remain, the function returns,
  and every later 25-item chunk in that batch is never sent.
- **Not counted:** the failure is logged but not added to
  `spend_write_dropped_total`.
- **No second copy on AWS:** the deployed stack runs with
  `SPEND_BACKEND=dynamo`, so DynamoDB is the only spend record. The control
  plane's spend API, reconciliation and the Grafana spend panels read
  Postgres, so on AWS they show no spend at all.

Budget enforcement itself is unaffected: it runs in Redis, before the call.

**Reproduce:** create a tenant inside the VPC (see `docs/aws-deploy.md`,
"Seed demo tenants"), then:

```bash
docker run --rm -i -e GATEWAY_URL=http://<alb-dns> -e API_KEY=<key> \
  -e TARGET_RATE=1000 -e DURATION=30s -v "$PWD/loadtest:/scripts:ro" -w /scripts \
  grafana/k6:0.54.0 run fanout_burst.js
```

## After the fix (commit `a66a535`, ~23:09–23:12 UTC)

**The fix:** shard each tenant over 10 partition keys, retry throttled
items with backoff, keep going after a failed chunk, and count every lost
event in `spend_write_dropped_total`.

**Records:** 80,388 successful calls across the 1,000 and 2,500 req/s
runs produced exactly 80,388 DynamoDB records. **0 lost.** DynamoDB
reported 1 throttled write, against 4,381 before.

**Throughput, not yet explained:**

| Target | Achieved | Median | p95 |
|---|---|---|---|
| 1,000 req/s | 827 req/s | 391 ms | 648 ms |
| 2,500 req/s (two runs) | 942 / 946 req/s | 1.8 s | 2.6 s |

- **The new task saturates sooner:** CPU hit 99% at the 1,000 req/s
  step, where the earlier task sat at 70%.
- **Two possible causes, not yet separated:**
  - the redeploy landed on a different Fargate Spot host;
  - the sink now writes every record (before, ~30% were silently dropped,
    which saved CPU).
- **How to separate them:** redeploy the earlier image `dfb821a` and
  re-run the same test. Until then, quote ~1k req/s per 0.25 vCPU task,
  not ~1.9k.
