// Polls /api/state once a second and redraws the board. All text goes in
// through textContent, never innerHTML, since model replies are untrusted.
const $ = (id) => document.getElementById(id);
const usd = (n) => (n >= 1 ? "$" + n.toFixed(2) : n >= 0.01 ? "$" + n.toFixed(3) : n > 0 ? "$" + n.toPrecision(2) : "$0");
const short = (model) => (model || "").split("/").pop();
let caps = true;
let lastFeedKey = "";
let busy = false;
let capsSynced = false;

function el(tag, props = {}, ...kids) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k === "class") n.className = v;
    else if (k === "text") n.textContent = v;
    else n.setAttribute(k, v);
  }
  for (const k of kids) if (k) n.append(k);
  return n;
}

function toast(msg) {
  const t = $("toast");
  t.textContent = msg;
  t.hidden = !msg;
}

async function post(path, body) {
  const r = await fetch(path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body || {}) });
  if (!r.ok) throw new Error((await r.text()) || r.statusText);
  return r.json();
}

function skeleton(tbody, cols, rows) {
  tbody.replaceChildren(...Array.from({ length: rows }, () =>
    el("tr", { class: "skeleton" }, ...Array.from({ length: cols }, () => el("td", {}, el("span"))))));
}

function nowText(m, teamOut) {
  if (m.status === "blocked") return teamOut ? "Team budget gone" : "Blocked at cap";
  if (m.status === "rerouted") return "Moved to " + short(m.last_model);
  if (m.status === "error") return "Error";
  if (m.status === "ok") return m.maxxer && m.maxxingNow ? "Pasting the whole repo" : "Working";
  return "Idle";
}

function renderPeople(s, teamOut) {
  const rows = s.members.map((m) => {
    m.maxxingNow = s.maxxing;
    const capped = m.budget_usd != null;
    const pct = capped ? Math.min(100, (m.spent_usd / m.budget_usd) * 100) : 0;
    const fill = el("span", { class: "cap__fill" + (pct >= 99 ? " cap__fill--full" : "") });
    fill.style.width = pct + "%";
    const cap = capped
      ? el("div", { class: "cap" }, el("span", { class: "cap__track" }, fill), el("span", { class: "cap__text", text: usd(m.spent_usd) + " of " + usd(m.budget_usd) }))
      : el("span", { class: "cap__text", text: "No personal cap" });
    const state = el("span", { class: "state state--" + (m.status === "idle" ? "ok" : m.status), text: nowText(m, teamOut) });
    return el("tr", { class: m.status === "blocked" ? "is-blocked" : "" },
      el("td", {}, el("span", { class: "person", text: m.name }), el("span", { class: "role", text: m.role })),
      el("td", { class: "model", text: short(m.model) }),
      el("td", {}, cap),
      el("td", { class: "num", text: usd(m.spent_usd) }),
      el("td", { class: "num", text: String(m.rerouted) }),
      el("td", { class: "num", text: String(m.blocked) }),
      el("td", {}, state));
  });
  $("people").replaceChildren(...rows);
}

function renderFeed(s) {
  const key = s.feed.map((f) => f.at).join("|");
  if (key === lastFeedKey) return;
  lastFeedKey = key;
  if (!s.feed.length) {
    $("feed").replaceChildren(el("tr", { class: "empty" }, el("td", { colspan: "7", text: "Calls appear here as the agents make them." })));
    return;
  }
  const names = Object.fromEntries(s.members.map((m) => [m.key, m.name]));
  const label = { allowed: "Allowed", rerouted: "Moved down a rung" };
  $("feed").replaceChildren(...s.feed.slice(0, 15).map((f) => {
    const blocked = f.decision === "blocked";
    const why = f.reason === "over_tenant_budget" ? "Blocked, team out" : "Blocked at cap";
    return el("tr", { class: blocked ? "row-blocked" : "" },
      el("td", { class: "muted", text: new Date(f.at).toLocaleTimeString([], { hour12: false }) }),
      el("td", { text: names[f.member] || f.member }),
      el("td", { text: short(f.requested) }),
      el("td", { class: blocked ? "muted" : "", text: blocked ? "Nothing" : short(f.served) }),
      el("td", { class: "num", text: blocked ? "0" : f.tokens.toLocaleString() }),
      el("td", { class: "num", text: usd(f.cost_usd) }),
      el("td", { class: "decision decision--" + f.decision, text: blocked ? why : label[f.decision] }));
  }));
}

