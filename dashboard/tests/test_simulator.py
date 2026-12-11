import asyncio
import sys
from pathlib import Path

import httpx

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))  # repo root, for providers/

from app import simulator as simmod  # noqa: E402
from app.simulator import Simulator  # noqa: E402
from app.team import MEMBERS  # noqa: E402


def run_one_member(monkeypatch, responses: list[httpx.Response], key: str = "jonas") -> simmod.MemberStats:
    """Drive one member's loop through a scripted gateway, then stop."""
    calls = iter(responses)

    def handler(request: httpx.Request) -> httpx.Response:
        try:
            return next(calls)
        except StopIteration:
            sim.running = False
            return httpx.Response(429, json={})

    sim = Simulator("http://gw")
    sim.stats = {m.key: simmod.MemberStats() for m in MEMBERS}
    sim.running = True
    sim._client = httpx.AsyncClient(transport=httpx.MockTransport(handler))
    member = next(m for m in MEMBERS if m.key == key)
    monkeypatch.setattr(simmod.random, "uniform", lambda a, b: 0)  # no waiting
    asyncio.run(sim._loop(member, "key", extra=False))
    return sim.stats[key]


def ok(model: str) -> httpx.Response:
    return httpx.Response(200, json={"model": model, "choices": [{"message": {"content": "hi"}}]})


def test_classifies_allowed_rerouted_blocked_and_ignores_not_ready(monkeypatch):
    jonas = next(m for m in MEMBERS if m.key == "jonas")
    st = run_one_member(monkeypatch, [
        httpx.Response(403, text='{"error":{"reason":"no_budget_configured"}}'),
        ok(jonas.model + "-2025-01-01"),  # OpenRouter version suffix still counts as the same model
        ok("mistralai/something-cheaper"),
    ])
    assert st.rerouted == 1
    assert st.blocked == 1  # the final scripted 429
    assert st.calls == 3  # the not-ready 403 is not counted


def test_filler_sizes_prompts_by_word_count():
    assert len(simmod.filler(500).split()) == 500
