// The manager console. Reads /api/console/state every 2 s and patches the
// page in place, so a cap being edited is never overwritten. All text goes
// in through textContent, never innerHTML: names and models are untrusted.
const $ = (id) => document.getElementById(id);
// Up to four decimals under $1, like the gateway, so $0.002 doesn't show as 0.00.
const capText = (n) => (n >= 1 || n < 0.00005 ? n.toFixed(2) : String(Number(n.toFixed(4))).padEnd(4, "0"));
const usd = (n) => (n > 0 && n < 0.0001 ? "<$0.0001" : n > 0 && n < 1 ? "$" + capText(n) : "$" + n.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 }));
const short = (model) => model.split("/").pop();
const per = () => (state.period === "daily" ? " a day" : "");
const STATUS = {
  new: ["Not connected yet", "ok"], joined: ["Connected, no calls yet", "ok"], idle: ["Idle", "ok"], active: ["Active", "ok"], rerouted: ["On cheaper model", "rerouted"],
  blocked_cap: ["Blocked: own cap", "blocked"], blocked_team: ["Blocked: team budget", "blocked"], error: ["Last call failed", "error"],
};
const RESULT = { ok: "OK", rerouted: "Rerouted", blocked_cap: "Blocked: own cap", blocked_team: "Blocked: team budget", error: "Failed", cancelled: "Cancelled", cut_off: "Cut off" };
let state = null;
let timer = 0;
let toastTimer = 0;
const rows = new Map(); // member id -> { tr, update }

function el(tag, props = {}, ...kids) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k === "class") n.className = v;
    else if (k === "text") n.textContent = v;
    else if (k.startsWith("on")) n.addEventListener(k.slice(2), v);
    else n.setAttribute(k, v);
  }
  n.append(...kids);
  return n;
}

function toast(msg, ok = false) {
  clearTimeout(toastTimer);
  $("toast").textContent = msg;
  $("toast").hidden = !msg;
  $("toast").classList.toggle("toast--ok", ok);
  if (ok) toastTimer = setTimeout(() => { $("toast").hidden = true; }, 3000);
}

async function api(method, path, body) {
  let r;
  try {
    r = await fetch("/api/console/" + path, { method, headers: { "Content-Type": "application/json" }, body: body && JSON.stringify(body) });
  } catch {
    throw new Error("The console isn't responding");
  }
  const data = await r.json().catch(() => ({}));
  if (r.ok) return data;
  const d = data.detail;
  const err = new Error(typeof d === "string" ? d : Array.isArray(d) ? d.map((x) => x.msg).join(". ") : r.statusText);
  err.status = r.status;
  throw err;
}

// Runs a form's submit with its button disabled and errors shown in place.
function onSubmit(form, action) {
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const button = form.querySelector("button:not([type=button])");
    const error = form.querySelector(".form-error");
    error.textContent = "";
    button.disabled = true;
    try {
      await action(Object.fromEntries(new FormData(form)), form);
    } catch (err) {
      error.textContent = err.message;
    }
    button.disabled = false;
  });
}

function open(id) {
  const error = $(id).querySelector(".form-error");
  if (error) error.textContent = "";
  $(id).showModal();
}

const isLocal = (url) => /^https?:\/\/(localhost|127\.|\[::1\])/.test(url);
for (const input of document.querySelectorAll("input[name=gateway_url]")) {
  const hint = input.form.querySelector("[data-localhost]");
  input.addEventListener("input", () => { hint.hidden = !isLocal(input.value); });
}
function setAddress(form, url) {
  form.elements.gateway_url.value = url;
  form.elements.gateway_url.dispatchEvent(new Event("input"));
}

