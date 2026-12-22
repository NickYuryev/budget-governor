<p align="center">
  <img src="docs/assets/hero.svg" alt="Budget Governor: each teammate's AI agent goes through one gateway that forwards affordable calls and blocks the rest" width="100%">
</p>

<p align="center">
  <b>Give every teammate's AI agent its own spending cap, on one shared API key.</b><br>
  A drop-in gateway for OpenAI-compatible agents. Runaway loops get a <code>402</code>, not your credit card.
</p>

<p align="center">
  <a href="#try-it-in-2-minutes"><img alt="Try it" src="https://img.shields.io/badge/try_it-2_minutes-1d1b17?style=for-the-badge"></a>
  <a href="docs/team-setup.md"><img alt="Team setup" src="https://img.shields.io/badge/team_setup-10_minutes-5a554b?style=for-the-badge"></a>
  <a href="LICENSE"><img alt="MIT license" src="https://img.shields.io/badge/license-MIT-c8391f?style=for-the-badge"></a>
</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/gateway-Go-00ADD8?logo=go&logoColor=white">
  <img alt="Python" src="https://img.shields.io/badge/control_plane-FastAPI-009688?logo=fastapi&logoColor=white">
  <img alt="Redis" src="https://img.shields.io/badge/budgets-Redis-DC382D?logo=redis&logoColor=white">
  <img alt="Postgres" src="https://img.shields.io/badge/ledger-Postgres-4169E1?logo=postgresql&logoColor=white">
  <img alt="Grafana" src="https://img.shields.io/badge/dashboards-Grafana-F46800?logo=grafana&logoColor=white">
  <img alt="Works with" src="https://img.shields.io/badge/works_with-OpenCode_·_AI_SDK_·_LangChain-222">
</p>

---

## The problem

Your team shares one Anthropic or OpenAI key. Several people run coding agents
on it all day. One agent gets stuck in a loop at 2am, and you find out when the
invoice arrives.

## The fix

Put **Budget Governor** in the middle. The real key lives only on your server.
Each teammate gets their **own key with their own daily cap**. Every AI call is
checked before it is sent:

| Feature | What it means |
|---|---|
| **Per-person keys** | Bob's key always spends Bob's budget. He can't use Sarah's, and he never sees the real key. |
| **Hard caps** | Over budget means a `402` with a plain message ("Not enough left in your $25.00 cap... resets at 00:00 UTC"). Only that person stops. Everyone else keeps working. |
| **Caps mean caps** | A $25/day cap is at most $25 per day. Lower it mid-day and it counts what was already spent. Event totals that never reset work too. |
| **Soft landing** | Running low? The gateway can switch the call to a cheaper model before blocking it. |
| **Real agent support** | Tools, tool calls, images and streaming all work, for both GPT and Claude models. |
| **Slack alerts** | "kyle has used 80% of their daily cap", while it is happening, not after. |
| **Bill checking** | A job compares the gateway's records with the provider's real bill and flags gaps. |

<p align="center">
  <img src="docs/assets/terminal-demo.svg" alt="Terminal: adding a member, listing spend per member, and a 429 when one member hits their cap" width="820">
</p>

The full stack also deploys to AWS (ECS Fargate · ALB · ElastiCache Redis ·
DynamoDB · RDS Postgres) via a self-destructing 29-day Terraform
module at `~$78/mo`. See [docs/aws-deploy.md](docs/aws-deploy.md).

---

## How it works, in 30 seconds

```
  Bob's agent ──┐                                ┌──► Anthropic
  Sarah's     ──┼──►  GATEWAY  ① who is this?    ├──► OpenAI
  Kyle's      ──┘             ② can they afford it?
                              ③ forward, or block with 402
                              ④ record the real cost
```

1. **Who is this?** The gateway looks up the key. Each key belongs to one person.
2. **Can they afford it?** It estimates the cost and checks two wallets in
   Redis at once: the person's and the team's. Both must have room.
3. **Forward or block.** If yes, the call goes to Anthropic or OpenAI with the
   real key. If no, it can try a cheaper model, otherwise it returns `402`.
4. **Record.** The real cost comes back, the estimate is corrected, and one row
   lands in the Postgres ledger. Dashboards and alerts read from there.

