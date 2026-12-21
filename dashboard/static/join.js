// The member's side of an invite: shows what they're joining and the one
// command that sets them up. Reading the invite here doesn't use it up;
// running the command does.
const $ = (id) => document.getElementById(id);
const code = location.pathname.split("/").pop();
const usd = (n) => "$" + n.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });

function show(id) {
  for (const x of ["loading", "gone", "invite"]) $(x).hidden = x !== id;
}

async function load() {
  let r;
  try {
    r = await fetch(`/api/console/invites/${encodeURIComponent(code)}`);
  } catch {
    $("gone-text").textContent = "Couldn’t reach your team’s Budget Governor. Are you on the team’s network or Tailscale?";
    return show("gone");
  }
  const data = await r.json().catch(() => ({}));
  if (!r.ok) {
    $("gone-text").textContent = typeof data.detail === "string" ? data.detail : "Ask your team admin for a new invite.";
    return show("gone");
  }
  document.title = `Join ${data.team} · Budget Governor`;
  $("title").textContent = `Join ${data.team}`;
  const cap = data.cap_usd === null ? "no personal cap" : `a ${usd(data.cap_usd)} cap${data.period === "daily" ? " a day" : " for the event"}`;
  const ends = data.ends_at ? ` The budget closes ${new Date(data.ends_at).toLocaleString([], { weekday: "long", hour: "2-digit", minute: "2-digit", hour12: false })}.` : "";
  $("summary").textContent = `You’re joining as ${data.name} with ${cap}.${ends}`;
  $("command").value = data.command;
  show("invite");
}

$("copy").addEventListener("click", async () => {
  try {
    await navigator.clipboard.writeText($("command").value);
    $("copy").textContent = "Copied";
  } catch { // no clipboard API over plain http: select it instead
    $("command").select();
    $("copy").textContent = document.execCommand("copy") ? "Copied" : "Press Ctrl/Cmd+C";
  }
});

load();
