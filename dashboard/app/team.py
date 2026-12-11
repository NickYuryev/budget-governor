"""The demo team: who's on it, what their agents do, and how it is set up
through the control plane (team = tenant, person = agent with its own key)."""
from __future__ import annotations

import json
import os
import time
from dataclasses import asdict, dataclass, field
from pathlib import Path

import httpx

PREMIUM = "openai/gpt-4.1-mini"
STANDARD = "mistralai/mistral-small-3.2-24b-instruct"
BUDGET = "mistralai/mistral-nemo"


@dataclass(frozen=True)
class Member:
    key: str
    name: str
    role: str
    model: str
    prompt_tokens: tuple[int, int]  # simulated prompt size range
    max_tokens: int
    pause_s: tuple[float, float]  # think time between calls
    task: str  # what the live-mode prompt asks for
    maxxer: bool = False


MEMBERS = [
    Member("priya", "Priya", "Tech lead, code-review agent", PREMIUM, (2500, 4000), 700, (4, 7),
           "Review this function for bugs in two sentences: def avg(xs): return sum(xs)/len(xs)"),
    Member("sam", "Sam", "Research agent", STANDARD, (1200, 2000), 500, (3, 5),
           "In two sentences, what is a token bucket rate limiter?"),
    Member("jonas", "Jonas", "Support triage agent", BUDGET, (600, 1000), 300, (2, 4),
           "Classify this ticket as bug, billing or question: 'I was charged twice this month.'"),
    Member("max", "Max", "Pastes the whole repo into every prompt", PREMIUM, (2500, 4000), 700, (3, 5),
           "Summarise what this codebase does in one sentence.", maxxer=True),
]

# Max's behaviour once he starts token-maxxing: giant prompts, long replies, two agents at once.
MAXX_PROMPT_TOKENS = (50_000, 70_000)
MAXX_MAX_TOKENS = 4000
MAXX_PAUSE_S = (1.5, 2.5)
MAXX_LOOPS = 2

# Daily budgets. Simulated mode is priced like the real models, so these
# are "real" dollars, just never spent. Live mode is scaled down hard.
SIM_TEAM_USD, SIM_PERSON_USD = 2.00, 0.50
LIVE_TEAM_USD, LIVE_PERSON_USD = 0.008, 0.002  # sized so ~40 real calls reach the caps
UNCAPPED_PERSON_USD = 1000.0  # "no per-person cap": only the team budget applies


@dataclass
class TeamState:
    tenant_id: str
    admin_key: str
    members: dict[str, dict] = field(default_factory=dict)  # key -> {agent_id, api_key}
    per_person_caps: bool = True
    live: bool = False
    team_usd: float = SIM_TEAM_USD
    person_usd: float = SIM_PERSON_USD
    created_at: float = field(default_factory=time.time)


class Team:
    def __init__(self, controlplane_url: str, platform_token: str, data_dir: str | Path):
        self.cp = controlplane_url.rstrip("/")
        self.platform_token = platform_token
        self.path = Path(data_dir) / "team.json"
        self.state: TeamState | None = None
        if self.path.exists():
            self.state = TeamState(**json.loads(self.path.read_text()))

    def _save(self) -> None:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        tmp = self.path.with_suffix(".tmp")
        tmp.write_text(json.dumps(asdict(self.state)))
        os.chmod(tmp, 0o600)  # holds API keys
        tmp.replace(self.path)

    async def create(self, client: httpx.AsyncClient, per_person_caps: bool, live: bool) -> TeamState:
        """A fresh team (new tenant) so every run starts with untouched budgets."""
        platform = {"X-Platform-Token": self.platform_token}
        r = await client.post(f"{self.cp}/v1/tenants", headers=platform,
                              json={"name": f"acme-ai-team-{int(time.time() * 1000)}"})
        r.raise_for_status()
        tenant_id = r.json()["id"]
        r = await client.post(f"{self.cp}/v1/tenants/{tenant_id}/api-keys", headers=platform,
                              json={"scopes": ["admin"], "label": "dashboard"})
        r.raise_for_status()
        admin = {"Authorization": f"Bearer {r.json()['api_key']}"}

        team_usd, person_usd = (LIVE_TEAM_USD, LIVE_PERSON_USD) if live else (SIM_TEAM_USD, SIM_PERSON_USD)
        state = TeamState(tenant_id=tenant_id, admin_key=admin["Authorization"][7:],
                          per_person_caps=per_person_caps, live=live, team_usd=team_usd, person_usd=person_usd)
        await self._budget(client, admin, tenant_id, None, team_usd)
        for m in MEMBERS:
            r = await client.post(f"{self.cp}/v1/agents", headers=admin, json={"name": m.name})
            r.raise_for_status()
            body = r.json()
            state.members[m.key] = {"agent_id": body["id"], "api_key": body["api_key"]}
            await self._budget(client, admin, tenant_id, body["id"],
                               person_usd if per_person_caps else UNCAPPED_PERSON_USD)
        self.state = state
        self._save()
        return state

    async def _budget(self, client, admin, tenant_id, agent_id, usd) -> None:
        r = await client.post(f"{self.cp}/v1/budgets/{tenant_id}", headers=admin, json={
            "agent_id": agent_id, "dollar_limit": usd,
            "token_limit": 100_000_000, "refill_rate_per_min": 0, "period_seconds": 86400,
        })
        r.raise_for_status()

    async def snapshot(self, client: httpx.AsyncClient) -> dict:
        """Spend per person and team, plus the recent-calls feed, from the control plane."""
        s = self.state
        admin = {"Authorization": f"Bearer {s.admin_key}"}
        spend, events = await client.get(f"{self.cp}/v1/spend/{s.tenant_id}?window=24h", headers=admin), \
            await client.get(f"{self.cp}/v1/spend/{s.tenant_id}/events?limit=40", headers=admin)
        spend.raise_for_status()
        events.raise_for_status()
        return {"spend": spend.json(), "events": events.json()}