Want the full picture? See [How it fits together](#how-it-fits-together) below.

---

## Try it in 2 minutes

No API keys needed. Models whose name starts with `mock-` are answered by a
built-in fake provider with realistic latency and real pricing math.

```bash
git clone https://github.com/NickYuryev/budget-governor.git
cd budget-governor
```

```bash
make install ARGS=--simulate   # .env with random secrets, start (Docker), wait
```

```bash
make demo    # watch one agent get allowed, throttled, rerouted, blocked
```

Then open:

| What | URL | Login |
|---|---|---|
| Manager console | the setup link `make install` prints, then http://localhost:8080 | the password you set on first visit |
| Demo team board | http://localhost:8080/demo | |
| Grafana dashboards (`make up-all`) | http://localhost:3000 | `admin` / `GF_ADMIN_PASSWORD` in `.env` |
| Alerts (`make up-all`) | http://localhost:9093 | |
| Prometheus (`make up-all`) | http://localhost:9091 | |

`make up` starts the core: gateway, console, control plane, cost advisor,
Postgres, Redis. `make up-all` (or `MONITORING=1 make up`) adds the
`monitoring` profile: Prometheus, Alertmanager, Grafana, exporters and the
reconciliation job. Budgets are enforced the same either way. Everything
restarts with Docker until `make down`.

Only one port listens on your network: 8080, a small Caddy proxy that sends
`/v1/*` to the gateway and everything else to the console. Postgres, Redis
(password-protected), the control plane and the monitoring ports answer on
127.0.0.1 only.

Other commands: `make seed` (demo data), `make smoke` (end-to-end check),
`make bench` (load test), `make logs`, `make down`.

### Watch one person drain a shared account

The demo board at http://localhost:8080/demo runs four people's agents
through the gateway on one OpenRouter account: Priya (code review on
`gpt-4.1-mini`), Sam (research on `mistral-small-3.2`), Jonas (ticket triage
on `mistral-nemo`) and Max. Press **Start run**, then **Token spike: Max**: Max starts pasting a whole
repo into every prompt.

- **Member caps on:** the gateway moves Max's calls down to
  `mistral-nemo`, then blocks him at his own cap. The other three keep
  working and the team keeps most of its budget.
- **Member caps off** (team budget only): Max drains the team budget in
  about a minute and everyone is blocked until tomorrow.

By default it is simulated: the same model IDs and prices, answered by the
mock provider, so it costs nothing. To run it on real models, run
`make install` and give it your OpenRouter key (or put it in `.env` and start
with `OPENROUTER_SIMULATE=false make up`).
Live mode uses budgets of $0.002 per person and $0.008 for the team, and
stops after `LIVE_MAX_CALLS` (40) real calls. One live run costs about $0.002.

---

## Set it up for your team

**1. Install and start it** on the laptop teammates will reach:

```bash
make install    # asks for your OpenRouter key (hidden); --simulate to skip
```

It writes `.env` with random passwords and tokens (re-running never replaces
them), starts the stack, waits until it is healthy and prints the team
address and a setup link. If this machine is signed in to
[Tailscale](https://tailscale.com/download), it offers to serve the team on
`https://<machine>.<tailnet>.ts.net`, which only people on your tailnet can
reach. Otherwise teammates use `http://<lan-ip>:8080` on the same network.
For direct OpenAI or Anthropic models, add `OPENAI_API_KEY` /
`ANTHROPIC_API_KEY` to `.env` and run `make up`.

**2. Create the team** by opening the setup link on this machine (lost it?
`make setup-link`). Only that link can create the team. Set a name, a budget
for the whole event (or per day), an optional end time after which every
call is refused, and a manager password. Then **Add member** for each person
and send them the invite link it shows. The link works once, for 24 hours,
and shows one command:
`curl -fsS <team address>/join/<code>.sh | sh`. That saves their key for
every new terminal, points opencode at the gateway next to their own
providers, and checks the connection. `bg-left` prints what they have left, for example
`You have $3.20 of $10.00 left (total). Team: $41.00 of $50.00 left (total).`
(it calls `GET /v1/me?format=text`; without `format` it returns JSON).

**3. Run it from the same page:** spend, calls left and status per person,
updated every two seconds. Drag a cap and it applies to that person's next
call.

Prefer a terminal? `scripts/team.py` does the same job. Each team is managed
from where it was created, the console or the script.

```bash
python3 scripts/team.py init my-team --total 100   # or --daily 100; prints your admin key
```

```bash
python3 scripts/team.py add bob --total 25         # prints Bob's key + setup lines
```

| Command | What it does |
|---|---|
| `team.py list` | Everyone's cap and what they've spent of it |
| `team.py cap bob --total 40` | Change Bob's cap |
| `team.py cap --total 150` | Change the team cap |
| `team.py rotate bob` | Bob lost his key: kill it, issue a new one |
| `team.py remove kyle` | Cut someone off (history is kept) |

**4. Optional: Slack alerts.** Save a Slack incoming-webhook URL to
`observability/alertmanager/slack_webhook` and run `make up-all`.

Full guide: **[docs/team-setup.md](docs/team-setup.md)**

---

## Connect your agents

Each teammate points their agent at the gateway with their own key. That is
the only change they make.

```bash
export OPENAI_BASE_URL=https://your-gateway/v1
export OPENAI_API_KEY=<their bg_live_ key>
```

They can call Claude through it too: use `"model": "claude-sonnet-5"` and the
gateway translates to Anthropic and back.

<details>
<summary><b>OpenCode config</b></summary>

`~/.config/opencode/opencode.json`:

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "budget-governor": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "Budget Governor",
      "options": {
        "baseURL": "https://your-gateway/v1",
        "apiKey": "{env:BG_API_KEY}"
      },
      "models": {
        "claude-sonnet-5": { "name": "Claude Sonnet 5" },
        "gpt-4o-mini": { "name": "GPT-4o mini" }
      }
    }
  }
}
```

</details>

| Client | Works? |
|---|---|
| OpenCode, Vercel AI SDK, LangChain, aider, Continue, OpenAI SDKs | via `/v1/chat/completions`; `GET /v1/models` lists what each key can use, and `GET /v1/opencode.json` is a ready opencode config |
| Codex (Responses API, `/v1/responses`) | Not yet |
| Claude Code (Messages API, `/v1/messages`) | Not yet |

---

## What happens when someone runs low

```
 Bob can't afford this call
        │
        ▼
 Cost Advisor (an LLM, 300ms max): "try a smaller model?"
        │
        ▼
 Policy engine (plain rules, always has the final say)
        │
   ┌────┴─────────────────────┐
   ▼                          ▼
 cheaper option fits        nothing fits
 → run it; the reply starts  → 402 over_agent_budget
   with a one-line notice     Bob's agent stops. Nobody else does.
