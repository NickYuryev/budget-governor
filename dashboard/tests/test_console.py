"""The console against a fake control plane and gateway."""
import json
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path

import httpx
import pytest
from fastapi import FastAPI

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))  # repo root, for providers/

import hashlib  # noqa: E402
import hmac  # noqa: E402
import subprocess  # noqa: E402

from app.console import Console, build_join_router, build_router, hours_left, join_script, member_status, reset_password  # noqa: E402

NOW = datetime(2026, 12, 18, 12, 0, tzinfo=timezone.utc)
CODE = hmac.new(b"boot", b"console-setup", hashlib.sha256).hexdigest()[:32]
SETUP = {"team": "Hack", "password": "correct horse", "budget_usd": 50, "period": "total", "gateway_url": "http://10.0.0.5:8080", "setup_code": CODE}


def call(minutes_ago: float, cost: float = 0.01, decision: str = "allowed", reason: str = "", agent: str = "a1") -> dict:
    return {"created_at": (NOW - timedelta(minutes=minutes_ago)).isoformat(), "cost_usd": cost, "decision": decision,
            "decision_reason": reason, "agent_id": agent, "model": "m", "tokens_in": 1, "tokens_out": 1}


class Upstream:
    """Just enough control plane and gateway, in memory."""

    def __init__(self):
        self.agents: list[dict] = []
        self.budgets: dict[str | None, dict] = {}
        self.events: list[dict] = []

    def __call__(self, r: httpx.Request) -> httpx.Response:
        path, body = r.url.path, json.loads(r.content) if r.content else {}
        if path == "/v1/tenants":
            assert r.headers["X-Platform-Token"] == "boot"
            return httpx.Response(201, json={"id": "t1"})
        if path == "/v1/tenants/t1/api-keys":
            return httpx.Response(201, json={"api_key": "admin-key"})
        assert r.headers["Authorization"] == "Bearer admin-key"
        if r.url.host == "gw":
            return httpx.Response(200, json={"data": [{"agent_id": k or "", "spent_usd": 1.0} for k in self.budgets]})
        if path == "/v1/budgets/t1" and r.method == "POST":
            self.budgets[body["agent_id"]] = body
            return httpx.Response(200, json={})
        if path == "/v1/budgets/t1":
            return httpx.Response(200, json=[{**b, "task_id": None, "updated_at": "2026-12-18T00:00:00Z"} for b in self.budgets.values()])
        if path == "/v1/agents" and r.method == "POST":
            self.agents.append({"id": f"a{len(self.agents) + 1}", "name": body["name"], "active": True})
            return httpx.Response(201, json={**self.agents[-1], "api_key": "member-key"})
        if path == "/v1/agents":
            return httpx.Response(200, json=self.agents)
        if path.startswith("/v1/agents/"):
            agent = next(a for a in self.agents if a["id"] == path.split("/")[3])
            agent["active"] = r.method != "DELETE"
            return httpx.Response(204) if r.method == "DELETE" else httpx.Response(200, json={**agent, "api_key": "new-key"})
        if path == "/v1/spend/t1":
            return httpx.Response(200, json={"by_agent": [{"agent_id": "a1", "cost_usd": 1.0, "request_count": 12, "blocked_count": 2, "rerouted_count": 1}]})
        return httpx.Response(200, json=self.events)


@pytest.fixture
def env(tmp_path):
    up = Upstream()
    make = lambda: Console("http://cp", "http://gw", "boot", tmp_path, httpx.AsyncClient(transport=httpx.MockTransport(up)))  # noqa: E731

    def client(console=None):
        app = FastAPI()
        console = console or make()
        app.include_router(build_router(console, live=False))
        app.include_router(build_join_router(console, Path(__file__).resolve().parents[1] / "static"))
        return httpx.AsyncClient(transport=httpx.ASGITransport(app), base_url="http://console/api/console/")

    return up, client, tmp_path


async def test_everything_needs_a_session(env):
    _, client, _ = env
    async with client() as c:
        for method, path in [("GET", "state"), ("PUT", "team"), ("POST", "members"), ("PUT", "members/a1/cap"),
                             ("POST", "members/a1/rotate"), ("DELETE", "members/a1")]:
            assert (await c.request(method, path, json={})).status_code == 401, path
        c.cookies.set("bg_session", "9999999999." + "0" * 64)
        assert (await c.get("state")).status_code == 401