function renderTeam(s) {
  const t = s.team;
  const max = s.members.find((m) => m.maxxer);
  const maxSpent = max ? max.spent_usd : 0;
  const others = t.spent_usd - maxSpent;
  const left = Math.max(0, t.budget_usd - t.spent_usd);
  $("team-spent").textContent = usd(t.spent_usd);
  $("team-of").textContent = "of the team’s " + usd(t.budget_usd) + " today";
  $("meter-others").style.width = Math.min(100, (others / t.budget_usd) * 100) + "%";
  $("meter-max").style.width = Math.min(100, (maxSpent / t.budget_usd) * 100) + "%";
  $("meter").setAttribute("aria-label", `Team budget: Max ${usd(maxSpent)}, others ${usd(others)}, ${usd(left)} left`);
  $("leg-max").textContent = usd(maxSpent);
  $("leg-others").textContent = usd(others);
  $("leg-left").textContent = left < 0.005 ? "$0.00" : usd(left);

  const teamOut = t.spent_usd >= t.budget_usd * 0.98;
  const v = $("verdict");
  v.className = "verdict";
  if (teamOut) {
    v.classList.add("verdict--bad");
    v.textContent = `Max spent ${Math.round((maxSpent / t.budget_usd) * 100)}% of the team’s budget. Priya, Sam and Jonas are blocked until tomorrow.`;
  } else if (max && max.status === "blocked" && t.per_person_caps) {
    v.classList.add("verdict--good");
    v.textContent = `Max hit his own ${usd(max.budget_usd)} cap. The other three keep working, and the team still has ${usd(left)}.`;
  } else if (max && max.rerouted > 0 && t.per_person_caps) {
    v.textContent = "Max is near his cap, so the gateway is moving his calls to the cheapest model.";
  } else if (s.maxxing) {
    v.textContent = t.per_person_caps
      ? "Max is pasting the whole repo into every prompt. Watch his cap."
      : "Max is pasting the whole repo into every prompt, and nothing stops him but the team budget.";
  } else if (s.running) {
    v.textContent = "A normal day: everyone is well inside budget.";
  } else {
    v.textContent = s.stop_reason ? "Stopped: " + s.stop_reason + "." : "Stopped. Start the day again to reset every budget.";
  }

  const ml = $("maxline");
  if (max && max.attempted_usd > maxSpent * 1.2 && max.attempted_usd > 0.05) {
    ml.hidden = false;
    ml.replaceChildren("Max’s agent tried to spend about ", el("strong", { text: usd(max.attempted_usd) }),
      ". The gateway let through ", el("strong", { text: usd(maxSpent) }), ".");
  } else {
    ml.hidden = true;
  }
  return teamOut;
}

function renderControls(s) {
  const live = s.mode === "live";
  $("mode").textContent = live ? `Live on OpenRouter, ${s.live_calls} of ${s.live_max_calls} calls used` : "Simulated, no spend";
  $("mode").classList.toggle("mode--live", live);
  const start = $("start");
  start.disabled = busy || s.starting;
  start.setAttribute("aria-busy", String(s.starting));
  start.textContent = s.starting ? `Starting in ${s.starts_in_s}s` : s.team ? "Start a new day" : "Start the day";
  const maxx = $("maxx");
  maxx.disabled = !s.running;
  maxx.setAttribute("aria-pressed", String(s.maxxing));
  maxx.textContent = s.maxxing ? "Max stops token-maxxing" : "Max goes token-maxxing";
  $("stop").disabled = !s.running;
  for (const b of document.querySelectorAll("[data-caps]")) {
    b.setAttribute("aria-pressed", String((b.dataset.caps === "true") === caps));
    b.disabled = s.starting;
  }
  $("clock").textContent = s.running ? `Running for ${s.elapsed_s}s` : "";
}

function renderLadder(s) {
  if ($("ladder").children.length) return;
  const order = ["premium", "standard", "budget"];
  const rows = Object.entries(s.models).sort((a, b) => order.indexOf(a[1].tier) - order.indexOf(b[1].tier));
  $("ladder").replaceChildren(...rows.map(([id, m]) => el("tr", {},
    el("td", { text: m.tier[0].toUpperCase() + m.tier.slice(1) }), el("td", { text: id }),
    el("td", { class: "num", text: "$" + m.in.toFixed(3) }), el("td", { class: "num", text: "$" + m.out.toFixed(2) }))));
}

async function tick() {
  try {
    const r = await fetch("/api/state");
    if (!r.ok) throw new Error((await r.json().catch(() => ({}))).detail || r.statusText);
    const s = await r.json();
    toast("");
    renderControls(s);
    renderLadder(s);
    if (s.team && !capsSynced) { caps = s.team.per_person_caps; capsSynced = true; renderControls(s); }
    if (!s.team) {
      $("people").replaceChildren(el("tr", { class: "empty" }, el("td", { colspan: "7", text: "No one is working yet. Start the day to set up the team and its budgets." })));
    }
    if (s.team) {
      const teamOut = renderTeam(s);
      renderPeople(s, teamOut);
      renderFeed(s);
    }
  } catch (e) {
    toast("Can’t reach the gateway's control plane (" + e.message + "). Retrying every second.");
  }
}

for (const b of document.querySelectorAll("[data-caps]")) {
  b.addEventListener("click", () => { caps = b.dataset.caps === "true"; tick(); });
}
$("start").addEventListener("click", async () => {
  busy = true;
  $("start").disabled = true;
  skeleton($("people"), 7, 4);
  lastFeedKey = "";
  try { await post("/api/run", { per_person_caps: caps }); } catch (e) { toast("Couldn’t start the day: " + e.message); }
  busy = false;
  tick();
});
$("maxx").addEventListener("click", async () => {
  const on = $("maxx").getAttribute("aria-pressed") !== "true";
  try { await post("/api/maxx", { on }); } catch (e) { toast(e.message); }
  tick();
});
$("stop").addEventListener("click", async () => {
  try { await post("/api/stop"); } catch (e) { toast(e.message); }
  tick();
});

skeleton($("people"), 7, 4);
tick();
setInterval(tick, 1000);
