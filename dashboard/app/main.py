"""The manager console at /, and at /demo a sandbox: it sets up a demo team,
runs their agents through the gateway, and shows where the gateway stepped in."""
from __future__ import annotations

import asyncio
import contextlib
import os
import time
from pathlib import Path

import httpx
from fastapi import FastAPI, HTTPException, Request
from fastapi.responses import FileResponse
from fastapi.staticfiles import StaticFiles
from pydantic import BaseModel

from providers.pricing import PRICING_TABLE

from .console import Console, build_join_router, build_router
from .simulator import Simulator
from .team import BUDGET, MEMBERS, PREMIUM, STANDARD, Team

CONTROLPLANE_URL = os.environ.get("CONTROLPLANE_URL", "http://controlplane:8081")
GATEWAY_URL = os.environ.get("GATEWAY_URL", "http://gateway:8080")
LIVE = os.environ.get("OPENROUTER_SIMULATE", "true") == "false"
# The gateway reloads budgets on Postgres NOTIFY (migration 0002); this only
# covers that round trip before the first call.
BUDGET_SETTLE_S = 1.0
STATIC = Path(__file__).resolve().parent.parent / "static"

@contextlib.asynccontextmanager
async def lifespan(_: FastAPI):
    task = asyncio.create_task(console.watch())  # closes the budget at the event's end
    yield
    task.cancel()


app = FastAPI(title="budget-governor dashboard", lifespan=lifespan)
team = Team(CONTROLPLANE_URL, os.environ.get("PLATFORM_BOOTSTRAP_TOKEN", ""), os.environ.get("DATA_DIR", "/data"))
sim = Simulator(GATEWAY_URL, live=LIVE, live_max_calls=int(os.environ.get("LIVE_MAX_CALLS", "40")))
http = httpx.AsyncClient(timeout=15)
console = Console(CONTROLPLANE_URL, GATEWAY_URL, os.environ.get("PLATFORM_BOOTSTRAP_TOKEN", ""), os.environ.get("DATA_DIR", "/data"), http)
app.include_router(build_router(console, LIVE))
app.include_router(build_join_router(console, STATIC))
starting = asyncio.Lock()
live_at: float = 0.0  # when the newest team's budgets are live in the gateway

TIERS = {PREMIUM: "premium", STANDARD: "standard", BUDGET: "budget"}


@app.middleware("http")
async def revalidate(request: Request, call_next):
    # Without this, browsers keep old scripts and styles after an upgrade.
    response = await call_next(request)
    response.headers.setdefault("Cache-Control", "no-cache")
    return response


class RunRequest(BaseModel):
    per_person_caps: bool = True


class MaxxRequest(BaseModel):
    on: bool


@app.post("/api/run")
async def run(body: RunRequest, request: Request) -> dict:
    global live_at
    if LIVE and not console.signed_in(request):
        raise HTTPException(403, "The demo spends real money on a live gateway: sign in to the console first")
    if starting.locked():
        raise HTTPException(409, "a run is already starting")
    await starting.acquire()
    try:
        sim.stop()
        state = await team.create(http, per_person_caps=body.per_person_caps, live=LIVE)
    except Exception:
        starting.release()
        raise
    live_at = time.time() + BUDGET_SETTLE_S

    async def go() -> None:
        try:
            await asyncio.sleep(BUDGET_SETTLE_S)
            sim.start({k: v["api_key"] for k, v in state.members.items()})
        finally:
            starting.release()

    asyncio.create_task(go())
    return {"ok": True, "starts_in_s": BUDGET_SETTLE_S}


@app.post("/api/maxx")
async def maxx(body: MaxxRequest) -> dict:
    sim.maxxing = body.on
    return {"ok": True}


@app.post("/api/stop")
async def stop() -> dict:
    sim.stop("stopped")
    return {"ok": True}


@app.get("/api/state")
async def state() -> dict:
    out = {
        "mode": "live" if LIVE else "simulated",
        "running": sim.running, "starting": starting.locked(), "maxxing": sim.maxxing,
        "starts_in_s": max(0, round(live_at - time.time())) if starting.locked() else 0,
        "stop_reason": sim.stop_reason, "live_calls": sim.live_calls, "live_max_calls": sim.live_max_calls,
        "elapsed_s": round(time.time() - sim.started_at) if sim.started_at else 0,
        "models": {m: {"tier": t, "in": PRICING_TABLE[m].input, "out": PRICING_TABLE[m].output} for m, t in TIERS.items()},
        "team": None, "members": [], "feed": [],
    }
    s = team.state
    if s is None:
        return out
    try:
        snap = await team.snapshot(http)
    except httpx.HTTPError as e:
        raise HTTPException(502, f"control plane unavailable: {e}") from e
    by_agent = {a["agent_id"]: a for a in snap["spend"]["by_agent"]}
    names = {v["agent_id"]: k for k, v in s.members.items()}
    out["team"] = {"per_person_caps": s.per_person_caps, "budget_usd": s.team_usd,
                   "spent_usd": snap["spend"]["total_cost_usd"], "requests": snap["spend"]["total_requests"]}
    for m in MEMBERS:
        a = by_agent.get(s.members[m.key]["agent_id"], {})
        st = sim.stats.get(m.key)
        out["members"].append({
            "key": m.key, "name": m.name, "role": m.role, "model": m.model, "tier": TIERS[m.model],
            "budget_usd": s.person_usd if s.per_person_caps else None,
            "spent_usd": a.get("cost_usd", 0.0), "requests": a.get("request_count", 0),
            "rerouted": a.get("rerouted_count", 0), "blocked": a.get("blocked_count", 0),
            "attempted_usd": st.attempted_usd if st else 0.0,
            "status": st.last_status if st else "idle", "last_model": st.last_model if st else "",
            "last_reply": st.last_reply if st else "", "maxxer": m.maxxer,
        })
    for e in snap["events"]:
        reason = e["decision_reason"]
        out["feed"].append({
            "at": e["created_at"], "member": names.get(e["agent_id"], "?"),
            "requested": reason.split(":", 1)[1] if reason.startswith("rerouted_from:") else e["model"],
            "served": e["model"] if e["decision"] != "rejected" else None,
            "decision": "blocked" if e["decision"] == "rejected" else
                        "rerouted" if reason.startswith("rerouted_from:") else "allowed",
            "reason": reason, "cost_usd": e["cost_usd"], "tokens": e["tokens_in"] + e["tokens_out"],
        })
    return out


@app.get("/healthz")
async def healthz() -> dict:
    return {"ok": True}


@app.get("/")
async def index() -> FileResponse:
    return FileResponse(STATIC / "console.html")


@app.get("/demo")
async def demo() -> FileResponse:
    return FileResponse(STATIC / "index.html")


app.mount("/static", StaticFiles(directory=STATIC), name="static")
