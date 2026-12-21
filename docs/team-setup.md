# Running Budget Governor for your team

You have one company OpenRouter, Anthropic or OpenAI key and a few people running AI
agents. This page sets it up so each person has their own cap, nobody can
spend from anyone else's, and you hear about it before a cap is hit.

## The model, in one picture

```
                 your server (you run this once)
              ┌──────────────────────────────────────┐
 Bob's agent ─┤                                      │
 Sarah's    ──┤  Gateway: whose key is this?         ├──> Anthropic / OpenAI
 Kyle's     ──┤  is their cap and the team cap OK?   │    (the one real key
              │  yes -> forward. no -> 402.          │     lives only here)
              └──────────────────────────────────────┘
```

| Word in the code | What it means for you |
|---|---|
| tenant | your team |
| agent | one member (a person, or one bot you want capped separately) |
| task | optional, a sub-cap inside one member (`X-Task-Id` header) |

Two caps apply to every call: the member's own, and the team's. Whichever
runs out first blocks the call.

## 1. Run the stack and put the real key on it

```bash
make install              # or: make install ARGS=--simulate (no key, no spend)
```

`scripts/install.sh` checks Docker is running, writes `.env` with random
`POSTGRES_PASSWORD`, `REDIS_PASSWORD`, `PLATFORM_BOOTSTRAP_TOKEN` and
`GF_ADMIN_PASSWORD`, asks for your OpenRouter key without echoing it (and
then sets `OPENROUTER_SIMULATE=false`), runs `make up`, waits until the
gateway and console answer, and prints the console URL and this machine's
LAN address. Re-running it never replaces a secret already in `.env`. For
`ANTHROPIC_API_KEY` or `OPENAI_API_KEY`, add them to `.env` and `make up`.

Members never see the provider key. The stack restarts with Docker
(`restart: unless-stopped`) until `make down`.

What listens where: the gateway (8080) and the console (4000) on every
interface, for teammates. Postgres, Redis, the control plane (8081), the
advisor and all monitoring ports on 127.0.0.1 only. `make up` starts the
core; `make up-all` adds the `monitoring` profile (Prometheus, Alertmanager,
Grafana, exporters, reconciliation), which budgets don't depend on.

## 2. Create the team and its members

Open http://localhost:4000 and fill in the form. Do it before others can reach
the machine: whoever submits it first sets the manager password.

* **Budget:** a total for the whole event, which never resets, or an amount
  per day (UTC). Every member's cap works the same way.
* **Gateway address:** what teammates' laptops use to reach this machine.
  `localhost` only works on this one. `make install` prints it; otherwise
  on a Mac `ipconfig getifaddr en0` (Linux: `hostname -I`) gives the
  address; use `http://<that>:8080`.

**Add member** gives each person a key and the lines to run. The key is shown
once; **New key** replaces it.

The same from a terminal (a separate team; the console only shows its own):

```bash
python3 scripts/team.py init my-team --total 100   # or --daily 100
# copy the two export lines it prints (keep the admin key private)

python3 scripts/team.py add bob   --total 25
python3 scripts/team.py add sarah --total 25
```