// -- members ---------------------------------------------------------------
function memberRow(m) {
  let current = m;
  let saving = false;
  const name = el("span", { class: "person" });
  const model = el("span", { class: "role" });
  const spent = el("b");
  const fill = el("span", { class: "cap__fill" });
  const range = el("input", { type: "range", min: "0", "aria-label": `${m.name}'s cap, slider` });
  const number = el("input", { type: "number", min: "0", step: "any", inputmode: "decimal", "aria-label": `${m.name}'s cap in dollars` });
  const left = el("td", { class: "num", "data-label": "Calls left" });
  const rerouted = el("td", { class: "num", "data-label": "Rerouted" });
  const blocked = el("td", { class: "num", "data-label": "Blocked" });
  const status = el("span");

  const save = async (value) => {
    const cap = Number(value);
    if (value === "" || !Number.isFinite(cap) || cap < 0 || cap === current.cap_usd) { draw(); return; }
    saving = true;
    try {
      await api("PUT", `members/${current.id}/cap`, { cap_usd: cap });
      current = { ...current, cap_usd: cap };
      toast(`${current.name}'s cap is now ${usd(cap)}${per()}`, true);
    } catch (err) {
      toast(`Couldn't change ${current.name}'s cap: ${err.message}`);
    }
    saving = false;
    draw();
    refresh();
  };
  range.addEventListener("input", () => { number.value = capText(Number(range.value)); });
  range.addEventListener("change", () => save(range.value));
  number.addEventListener("change", () => save(number.value));
  number.addEventListener("keydown", (e) => { if (e.key === "Escape") { number.value = capText(current.cap_usd ?? 0); number.blur(); } });

  const tr = el("tr", {},
    el("td", {}, name, model),
    el("td", {}, status),
    el("td", { class: "spend", "data-label": "Spent" }, spent, el("span", { class: "cap__track" }, fill)),
    el("td", { class: "cap-cell", "data-label": "Cap" }, el("div", { class: "cap-edit" }, range, number)),
    left, rerouted, blocked,
    el("td", { class: "row-actions" },
      el("button", { type: "button", class: "link", text: "New key", "aria-label": `New key for ${m.name}`, onclick: () => confirmNewKey(current) }),
      el("button", { type: "button", class: "link", text: "Remove", "aria-label": `Remove ${m.name}`, onclick: () => confirmRemove(current) })));

  function draw() {
    const [label, kind] = STATUS[current.status];
    const cap = current.cap_usd ?? 0;
    tr.className = "row--" + kind;
    name.textContent = current.name;
    model.textContent = current.model ? short(current.model) : "";
    spent.textContent = usd(current.spent_usd);
    const pct = cap > 0 ? Math.min(100, (current.spent_usd / cap) * 100) : current.spent_usd > 0 ? 100 : 0;
    fill.style.width = pct + "%";
    fill.className = "cap__fill" + (pct >= 90 ? " cap__fill--full" : "");
    left.textContent = current.calls_left === null ? "–" : (current.calls_left ? "~" : "") + current.calls_left.toLocaleString();
    rerouted.textContent = current.rerouted;
    blocked.textContent = current.blocked;
    status.className = "state state--" + kind;
    status.textContent = label;
    const editing = saving || document.activeElement === number || range.matches(":active");
    if (!editing) {
      const max = Math.max(state.budget_usd, cap);
      range.max = max;
      range.step = max >= 20 ? 0.5 : max >= 2 ? 0.05 : 0.01;
      range.value = cap;
      number.value = capText(cap);
    }
  }
  return { tr, update(next) { if (!saving) current = next; draw(); } };
}

function drawMembers() {
  const seen = new Set(state.members.map((m) => m.id));
  for (const [id, row] of rows) if (!seen.has(id)) { row.tr.remove(); rows.delete(id); }
  $("members").querySelector(".empty")?.remove();
  for (const m of state.members) {
    if (!rows.has(m.id)) {
      rows.set(m.id, memberRow(m));
      $("members").append(rows.get(m.id).tr);
    }
    rows.get(m.id).update(m);
  }
  if (!state.members.length) $("members").append(el("tr", { class: "empty" }, el("td", { colspan: "8", text: "No members yet" })));
}

let callsKey = null;
function drawCalls() {
  const key = state.calls.map((c) => c.at + c.member).join();
  if (key === callsKey) return;
  callsKey = key;
  $("calls").replaceChildren(...state.calls.map((c) => {
    const blocked = c.result.startsWith("blocked");
    return el("tr", { class: blocked ? "row-blocked" : "" },
      el("td", { class: "muted", text: new Date(c.at).toLocaleTimeString([], { hour12: false }) }),
      el("td", { text: c.member }),
      el("td", { text: short(c.requested) }),
      el("td", { text: blocked ? "–" : short(c.model) }),
      el("td", { class: "num", text: c.tokens.toLocaleString() }),
      el("td", { class: "num", text: c.cost_usd > 0 && c.cost_usd < 0.01 ? "$" + c.cost_usd.toPrecision(2) : usd(c.cost_usd) }),
      el("td", { class: "decision decision--" + (blocked ? "blocked" : c.result), text: RESULT[c.result] }));
  }));
  if (!state.calls.length) $("calls").append(el("tr", { class: "empty" }, el("td", { colspan: "7", text: "No calls yet" })));
}