```

The AI advisor only **suggests**. It can never approve spending.

---

## Does it hold under a burst, and why not just LiteLLM?

LiteLLM's proxy already has per-key budgets, so we measured both. 300 calls
released at once against a fresh $0.50 budget, same prices and latency:

| | Calls served | Spent | Over cap |
|---|---|---|---|
| Budget Governor | 290–298 of 300 (~175 on the requested model, the rest rerouted to a cheaper one) | $0.48 | 0% |
| Budget Governor, rerouting off | 176 | $0.48 | 0% |
| LiteLLM 1.113.1 | 111–115 | $0.27 | 0% |

Neither overspends. Budget Governor gets more work out of the same money:
each call reserves its worst-case cost, then gives the unused part back the
moment the call returns, and calls that no longer fit get a cheaper model
instead of being blocked. Method, raw numbers and how to rerun it:
[docs/evidence/overshoot.md](docs/evidence/overshoot.md).

If you only need simple per-key caps, LiteLLM has far more provider
integrations. Budget Governor is for teams running fan-out agents on a
shared key, where using the whole budget, per-task caps and rerouting matter.

---

## How it fits together

```mermaid
flowchart LR
    Agent["<b>Teammate's agent</b><br/>uses their own key"]
    Lead["<b>Team lead</b><br/>sets caps,<br/>watches spend"]
    Gateway["<b>Gateway</b> (Go)<br/>Who is this?<br/>Can they afford it?"]
    Control["<b>Control plane</b><br/>(Python)"]
    Redis[("<b>Redis</b><br/>live spend, per<br/>person and team")]
    Provider["<b>AI provider</b><br/>called with<br/>the real key"]
    Blocked["<b>Blocked (402)</b><br/>and told why"]
    Postgres[("<b>Postgres</b><br/>keys, caps,<br/>every call")]

    Agent ==>|"1. AI call"| Gateway
    Gateway <-->|"2. reserve the most it could<br/>cost, refund the rest after"| Redis
    Gateway ==>|"3. enough left: send it<br/>nearly out: cheaper model"| Provider
    Gateway -->|"too little left"| Blocked
    Gateway -->|"4. record the real cost"| Postgres
    Lead --> Control
    Control -->|"members, keys, caps"| Postgres

    classDef main fill:#1d4ed8,stroke:#1e3a8a,color:#ffffff
    classDef store fill:#fef3c7,stroke:#b45309,color:#1f2937
    classDef stop fill:#fee2e2,stroke:#b91c1c,color:#1f2937
    classDef plain fill:#f3f4f6,stroke:#6b7280,color:#1f2937
    class Gateway main
    class Redis,Postgres store
    class Blocked stop
    class Agent,Provider,Lead,Control plain
