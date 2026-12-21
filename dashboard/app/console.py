"""The manager console: one real team, its budget, its members and their keys.

The team lives in the control plane; this module only adds the manager's
password and session, and puts caps, live spend and calls on one page.
"""
from __future__ import annotations

import asyncio
import hashlib
import hmac
import json
import os
import secrets
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Literal

import httpx
from fastapi import APIRouter, Depends, HTTPException, Request, Response
from pydantic import BaseModel, Field

SESSION_S = 7 * 86400
COOKIE = "bg_session"
PERIODS = {"total": 0, "daily": 86400}


class SetupRequest(BaseModel):
    team: str = Field(min_length=1, max_length=80)
    password: str = Field(min_length=8, max_length=200)
    budget_usd: float = Field(gt=0, le=1_000_000)
    period: Literal["total", "daily"]
    gateway_url: str = Field(pattern=r"^https?://[^\s/]+$", max_length=200)


class LoginRequest(BaseModel):
    password: str = Field(max_length=200)


class TeamRequest(BaseModel):
    budget_usd: float = Field(ge=0, le=1_000_000)
    period: Literal["total", "daily"]
    gateway_url: str = Field(pattern=r"^https?://[^\s/]+$", max_length=200)


class MemberRequest(BaseModel):
    name: str = Field(min_length=1, max_length=80)
    cap_usd: float = Field(ge=0, le=1_000_000)


class CapRequest(BaseModel):
    cap_usd: float = Field(ge=0, le=1_000_000)


def hash_password(password: str, salt: bytes | None = None) -> str:
    salt = salt or secrets.token_bytes(16)
    return salt.hex() + "$" + hashlib.scrypt(password.encode(), salt=salt, n=2**14, r=8, p=1).hex()


def check_password(password: str, stored: str) -> bool:
    return hmac.compare_digest(hash_password(password, bytes.fromhex(stored.split("$")[0])), stored)


def parse_time(s: str) -> datetime:
    t = datetime.fromisoformat(s.replace("Z", "+00:00"))
    return t if t.tzinfo else t.replace(tzinfo=timezone.utc)


def is_block(e: dict) -> bool:
    return e["decision"] == "rejected" and e["decision_reason"].startswith("over_")


def hours_left(left_usd: float, calls: list[dict], now: datetime) -> float | None:
    """Hours until the budget runs out at the pace of the last hour's calls
    (newest first), or None with under 5 minutes of them to go by."""
    recent = [c for c in calls if now - parse_time(c["created_at"]) <= timedelta(hours=1)]
    cost = sum(c["cost_usd"] for c in recent)
    if not recent or cost <= 0:
        return None
    span = now - parse_time(recent[-1]["created_at"])
    if span < timedelta(minutes=5):
        return None
    return max(0.0, left_usd) / (cost / (span.total_seconds() / 3600))


def member_status(last: dict | None, caps_changed: datetime, now: datetime) -> str:
    """A member's state from their newest call. A block stops counting once a
    cap it depended on has changed since."""
    if last is None:
        return "new"
    at = parse_time(last["created_at"])
    if is_block(last) and at > caps_changed:
        return "blocked_team" if last["decision_reason"] == "over_tenant_budget" else "blocked_cap"
    if now - at > timedelta(minutes=10):
        return "idle"
    if last["decision_reason"].startswith("rerouted_from:"):
        return "rerouted"
    return "error" if last["decision"] == "rejected" and not is_block(last) else "active"


