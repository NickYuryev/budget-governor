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

// Why a member was last blocked, from their newest blocked call in the feed.
function blockReason(s, key) {
  const f = s.feed.find((x) => x.member === key && x.decision === "blocked");
  return f && f.reason === "over_tenant_budget" ? "team" : "cap";
}

function statusText(s, m) {
  if (m.status === "blocked") return blockReason(s, m.key) === "team" ? "Blocked · team" : "Blocked · cap";
  if (m.status === "rerouted") return "Rerouted";
  if (m.status === "error") return "Error";
  if (m.status === "ok") return "Active";
  return "Idle";
}

function renderPeople(s) {
  const rows = s.members.map((m) => {
    const capped = m.budget_usd != null;
    const pct = capped ? Math.min(100, (m.spent_usd / m.budget_usd) * 100) : 0;
    const fill = el("span", { class: "cap__fill" + (pct >= 99 ? " cap__fill--full" : "") });
    fill.style.width = pct + "%";
    const cap = capped
      ? el("div", { class: "cap" }, el("span", { class: "cap__track" }, fill), el("span", { class: "cap__text", text: usd(m.spent_usd) + " / " + usd(m.budget_usd) }))
      : el("span", { class: "cap__text", text: "No cap" });
    const state = el("span", { class: "state state--" + (m.status === "idle" ? "ok" : m.status), text: statusText(s, m) });
    const spike = m.maxxer && s.maxxing ? el("span", { class: "tag", text: "Spike" }) : null;
    return el("tr", { class: "row--" + m.status },
      el("td", {}, el("span", { class: "person", text: m.name }), spike, el("span", { class: "role", text: m.role })),
      el("td", { class: "model" }, short(m.model),
        m.status === "rerouted" && m.last_model ? el("span", { class: "served", text: "→ " + short(m.last_model) }) : null),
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
    $("feed").replaceChildren(el("tr", { class: "empty" }, el("td", { colspan: "7", text: "No calls yet" })));
    return;
  }
  const names = Object.fromEntries(s.members.map((m) => [m.key, m.name]));
  const label = { allowed: "Allowed", rerouted: "Rerouted" };
  $("feed").replaceChildren(...s.feed.slice(0, 15).map((f) => {
    const blocked = f.decision === "blocked";
    const why = f.reason === "over_tenant_budget" ? "Blocked · team" : "Blocked · cap";
    return el("tr", { class: "row-" + f.decision },
      el("td", { class: "muted", text: new Date(f.at).toLocaleTimeString([], { hour12: false }) }),
      el("td", { text: names[f.member] || f.member }),
      el("td", { text: short(f.requested) }),
      el("td", { class: blocked ? "muted" : "", text: blocked ? "—" : short(f.served) }),
      el("td", { class: "num", text: blocked ? "0" : f.tokens.toLocaleString() }),
      el("td", { class: "num", text: usd(f.cost_usd) }),
      el("td", { class: "decision decision--" + f.decision, text: blocked ? why : label[f.decision] }));
  }));
}

function teamState(s) {
  if (s.starting) return ["Starting", "wait"];
  if (!s.team) return ["No run", "idle"];
  if (s.team.spent_usd >= s.team.budget_usd * 0.98) return ["Exhausted", "out"];
  return s.running ? ["Running", "run"] : ["Stopped", "idle"];
}

function renderTeam(s) {
  const [label, kind] = teamState(s);
  const pill = $("team-state");
  pill.textContent = label;
  pill.className = "pill pill--" + kind;
  document.querySelector(".band").classList.toggle("is-out", kind === "out");
  if (!s.team) return;
  const t = s.team;
  const max = s.members.find((m) => m.maxxer);
  const maxSpent = max ? max.spent_usd : 0;
  const others = t.spent_usd - maxSpent;
  const left = Math.max(0, t.budget_usd - t.spent_usd);
  // attempted_usd is an estimate, so only count members the gateway actually rerouted or blocked.
  const held = s.members.reduce((a, m) => a + (m.rerouted + m.blocked ? Math.max(0, m.attempted_usd - m.spent_usd) : 0), 0);
  $("team-spent").textContent = usd(t.spent_usd);
  $("team-of").textContent = "/ " + usd(t.budget_usd) + " daily";
  $("meter-max").style.width = Math.min(100, (maxSpent / t.budget_usd) * 100) + "%";
  $("meter-others").style.width = Math.min(100, (others / t.budget_usd) * 100) + "%";
  const capMark = $("meter-cap");
  capMark.hidden = !(max && max.budget_usd != null);
  if (!capMark.hidden) capMark.style.left = Math.min(100, (max.budget_usd / t.budget_usd) * 100) + "%";
  $("meter").setAttribute("aria-label", `Team budget: Max ${usd(maxSpent)}, rest of team ${usd(others)}, ${usd(left)} remaining`);
  $("leg-max").textContent = usd(maxSpent);
  $("leg-others").textContent = usd(others);
  $("leg-left").textContent = left < 0.005 ? "$0.00" : usd(left);
  $("leg-held").textContent = usd(held);
  $("leg-held-row").hidden = held < 0.01;
}

function renderControls(s) {
  const live = s.mode === "live";
  $("mode").textContent = live ? `Live · ${s.live_calls}/${s.live_max_calls} calls` : "Sandbox";
  $("mode").classList.toggle("mode--live", live);
  const start = $("start");
  start.disabled = busy || s.starting;
  start.setAttribute("aria-busy", String(s.starting));
  start.textContent = s.starting ? `Starting · ${s.starts_in_s}s` : s.team ? "New run" : "Start run";
  const maxx = $("maxx");
  maxx.disabled = !s.running;
  maxx.setAttribute("aria-pressed", String(s.maxxing));
  for (const b of document.querySelectorAll("[data-caps]")) {
    b.setAttribute("aria-pressed", String((b.dataset.caps === "true") === caps));
    b.disabled = s.starting;
  }
  $("clock").textContent = s.running ? `${Math.floor(s.elapsed_s / 60)}:${String(s.elapsed_s % 60).padStart(2, "0")}` : "";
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
    renderTeam(s);
    if (!s.team) {
      $("people").replaceChildren(el("tr", { class: "empty" }, el("td", { colspan: "7", text: "No run yet" })));
    } else {
      renderPeople(s);
      renderFeed(s);
    }
  } catch (e) {
    toast("Control plane unreachable: " + e.message + ". Retrying…");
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
  try { await post("/api/run", { per_person_caps: caps }); } catch (e) { toast("Run failed to start: " + e.message); }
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