```

On AWS the gateway runs on Fargate behind a load balancer, Redis is
ElastiCache, Postgres is RDS, and the record of every call goes to DynamoDB.
The parts that work in the background (cost advisor, bill checking, alerts)
are in the table:

| Piece | Its one job | Code |
|---|---|---|
| **Gateway** | The checkpoint every AI call passes through | [`gateway/`](gateway/) |
| **Redis** | Live wallets: how much each person and the team have left | [`checkAndDecrement.lua`](gateway/internal/budget/checkAndDecrement.lua) |
| **Postgres** | The record: team, members, hashed keys, caps, one row per call | [`migrations/`](migrations/) |
| **Control plane** | Admin API behind `team.py` | [`controlplane/`](controlplane/) |
| **Cost advisor** | Suggests cheaper options under budget pressure | [`advisor/`](advisor/) |
| **Policy engine** | Fixed rules that decide what actually happens | [`gateway/internal/policy/`](gateway/internal/policy/) |
| **Reconciliation** | Checks the ledger against the provider's real bill | [`reconciliation/`](reconciliation/) |
| **Observability** | Dashboards, alert rules, Slack routing | [`observability/`](observability/) |

<details>
<summary><b>Why it's built this way</b></summary>

- **One atomic Redis step.** Ten agents hitting the same wallet at once can't
  spend the same last dollar twice, and many gateway replicas can share one
  budget.
- **Estimate, then settle.** The real cost is only known after the answer, so
  the gateway reserves the worst case and refunds the difference.
- **Fail closed.** A team with no budget configured cannot spend at all.
- **Nothing slow on the hot path.** Keys and caps are cached in memory; spend
  is written to Postgres in the background.
- **LLM advises, rules decide.** See ADR-003 in
  [`docs/DECISIONS.md`](docs/DECISIONS.md).

</details>

---

## Repo map

```
gateway/          Go request path: auth, budgets, provider adapters, streaming, policy
controlplane/     FastAPI admin API: teams, members, keys, caps, spend, incidents
advisor/          Python cost advisor (LLM suggestions)
reconciliation/   Scheduled job comparing spend with provider billing
providers/        Shared Python pricing table
migrations/       SQL schema
observability/    Prometheus rules, Alertmanager, Grafana dashboards
scripts/          team.py, seed, smoke, demo, benchmark, migrate
loadtest/         k6 load tests
deploy/           docker-compose
docs/             Team setup, architecture, decisions, runbook
```

## Docs

- **[Team setup](docs/team-setup.md)**: the 10-minute guide for a real team
- **[Architecture](docs/ARCHITECTURE.md)**: request sequence, failure modes, scaling
- **[Decisions](docs/DECISIONS.md)**: why each big choice was made
- **[Runbook](docs/RUNBOOK.md)**: what to do when each alert fires

## Before trusting it with real money

- **Check the prices.** OpenRouter models are priced from OpenRouter's live
  model list (at startup, then hourly), and each call is billed at the cost
  OpenRouter reports. The direct OpenAI/Anthropic tables in
  [`gateway/internal/provider/pricing.go`](gateway/internal/provider/pricing.go)
  and [`providers/pricing.py`](providers/pricing.py) are hand-maintained and
  dated. Compare them with the providers' current pricing pages.
- **Change `PLATFORM_BOOTSTRAP_TOKEN`** in `.env` before exposing the server.
- **Billing reconciliation** needs org admin keys (`OPENAI_ADMIN_KEY`,
  `ANTHROPIC_ADMIN_KEY`), which are separate from normal API keys.

## Tests

```bash
make test
```

Runs every service's suite. The Python services each need their own venv
first: `python3 -m venv .venv && pip install -e ".[dev]"` inside the service
folder.

## License

[MIT](LICENSE)