class Console:
    def __init__(self, controlplane_url: str, gateway_url: str, platform_token: str, data_dir: str | Path, client: httpx.AsyncClient):
        self.cp, self.gw = controlplane_url.rstrip("/"), gateway_url.rstrip("/")
        self.platform_token = platform_token
        self.client = client
        self.path = Path(data_dir) / "console.json"
        self.state: dict | None = json.loads(self.path.read_text()) if self.path.exists() else None
        self.lock = asyncio.Lock()  # one setup or password check at a time

    def save(self, state: dict) -> None:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        tmp = self.path.with_suffix(".tmp")
        with open(os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w") as f:  # holds the admin key
            json.dump(state, f)
        tmp.replace(self.path)
        self.state = state

    # -- sessions ---------------------------------------------------------
    def _sign(self, expires: str) -> str:
        return hmac.new(self.state["secret"].encode(), expires.encode(), hashlib.sha256).hexdigest()

    def sign_in(self, request: Request, response: Response) -> None:
        expires = str(int(time.time()) + SESSION_S)
        https = request.headers.get("x-forwarded-proto", request.url.scheme) == "https"
        response.set_cookie(COOKIE, f"{expires}.{self._sign(expires)}", max_age=SESSION_S, httponly=True, samesite="strict", secure=https)

    def signed_in(self, request: Request) -> bool:
        expires, _, sig = request.cookies.get(COOKIE, "").partition(".")
        return bool(self.state and expires.isdigit() and int(expires) > time.time() and hmac.compare_digest(sig, self._sign(expires)))

    # -- upstream calls ---------------------------------------------------
    async def call(self, method: str, url: str, body: dict | None = None, headers: dict | None = None):
        headers = headers or {"Authorization": f"Bearer {self.state['admin_key']}"}
        try:
            r = await self.client.request(method, url, json=body, headers=headers)
        except httpx.HTTPError as e:
            service = "gateway" if url.startswith(self.gw) else "control plane"
            raise HTTPException(502, f"The {service} isn't responding") from e
        if r.status_code >= 400:
            try:
                err = r.json()
                message = (err.get("detail") or err.get("error") or {}).get("message", r.text)
            except (ValueError, AttributeError):
                message = r.text[:200] or r.reason_phrase
            # Never pass 401 on: the page would read it as "your session ended".
            raise HTTPException(r.status_code if r.status_code in (404, 409, 422) else 502, message)
        return r.json() if r.content else None

    async def set_cap(self, usd: float, period: str, agent_id: str | None = None) -> None:
        await self.call("POST", f"{self.cp}/v1/budgets/{self.state['tenant_id']}", {
            "agent_id": agent_id, "dollar_limit": usd, "refill_rate_per_min": 0, "period_seconds": PERIODS[period]})

    async def agent(self, agent_id: str) -> dict:
        for a in await self.call("GET", f"{self.cp}/v1/agents"):
            if a["id"] == agent_id:
                return a
        raise HTTPException(404, "No such member")

    async def snapshot(self) -> dict:
        s, tid = self.state, self.state["tenant_id"]
        agents, caps, live, spend, events = await asyncio.gather(
            self.call("GET", f"{self.cp}/v1/agents"),
            self.call("GET", f"{self.cp}/v1/budgets/{tid}"),
            self.call("GET", f"{self.gw}/v1/budgets"),
            self.call("GET", f"{self.cp}/v1/spend/{tid}?window=24h"),
            self.call("GET", f"{self.cp}/v1/spend/{tid}/events?limit=500"),
        )
        now = datetime.now(timezone.utc)
        live = {b["agent_id"]: b for b in live["data"]}
        changed = {b["agent_id"]: parse_time(b["updated_at"]) for b in caps if not b["task_id"]}
        limits = {b["agent_id"]: b["dollar_limit"] for b in caps if not b["task_id"]}
        by_agent = {a["agent_id"]: a for a in spend["by_agent"]}
        names = {a["id"]: a["name"] for a in agents}
        last: dict[str, dict] = {}
        for e in events:  # newest first
            last.setdefault(e["agent_id"], e)
        team = live.get("", {"spent_usd": 0.0})
        budget = limits.get(None) or 0.0
        team_left = budget - team["spent_usd"]
        period_start = datetime.min.replace(tzinfo=timezone.utc)
        if s["period"] == "daily":
            period_start = now.replace(hour=0, minute=0, second=0, microsecond=0)

        def average(rows: list[dict]) -> float | None:
            served = sum(r["request_count"] - r["blocked_count"] for r in rows)
            cost = sum(r["cost_usd"] for r in rows)
            return cost / served if served and cost else None

        team_avg = average(spend["by_agent"])
        members = []
        for a in agents:
            if not a["active"]:
                continue
            row = by_agent.get(a["id"])
            limit, spent = limits.get(a["id"]), live.get(a["id"], {}).get("spent_usd", 0.0)
            avg = (average([row]) if row else None) or team_avg
            since = max(changed.get(a["id"], period_start), changed.get(None, period_start), period_start)
            status = member_status(last.get(a["id"]), since, now)
            left = max(0.0, min((limit or 0.0) - spent, team_left))
            if status.startswith("blocked"):  # what's left is less than one call
                left = 0.0
            members.append({
                "id": a["id"], "name": a["name"], "cap_usd": limit, "spent_usd": spent,
                "calls_left": int(left / avg) if avg else None,
                "rerouted": row["rerouted_count"] if row else 0, "blocked": row["blocked_count"] if row else 0,
                "model": last[a["id"]]["model"] if a["id"] in last else None,
                "status": status,
            })
        return {
            "team": s["team"], "period": s["period"], "gateway_url": s["gateway_url"],
            "budget_usd": budget, "spent_usd": team["spent_usd"],
            "hours_left": hours_left(team_left, events, now),
            "members": members,
            "calls": [{
                "at": e["created_at"], "member": names.get(e["agent_id"], "Admin key"), "model": e["model"],
                "requested": e["decision_reason"].partition(":")[2] if e["decision_reason"].startswith("rerouted_from:") else e["model"],
                "tokens": e["tokens_in"] + e["tokens_out"], "cost_usd": e["cost_usd"],
                "result": ("blocked_team" if e["decision_reason"] == "over_tenant_budget" else "blocked_cap") if is_block(e)
                          else "cancelled" if e["decision_reason"] == "client_cancelled"
                          else "cut_off" if e["decision_reason"] == "stream_interrupted"
                          else "error" if e["decision"] == "rejected"
                          else "rerouted" if e["decision_reason"].startswith("rerouted_from:") else "ok",
            } for e in events[:25]],
        }


def build_router(console: Console, live: bool) -> APIRouter:
    r = APIRouter(prefix="/api/console")

    def manager(request: Request) -> None:
        if not console.signed_in(request):
            raise HTTPException(401, "Sign in first")

    auth = [Depends(manager)]

    @r.get("/session")
    async def session(request: Request) -> dict:
        return {"setup": console.state is None, "signed_in": console.signed_in(request), "live": live,
                "team": console.state["team"] if console.state else None}

    @r.post("/setup")
    async def setup(body: SetupRequest, request: Request, response: Response) -> dict:
        async with console.lock:
            if console.state is not None:
                raise HTTPException(409, "This console already has a team. Sign in instead.")
            platform = {"X-Platform-Token": console.platform_token}
            tenant = await console.call("POST", f"{console.cp}/v1/tenants", {"name": body.team}, platform)
            key = await console.call("POST", f"{console.cp}/v1/tenants/{tenant['id']}/api-keys",
                                     {"scopes": ["admin"], "label": "console"}, platform)
            console.save({
                "team": body.team, "tenant_id": tenant["id"], "admin_key": key["api_key"], "period": body.period,
                "gateway_url": body.gateway_url, "secret": secrets.token_hex(32),
                "password": await asyncio.to_thread(hash_password, body.password),
            })
            await console.set_cap(body.budget_usd, body.period)
        console.sign_in(request, response)
        return {"ok": True}

    @r.post("/login")
    async def login(body: LoginRequest, request: Request, response: Response) -> dict:
        if console.state is None:
            raise HTTPException(409, "No team yet")
        async with console.lock:
            if not await asyncio.to_thread(check_password, body.password, console.state["password"]):
                await asyncio.sleep(1)  # holding the lock: at most one guess a second
                raise HTTPException(401, "Wrong password")
        console.sign_in(request, response)
        return {"ok": True}

    @r.post("/logout")
    async def logout(response: Response) -> dict:
        response.delete_cookie(COOKIE)
        return {"ok": True}

    @r.get("/state", dependencies=auth)
    async def state() -> dict:
        return await console.snapshot()

    @r.put("/team", dependencies=auth)
    async def update_team(body: TeamRequest) -> dict:
        await console.set_cap(body.budget_usd, body.period)
        if body.period != console.state["period"]:  # everyone's cap follows the team's period
            for b in await console.call("GET", f"{console.cp}/v1/budgets/{console.state['tenant_id']}"):
                if b["agent_id"] and not b["task_id"]:
                    await console.set_cap(b["dollar_limit"], body.period, b["agent_id"])
        console.save({**console.state, "period": body.period, "gateway_url": body.gateway_url})
        return {"ok": True}

    def setup_lines(agent: dict) -> dict:
        url = console.state["gateway_url"]
        return {"name": agent["name"], "setup": "\n".join([
            f"export BG_API_KEY={agent['api_key']}",
            'export OPENCODE_CONFIG="$HOME/.config/opencode/budget-governor.json"',
            f'curl -fsS --create-dirs -o "$OPENCODE_CONFIG" -H "Authorization: Bearer $BG_API_KEY" {url}/v1/opencode.json',
            f'bg-left() {{ curl -fsS -H "Authorization: Bearer $BG_API_KEY" "{url}/v1/me?format=text"; }}',
            "opencode",
        ])}

    @r.post("/members", dependencies=auth)
    async def add_member(body: MemberRequest) -> dict:
        name = body.name.strip()
        if not name:
            raise HTTPException(422, "Enter a name")
        # Someone removed earlier comes back with a new key and their history.
        old = next((a for a in await console.call("GET", f"{console.cp}/v1/agents") if a["name"] == name), None)
        if old and old["active"]:
            raise HTTPException(409, f"{name} is already on the team")
        if old:
            await console.set_cap(body.cap_usd, console.state["period"], old["id"])
            agent = await console.call("POST", f"{console.cp}/v1/agents/{old['id']}/rotate-key")
        else:
            agent = await console.call("POST", f"{console.cp}/v1/agents", {"name": name})
            await console.set_cap(body.cap_usd, console.state["period"], agent["id"])
        return setup_lines(agent)

    @r.put("/members/{agent_id}/cap", dependencies=auth)
    async def set_member_cap(agent_id: str, body: CapRequest) -> dict:
        await console.agent(agent_id)
        await console.set_cap(body.cap_usd, console.state["period"], agent_id)
        return {"ok": True}

    @r.post("/members/{agent_id}/rotate", dependencies=auth)
    async def rotate(agent_id: str) -> dict:
        await console.agent(agent_id)
        return setup_lines(await console.call("POST", f"{console.cp}/v1/agents/{agent_id}/rotate-key"))

    @r.delete("/members/{agent_id}", dependencies=auth)
    async def remove(agent_id: str) -> dict:
        await console.agent(agent_id)
        await console.call("DELETE", f"{console.cp}/v1/agents/{agent_id}")
        return {"ok": True}

    return r


def reset_password(data_dir: str | Path, password: str) -> None:
    """Keeps the team and everyone's keys; signs every browser out."""
    if not 8 <= len(password) <= 200:
        raise SystemExit("The password needs 8 to 200 characters")
    console = Console("", "", "", data_dir, None)
    if not console.state:
        raise SystemExit("No team yet: open the console to create one")
    console.save({**console.state, "password": hash_password(password), "secret": secrets.token_hex(32)})


if __name__ == "__main__":  # make reset-password
    from getpass import getpass

    reset_password(os.environ.get("DATA_DIR", "/data"), getpass("New manager password: "))
    print("Password changed")