async def test_setup_signs_in_once_and_survives_a_restart(env):
    up, client, data = env
    async with client() as c:
        assert (await c.post("setup", json={**SETUP, "password": "short"})).status_code == 422
        r = await c.post("setup", json=SETUP)
        assert r.status_code == 200 and "httponly" in r.headers["set-cookie"].lower()
        assert up.budgets[None]["dollar_limit"] == 50 and up.budgets[None]["period_seconds"] == 0
        assert (await c.get("state")).status_code == 200
        assert (await c.post("setup", json=SETUP)).status_code == 409  # nobody can claim it again
    assert (data / "console.json").stat().st_mode & 0o777 == 0o600
    assert "correct horse" not in (data / "console.json").read_text()
    async with client() as c:  # a new Console reading the same data dir
        assert (await c.post("login", json={"password": "nope"})).status_code == 401
        assert (await c.post("login", json={"password": "correct horse"})).status_code == 200
        assert (await c.get("state")).json()["team"] == "Hack"


async def test_password_reset_keeps_the_team(env):
    _, client, data = env
    async with client() as c:
        await c.post("setup", json=SETUP)
        cookie = c.cookies["bg_session"]
    reset_password(data, "battery staple")
    async with client() as c:
        c.cookies.set("bg_session", cookie)
        assert (await c.get("state")).status_code == 401  # old sessions end
        assert (await c.post("login", json={"password": "correct horse"})).status_code == 401
        assert (await c.post("login", json={"password": "battery staple"})).status_code == 200
        assert (await c.get("state")).json()["team"] == "Hack"


async def test_member_lifecycle(env):
    up, client, _ = env
    async with client() as c:
        await c.post("setup", json=SETUP)
        r = (await c.post("members", json={"name": "Priya", "cap_usd": 10})).json()
        assert "BG_API_KEY=member-key" in r["setup"] and "http://10.0.0.5:8080/v1/opencode.json" in r["setup"]
        assert """alias bg-left='curl -sS -H "Authorization: Bearer $BG_API_KEY" "http://10.0.0.5:8080/v1/me?format=text"; echo'""" in r["setup"]
        assert (await c.post("members", json={"name": "Priya", "cap_usd": 10})).status_code == 409
        assert (await c.put("members/a1/cap", json={"cap_usd": 0})).status_code == 200
        assert up.budgets["a1"]["dollar_limit"] == 0
        assert (await c.put("members/a1/cap", json={"cap_usd": -1})).status_code == 422
        assert (await c.put("members/nope/cap", json={"cap_usd": 1})).status_code == 404
        # Everyone's cap follows the team's period.
        await c.put("team", json={"budget_usd": 60, "period": "daily", "gateway_url": "http://x:1"})
        assert {b["period_seconds"] for b in up.budgets.values()} == {86400}
        assert (await c.delete("members/a1")).status_code == 200
        assert (await c.get("state")).json()["members"] == []
        back = (await c.post("members", json={"name": "Priya", "cap_usd": 5})).json()  # same name: comes back
        assert "new-key" in back["setup"] and len(up.agents) == 1


async def test_calls_left_uses_the_members_own_average(env):
    up, client, _ = env
    async with client() as c:
        await c.post("setup", json=SETUP)
        await c.post("members", json={"name": "Priya", "cap_usd": 10})
        m = (await c.get("state")).json()["members"][0]
        assert m["calls_left"] == 90  # $9 left at $0.10 a served call
        await c.put("team", json={"budget_usd": 3, "period": "total", "gateway_url": "http://x:1"})
        m = (await c.get("state")).json()["members"][0]
        assert m["calls_left"] == 20  # the team's $2 runs out first
        up.events = [{**call(0, 0, "rejected", "over_agent_budget"), "created_at": "2099-01-01T00:00:00Z"}]
        m = (await c.get("state")).json()["members"][0]
        assert m["status"] == "blocked_cap" and m["calls_left"] == 0


