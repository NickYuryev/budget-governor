"""Each team member's agent, calling the gateway with that person's own key.

Simulated mode sends prompts sized like real work (the gateway's mock model
prices them like the real models). Live mode sends short real prompts to
OpenRouter and stops after a hard number of calls."""
from __future__ import annotations

import asyncio
import math
import random
import time
from dataclasses import dataclass, field

import httpx

from providers.pricing import cost_usd

from .team import MAXX_LOOPS, MAXX_MAX_TOKENS, MAXX_PAUSE_S, MAXX_PROMPT_TOKENS, MEMBERS, Member

_WORDS = ("def class return import self data value list item index token "
          "budget agent model price cost team user test case file line").split()
# Real text Max pastes in live mode: about 6k tokens of "repository".
_REPO_DUMP = ("def handle(request):\n    user = load_user(request.user_id)\n"
              "    if not user.active:\n        raise PermissionError('inactive')\n"
              "    return render(user.dashboard())\n\n") * 150


def filler(tokens: int) -> str:
    """Text the gateway's estimator counts as about `tokens` tokens (one per short word)."""
    rnd = random.Random(tokens)
    return " ".join(rnd.choice(_WORDS) for _ in range(tokens))


def expected_out(model: str, prompt_tokens: int, max_tokens: int) -> int:
    # Mirrors the mock provider's reply length so "tried to spend" is comparable.
    return min(max_tokens, int(24 + math.sqrt(prompt_tokens) * 8))


@dataclass
class MemberStats:
    calls: int = 0
    rerouted: int = 0
    blocked: int = 0
    attempted_usd: float = 0.0  # what their requests would cost at the model they asked for
    last_status: str = "idle"  # ok | rerouted | blocked | error | idle
    last_model: str = ""
    last_reply: str = ""


@dataclass
class Simulator:
    gateway_url: str
    live: bool = False
    live_max_calls: int = 40
    running: bool = False
    maxxing: bool = False
    stats: dict[str, MemberStats] = field(default_factory=dict)
    live_calls: int = 0
    started_at: float | None = None
    stop_reason: str = ""
    _tasks: list[asyncio.Task] = field(default_factory=list)

    def start(self, keys: dict[str, str], maxxing: bool = False) -> None:
        self.stop()
        self.stats = {m.key: MemberStats() for m in MEMBERS}
        self.running, self.maxxing, self.live_calls = True, maxxing, 0
        self.started_at, self.stop_reason = time.time(), ""
        self._client = httpx.AsyncClient(timeout=90)
        for m in MEMBERS:
            loops = MAXX_LOOPS if m.maxxer else 1
            for i in range(loops):
                self._tasks.append(asyncio.create_task(self._loop(m, keys[m.key], extra=i > 0)))

    def stop(self, reason: str = "") -> None:
        self.running = False
        if reason:
            self.stop_reason = reason
        for t in self._tasks:
            t.cancel()
        self._tasks = []

    def _shape(self, m: Member) -> tuple[str, int, int, tuple[float, float]]:
        """(prompt, prompt_tokens, max_tokens, pause) for this member's next call."""
        maxx = m.maxxer and self.maxxing
        if self.live:
            # Live prompts stay small; Max's "repo dump" is ~6k tokens of real text.
            prompt = (_REPO_DUMP + "\n\n" + m.task) if maxx else m.task
            return prompt, len(prompt) // 4, 500 if maxx else 150, (4, 6) if maxx else (6, 10)
        lo, hi = MAXX_PROMPT_TOKENS if maxx else m.prompt_tokens
        n = random.randint(lo, hi)
        return filler(n), n, MAXX_MAX_TOKENS if maxx else m.max_tokens, MAXX_PAUSE_S if maxx else m.pause_s

    async def _loop(self, m: Member, api_key: str, extra: bool) -> None:
        await asyncio.sleep(random.uniform(0, 1.5))
        st = self.stats[m.key]
        while self.running:
            if extra and not self.maxxing:  # Max's second agent only runs while he's maxxing
                await asyncio.sleep(1)
                continue
            if self.live and self.live_calls >= self.live_max_calls:
                self.stop(f"stopped after {self.live_max_calls} real calls (live-mode safety cap)")
                return
            prompt, ptoks, max_tokens, pause = self._shape(m)
            self.live_calls += 1 if self.live else 0
            st.attempted_usd += cost_usd(m.model, ptoks, 0, expected_out(m.model, ptoks, max_tokens))
            try:
                r = await self._client.post(
                    f"{self.gateway_url}/v1/chat/completions",
                    headers={"Authorization": f"Bearer {api_key}"},
                    json={"model": m.model, "max_tokens": max_tokens,
                          "messages": [{"role": "user", "content": prompt}]},
                )
                st.calls += 1
                if r.status_code == 200:
                    body = r.json()
                    st.last_model = body.get("model") or m.model
                    st.last_reply = (body["choices"][0]["message"].get("content") or "")[:200]
                    # OpenRouter may append a version suffix to the model it echoes back.
                    if not st.last_model.startswith(m.model):
                        st.rerouted += 1
                        st.last_status = "rerouted"
                    else:
                        st.last_status = "ok"
                elif r.status_code == 403 and "no_budget_configured" in r.text:
                    st.calls -= 1  # budgets not loaded by the gateway yet: wait, don't count it
                    await asyncio.sleep(1)
                    continue
                elif r.status_code == 402:  # budget blocked
                    st.blocked += 1
                    st.last_status = "blocked"
                    pause = (pause[0] * 2, pause[1] * 2)  # a blocked agent backs off
                else:
                    st.last_status = "error"
                    st.last_reply = r.text[:200]
            except httpx.HTTPError as e:
                st.last_status, st.last_reply = "error", str(e)[:200]
            await asyncio.sleep(random.uniform(*pause))