A cap is a hard limit: a member with $25 can't spend more than $25 in total,
or between two midnights if it is daily. Changing a cap counts what they have
already spent. When a member is close to their cap, the gateway may switch
a call to a cheaper model before it blocks them. They always see it: the reply
starts with a one-line `[Budget Governor]` notice naming both models. Agent
requests (ones that send tools, like opencode's) only switch to models in
`REROUTE_TOOL_MODELS` (default `mistralai/mistral-small-3.2-24b-instruct`,
which completed opencode edits in testing; `mistral-nemo` did not) and are
never cut short. When nothing fits, the gateway answers `402` with a
sentence saying which cap ran out and when it resets. It uses 402 rather
than 429, like OpenRouter does for spent credits, because agents retry a
429 for a minute or more before showing it.

## 3. What each member does

Point their agent's OpenAI-compatible client at the gateway with their own
key:

```bash
export OPENAI_BASE_URL=https://your-gateway/v1
export OPENAI_API_KEY=<their bg_live_ key>
```

They can use Claude models through it: send `"model": "claude-sonnet-5"`
(or any `claude-*`) and the gateway routes it to Anthropic.

Agent features work: tools, tool calls and tool results, image and other
content parts, and streaming. For OpenAI models the request is forwarded
unchanged; for Claude models the gateway translates it to Anthropic's
format and back, so the agent's tool loop sees normal OpenAI responses.

### OpenCode

The member runs the lines from **Add member** (or `team.py add`). They
download `GET /v1/opencode.json`, which lists the models the gateway can serve,
to `~/.config/opencode/budget-governor.json` and point `OPENCODE_CONFIG` at
it. opencode merges that with the member's own config, so their other providers
stay. They pick a `budget-governor/...` model. To keep it for new terminals,
add the two `export` lines and the `bg-left` line to their shell profile.

`bg-left` shows what they have left, from the same live counters the
gateway enforces:

```
$ bg-left
priya: You have $3.20 of $10.00 left (total). Team: $41.00 of $50.00 left (total).
```

It calls `GET /v1/me?format=text` with their key. Without `format=text`,
`GET /v1/me` returns JSON: `name`, `agent_id`, `cap_usd`, `spent_usd`,
`left_usd`, `period` (`total`, `daily` or `<n>s`), `window_seconds`, and
`team` with the same fields for the team cap. A member with no cap of their
own gets only `team`.
Other agents built on OpenAI-compatible clients (the AI SDK, LangChain,
aider, Continue, ...) are set up the same way: base URL plus key.

Through OpenRouter every model with a fixed price works (about 450),
priced from OpenRouter's public model list at startup and hourly; each
call is then billed at the cost OpenRouter reports for it. To offer fewer,
set `OPENROUTER_MODELS` to globs, e.g. `anthropic/*,openai/gpt-5*`.
Near a cap, requests still move down the built-in cheap ladder
(`mistral-small-3.2`, `mistral-nemo`), never to an arbitrary model.

A model the gateway can't serve, because it has no price (so it couldn't
be capped) or its provider has no key here, gets a `404 model_not_found`
with the closest available name: `model "openai/gpt-4.1-minii" is not
available here. Did you mean "openai/gpt-4.1-mini"?`

**Not supported yet:** Codex (it only speaks OpenAI's Responses API,
`/v1/responses`) and Claude Code (Anthropic's Messages API,
`/v1/messages`).

Their key always spends as them. Setting `X-Agent-Id` to someone else
gets a 403 `agent_mismatch`; leaving it out is fine.

## 4. Day to day

Everything is on the console: drag a cap, replace a key, remove someone, or
change the team budget under **Budget settings**. "Calls left" divides what a
member has left by their own average cost per call over the last 24 hours.

Forgot the manager password? Run `make reset-password` on the machine. The
team and everyone's keys stay.

In a terminal:

```bash
python3 scripts/team.py list               # caps and what's been spent of them
python3 scripts/team.py cap bob --total 40 # raise or lower a cap
python3 scripts/team.py cap --total 150    # the team cap
python3 scripts/team.py rotate bob         # lost key: revoke + reissue
python3 scripts/team.py remove kyle        # left the team: revoke keys
```

Cap changes and revoked keys apply to the next request: Postgres notifies
the gateway on every change. If that notification is ever missed, the
gateway still re-reads within `BUDGET_CACHE_TTL_SECONDS` (budgets) and
`AUTH_CACHE_TTL_SECONDS` (keys). Removed members keep their
spend history.

Grafana (http://localhost:3000, after `make up-all`; user `admin`, password
`GF_ADMIN_PASSWORD` in `.env`) has the charts.

## 5. Get alerted in Slack

Create a Slack incoming webhook and save its URL to
`observability/alertmanager/slack_webhook` (gitignored), then
`make up-all` again. You will get `MemberNearDailyCap` when anyone (or the team
as a whole) passes 80% of their daily cap, plus the existing burn-rate,
drift and gateway-health alerts. Without the file, alerts still show at
http://localhost:9093.

## Known gaps

* The console manages one team and can't take over a team made with `team.py`.
* The console and gateway speak plain HTTP. Put a TLS proxy in front before
  using them outside a network you trust.
* On the AWS deploy, spend is written to DynamoDB, while `team.py list`, the
  control plane's spend API and the Slack alert read Postgres. Until that
  is reconciled, those show $0 on AWS (caps are still enforced).