def test_a_block_clears_once_the_cap_changes():
    blocked = call(5, 0, "rejected", "over_agent_budget")
    assert member_status(blocked, NOW - timedelta(hours=1), NOW) == "blocked_cap"
    assert member_status(blocked, NOW - timedelta(minutes=1), NOW) == "active"
    assert member_status(call(5, 0, "rejected", "over_tenant_budget"), NOW - timedelta(hours=1), NOW) == "blocked_team"
    assert member_status(call(5, 0, "rejected", "upstream_error"), NOW, NOW) == "error"
    assert member_status(call(5, reason="rerouted_from:x"), NOW, NOW) == "rerouted"
    assert member_status(call(50), NOW, NOW) == "idle"
    assert member_status(None, NOW, NOW) == "new"


def test_hours_left_uses_the_last_hour_only():
    assert hours_left(10, [call(0, 1), call(30, 1), call(90, 100)], NOW) == pytest.approx(2.5)  # $2 in 30 min
    assert hours_left(10, [call(0, 1), call(2, 1)], NOW) is None  # too little to go by
    assert hours_left(10, [], NOW) is None


async def test_only_the_installer_link_can_create_the_team(env):
    _, client, _ = env
    async with client() as c:
        assert (await c.post("setup", json={**SETUP, "setup_code": "guess"})).status_code == 403
        assert (await c.post("setup", json={**SETUP, "gateway_url": "http://x'; rm -rf ~;'"})).status_code == 422
        assert (await c.post("setup", json=SETUP)).status_code == 200


async def test_an_invite_works_once_and_only_for_its_member(env):
    up, client, _ = env
    async with client() as c:
        await c.post("setup", json=SETUP)
        r = (await c.post("members", json={"name": "Priya", "cap_usd": 10})).json()
        assert "member-key" not in str({k: v for k, v in r.items() if k != "setup"})  # the link, not the key
        code = r["invite_url"].rsplit("/", 1)[1]
        assert r["command"] == f"curl -fsS http://10.0.0.5:8080/join/{code}.sh | sh"
        for _ in range(2):  # chat apps fetch links for previews: looking must not use it up
            info = (await c.get(f"invites/{code}")).json()
            assert info["name"] == "Priya" and info["cap_usd"] == 10 and info["team"] == "Hack"
        assert (await c.get("state")).json()["members"][0]["status"] == "new"
        script = (await c.get(f"http://console/join/{code}.sh")).text
        assert (await c.get("state")).json()["members"][0]["status"] == "joined"
        assert "BG_API_KEY='member-key'" in script and "BG_URL='http://10.0.0.5:8080'" in script
        again = (await c.get(f"http://console/join/{code}.sh")).text
        assert "used or has expired" in again and "member-key" not in again
        assert (await c.get(f"invites/{code}")).status_code == 404

        new = (await c.post("members/a1/rotate")).json()  # a new key drops the old link
        old = new["invite_url"].rsplit("/", 1)[1]
        await c.post("members/a1/rotate")
        assert "used or has expired" in (await c.get(f"http://console/join/{old}.sh")).text
        assert (await c.get("http://console/join/whatever")).status_code == 200  # the page itself


def test_join_script_is_valid_sh():
    script = join_script("http://10.0.0.5:8080", "bg_live_abc-123")
    assert subprocess.run(["sh", "-n"], input=script, text=True).returncode == 0


async def test_the_budget_closes_at_the_events_end(env):
    up, client, _ = env
    console_obj = Console("http://cp", "http://gw", "boot", env[2], httpx.AsyncClient(transport=httpx.MockTransport(up)))
    async with client(console_obj) as c:
        past = (datetime.now(timezone.utc) - timedelta(minutes=1)).isoformat()
        assert (await c.post("setup", json={**SETUP, "ends_at": past})).status_code == 422
        soon = datetime.now(timezone.utc) + timedelta(hours=1)
        assert (await c.post("setup", json={**SETUP, "ends_at": soon.isoformat()})).status_code == 200
        await console_obj.close_if_due()
        assert up.budgets[None]["dollar_limit"] == 50  # not yet
        await console_obj.close_if_due(soon + timedelta(seconds=1))
        assert up.budgets[None]["dollar_limit"] == 0
        s = (await c.get("state")).json()
        assert s["closed"] and s["budget_usd"] == 50
        # Reopening: clear the end time and save the budget again.
        await c.put("team", json={"budget_usd": 50, "period": "total", "gateway_url": "http://10.0.0.5:8080"})
        assert up.budgets[None]["dollar_limit"] == 50 and not (await c.get("state")).json()["closed"]
