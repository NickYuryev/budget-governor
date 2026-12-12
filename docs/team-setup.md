# Running Budget Governor for your team

You have one company Anthropic (or OpenAI) key and a few people running AI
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
cp .env.example .env      # set ANTHROPIC_API_KEY and/or OPENAI_API_KEY
make up
```

Members never see this key. Change `PLATFORM_BOOTSTRAP_TOKEN` in `.env`
before exposing the server to anyone.

## 2. Create the team and its members

```bash
python3 scripts/team.py init my-team --daily 100
# copy the two export lines it prints (keep the admin key private)

python3 scripts/team.py add bob   --daily 25
python3 scripts/team.py add sarah --daily 25
python3 scripts/team.py add kyle  --daily 25
```

Each `add` prints that member's key and setup lines. The key is shown once.

A cap is a hard limit on spend per day (UTC): a member with $25 can't spend
more than $25 between two midnights, and changing a cap counts what they
have already spent that day. When a member is close to their cap, the gateway may switch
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

`team.py add` (and `rotate`) prints a ready `opencode.json` for the member:
the provider block pointing at the gateway, with exactly the models the
gateway can serve them (`GET /v1/models`). They save it as
`~/.config/opencode/opencode.json` (or merge its `provider` block), run
`export BG_API_KEY=<their key>`, and pick a `budget-governor/...` model.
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

```bash
python3 scripts/team.py list               # caps and last-24h spend
python3 scripts/team.py cap bob --daily 40 # raise or lower a cap
python3 scripts/team.py cap --daily 150    # the team cap
python3 scripts/team.py rotate bob         # lost key: revoke + reissue
python3 scripts/team.py remove kyle        # left the team: revoke keys
```

Cap changes and revoked keys apply to the next request: Postgres notifies
the gateway on every change. If that notification is ever missed, the
gateway still re-reads within `BUDGET_CACHE_TTL_SECONDS` (budgets) and
`AUTH_CACHE_TTL_SECONDS` (keys). Removed members keep their
spend history.

Grafana (http://localhost:3000) has the charts.

## 5. Get alerted in Slack

Create a Slack incoming webhook and save its URL to
`observability/alertmanager/slack_webhook` (gitignored), then
`make up` again. You will get `MemberNearDailyCap` when anyone (or the team
as a whole) passes 80% of their daily cap, plus the existing burn-rate,
drift and gateway-health alerts. Without the file, alerts still show at
http://localhost:9093.

## Known gaps

* There is no web admin page; `team.py` and Grafana are the interface.
* On the AWS deploy, spend is written to DynamoDB, while `team.py list`, the
  control plane's spend API and the Slack alert read Postgres. Until that
  is reconciled, those show $0 on AWS (caps are still enforced).