function duration(hours) {
  if (hours < 1) return `about ${Math.max(1, Math.round(hours * 60))} min`;
  if (hours < 48) return `about ${Math.round(hours)} h`;
  return `about ${Math.round(hours / 24).toLocaleString()} days`;
}

function draw() {
  const s = state;
  const left = s.closed ? 0 : Math.max(0, s.budget_usd - s.spent_usd);
  const used = s.budget_usd > 0 ? s.spent_usd / s.budget_usd : 1;
  const [label, kind] = s.closed ? ["Event ended", "out"] : used >= 0.99 || s.members.some((m) => m.status === "blocked_team") ? ["Budget spent", "out"] : used >= 0.8 ? ["Running low", "wait"] : ["On budget", "run"];
  document.title = `${usd(s.spent_usd)} of ${usd(s.budget_usd)} · ${s.team}`;
  $("team-head").textContent = s.team;
  $("team-state").textContent = label;
  $("team-state").className = "pill pill--" + kind;
  document.querySelector(".band").classList.toggle("is-out", kind === "out");
  $("spent").textContent = usd(s.spent_usd);
  $("of").textContent = `of ${usd(s.budget_usd)}${s.period === "daily" ? " today" : ""}`;
  $("meter-fill").style.width = Math.min(100, used * 100) + "%";
  $("meter").setAttribute("aria-label", `${usd(s.spent_usd)} of ${usd(s.budget_usd)} spent`);
  $("left").textContent = usd(left);
  $("pace-row").hidden = s.hours_left === null || kind === "out";
  if (s.hours_left !== null) $("pace").textContent = duration(s.hours_left);
  $("ends-row").hidden = !s.ends_at;
  if (s.ends_at) {
    $("ends-label").textContent = s.closed ? "Ended" : "Ends";
    $("ends").textContent = new Date(s.ends_at).toLocaleString([], { weekday: "short", hour: "2-digit", minute: "2-digit", hour12: false });
  }
  $("allotted").textContent = usd(s.members.reduce((a, m) => a + (m.cap_usd ?? 0), 0));
  drawMembers();
  drawCalls();
}

// -- dialogs -----------------------------------------------------------------
for (const d of document.querySelectorAll("dialog")) {
  for (const b of d.querySelectorAll("[data-close]")) b.addEventListener("click", () => d.close());
}

function showKey(title, r) {
  $("key-title").textContent = title;
  $("invite-url").value = r.invite_url;
  $("invite-command").value = r.command;
  $("key-lines").textContent = r.setup;
  $("key-dialog").querySelector("[data-localhost]").hidden = !isLocal(state.gateway_url);
  for (const d of $("key-dialog").querySelectorAll("details")) d.open = false;
  open("key-dialog");
}
$("key-dialog").addEventListener("close", () => {
  for (const id of ["invite-url", "invite-command"]) $(id).value = "";
  $("key-lines").textContent = "";
});
for (const b of document.querySelectorAll("[data-copy]")) {
  const label = b.textContent;
  b.addEventListener("click", async () => {
    const source = $(b.dataset.copy);
    const text = source.value ?? source.textContent;
    try {
      await navigator.clipboard.writeText(text);
      b.textContent = "Copied";
    } catch { // no clipboard API over plain http on a LAN address: select it instead
      if (source.select) source.select(); else getSelection().selectAllChildren(source);
      b.textContent = document.execCommand("copy") ? "Copied" : "Press Ctrl/Cmd+C";
    }
    setTimeout(() => { b.textContent = label; }, 2000);
  });
}

