# Budget overshoot under a concurrent burst

**Question:** when many agents fire at once against a nearly empty budget,
does spend stay under the cap?

**Setup:** a fresh $0.50 budget, then 300 chat-completion calls released at
the same instant (`scripts/overshoot.py`). Each call asks `mock-large`
($5 / $25 per 1M tokens) for up to 800 tokens and costs about $0.0027.
Upstream latency is 50–500 ms for both systems. Spend is added up on the
client from each response's `usage` and the model that served it, so both
systems are measured the same way. Raw rows: [`overshoot.jsonl`](overshoot.jsonl).
Run on a laptop (Docker Desktop, 8 CPU), 10 Dec 2026.

| | Calls served (of 300) | Spent | Over cap |
|---|---|---|---|
| Budget Governor, budget only | 176 (all 3 runs) | $0.481 | 0% |
| Budget Governor, with advisor rerouting (default) | 290–298 (~175 on `mock-large`, the rest on `mock-small`) | $0.479–0.482 | 0% |
| LiteLLM 1.113.1, key `max_budget` | 111–115 | $0.265–0.275 | 0% |

**What this shows:**

- Neither system overshoots. An older assumption that LiteLLM overshoots
  under bursts did not hold for 1.113.1, so this is not claimed.
- Budget Governor turns about 96% of the budget into served calls, against
  about 54% for LiteLLM in this setup. The reservation for each call is
  refunded down to the actual cost the moment the call returns, so the
  next caller can use it. Why LiteLLM stops earlier was not investigated.
- With the advisor on, calls that don't fit are rerouted to a cheaper model
  instead of rejected, so nearly every agent call still gets an answer.

**Reproduce:**

```bash
make up && make seed
python3 scripts/overshoot.py governor --cap 0.50 --burst 300

docker compose -p bgov-litellm -f loadtest/litellm/docker-compose.yml up -d
python3 scripts/overshoot.py litellm --cap 0.50 --burst 300
```

For the budget-only row, start the gateway with `ADVISOR_URL` pointing at
nothing (it falls back to a plain 429 when the advisor is unreachable).