// datetime-local works in the browser's time zone; the server keeps UTC.
const toLocalInput = (iso) => {
  if (!iso) return "";
  const d = new Date(iso);
  return new Date(d.getTime() - d.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
};
const fromLocalInput = (v) => (v ? new Date(v).toISOString() : null);

$("add").addEventListener("click", () => {
  const form = $("add-dialog").querySelector("form");
  form.reset();
  $("add-cap-label").textContent = `Cap, USD${per()}`;
  const last = state.members.at(-1);
  form.elements.cap_usd.value = last?.cap_usd ?? Math.round(state.budget_usd * 20) / 100;
  open("add-dialog");
});
onSubmit($("add-dialog").querySelector("form"), async (f) => {
  const r = await api("POST", "members", { name: f.name, cap_usd: Number(f.cap_usd) });
  $("add-dialog").close();
  await refresh();
  showKey(`Invite ${r.name}`, r);
});

$("settings").addEventListener("click", () => {
  const form = $("settings-dialog").querySelector("form");
  form.elements.budget_usd.value = state.budget_usd;
  form.elements.period.value = state.period;
  form.elements.ends_at.value = toLocalInput(state.ends_at);
  $("period-hint").hidden = true;
  setAddress(form, state.gateway_url);
  open("settings-dialog");
});
for (const radio of $("settings-dialog").querySelectorAll("input[name=period]")) {
  radio.addEventListener("change", () => {
    $("period-hint").hidden = radio.value === state.period;
    $("period-hint").textContent = radio.value === "daily" ? "Spend starts again from $0.00 today." : "What was spent today counts towards the total. Earlier days don't.";
  });
}
onSubmit($("settings-dialog").querySelector("form"), async (f) => {
  await api("PUT", "team", { budget_usd: Number(f.budget_usd), period: f.period, gateway_url: f.gateway_url, ends_at: fromLocalInput(f.ends_at) });
  $("settings-dialog").close();
  toast("Saved", true);
  await refresh();
});

let confirmed = null;
function confirm(title, text, button, action) {
  $("confirm-title").textContent = title;
  $("confirm-text").textContent = text;
  $("confirm-ok").textContent = button;
  confirmed = action;
  open("confirm-dialog");
}
onSubmit($("confirm-dialog").querySelector("form"), () => confirmed());
const confirmNewKey = (m) => confirm(`New key for ${m.name}?`, "Their current key and any unused invite stop working straight away.", "Issue new key", async () => {
  const r = await api("POST", `members/${m.id}/rotate`);
  $("confirm-dialog").close();
  showKey(`New invite for ${r.name}`, r);
});
const confirmRemove = (m) => confirm(`Remove ${m.name}?`, "Their key stops working straight away. What they spent still counts towards the team budget.", "Remove", async () => {
  await api("DELETE", `members/${m.id}`);
  $("confirm-dialog").close();
  toast(`${m.name} removed`, true);
  await refresh();
});

// -- session -------------------------------------------------------------------
function show(id) {
  for (const x of ["setup", "setup-locked", "login", "board"]) $(x).hidden = x !== id;
  $("controls").hidden = id !== "board";
  $(id).querySelector("input:not([type=range]):not([type=number]):not([type=hidden])")?.focus({ preventScroll: true });
  scrollTo(0, 0);
}

let connected = true;
async function refresh() {
  try {
    state = await api("GET", "state");
    if (!connected) toast("");
    connected = true;
    draw();
    if ($("board").hidden) show("board");
  } catch (err) {
    if (err.status === 401) return start();
    connected = false;
    toast(`${err.message}. Retrying…`);
  }
}

async function start() {
  clearInterval(timer);
  for (const d of document.querySelectorAll("dialog[open]")) d.close();
  let s;
  try {
    s = await api("GET", "session");
  } catch (err) {
    toast(`${err.message}. Retrying…`);
    setTimeout(start, 2000);
    return;
  }
  toast("");
  $("mode").hidden = false;
  $("mode").textContent = s.live ? "Live" : "Simulated, nothing is charged";
  $("mode").classList.toggle("mode--live", s.live);
  const code = new URLSearchParams(location.search).get("setup");
  if (s.setup && !code) {
    show("setup-locked");
  } else if (s.setup) {
    $("setup").elements.setup_code.value = code;
    setAddress($("setup"), s.address || location.origin);
    show("setup");
  } else if (!s.signed_in) {
    $("login-team").textContent = s.team;
    show("login");
  } else {
    await refresh();
    timer = setInterval(() => { if (!document.hidden) refresh(); }, 2000);
  }
}
onSubmit($("setup"), async (f) => {
  await api("POST", "setup", { ...f, budget_usd: Number(f.budget_usd), ends_at: fromLocalInput(f.ends_at) });
  $("setup").reset();
  history.replaceState(null, "", "/"); // the setup code has done its job
  await start();
});
onSubmit($("login"), async (f) => { await api("POST", "login", f); $("login").reset(); await start(); });
$("logout").addEventListener("click", async () => { await api("POST", "logout").catch(() => {}); start(); });
document.addEventListener("visibilitychange", () => { if (!document.hidden && !$("board").hidden) refresh(); });
start();
