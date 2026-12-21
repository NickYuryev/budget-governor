#!/usr/bin/env python3
"""Manage a team's members and spend caps from the command line.

A "member" is an agent in the control plane: one person (or bot) with its
own gateway key and its own cap. The team itself is the tenant, and its
cap is the ceiling for everyone combined.

    python3 scripts/team.py init my-team --daily 100   # once; prints env to export
    python3 scripts/team.py add bob --daily 25         # prints Bob's key + setup
    python3 scripts/team.py cap bob --daily 40         # change a member's cap
    python3 scripts/team.py cap --daily 150            # change the team cap
    python3 scripts/team.py list                       # caps and spend
    python3 scripts/team.py rotate bob                 # lost key: revoke + reissue
    python3 scripts/team.py remove bob                 # revoke Bob's keys

Use --total instead of --daily for a budget that never resets, such as a
hackathon: `init hack --total 50`, then `add bob --total 10`.

Env: CONTROLPLANE_URL (default http://localhost:8081), GATEWAY_URL (default
http://localhost:8080; also printed in members' setup), BG_TENANT_ID and
BG_ADMIN_KEY (printed by `init`), PLATFORM_BOOTSTRAP_TOKEN (for `init`; read
from .env when unset).
"""

from __future__ import annotations

import argparse
import os
import sys

from seed import request  # same stdlib HTTP helper the seed script uses

CP = os.environ.get("CONTROLPLANE_URL", "http://localhost:8081")
GATEWAY = os.environ.get("GATEWAY_URL", "http://localhost:8080")


def bootstrap_token() -> str:
    """PLATFORM_BOOTSTRAP_TOKEN from the environment, else from the .env make install wrote."""
    if token := os.environ.get("PLATFORM_BOOTSTRAP_TOKEN"):
        return token
    env = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".env")
    if os.path.exists(env):
        for line in open(env):
            if line.startswith("PLATFORM_BOOTSTRAP_TOKEN="):
                return line.split("=", 1)[1].strip()
    return "dev-only-change-me"


def die(msg: str) -> None:
    raise SystemExit(f"error: {msg}")


def call(method: str, path: str, body: dict | None = None, headers: dict | None = None) -> tuple[int, dict]:
    if headers is None:
        key = os.environ.get("BG_ADMIN_KEY") or die("set BG_ADMIN_KEY (printed by `team.py init`)")
        headers = {"Authorization": f"Bearer {key}"}
    return request(method, f"{CP}{path}", headers=headers, body=body)


def tenant_id() -> str:
    return os.environ.get("BG_TENANT_ID") or die("set BG_TENANT_ID (printed by `team.py init`)")


def set_cap(args: argparse.Namespace, agent_id: str | None = None) -> str:
    """Applies --daily or --total and returns it as text ("$25/day")."""
    dollars = args.daily if args.total is None else args.total
    if not 0 <= dollars < float("inf"):
        die("the cap must be 0 or more")
    # A hard cap: no refill, and a one-day window (UTC) or none at all.
    status, resp = call("POST", f"/v1/budgets/{tenant_id()}", {
        "agent_id": agent_id,
        "dollar_limit": dollars,
        "refill_rate_per_min": 0,
        "period_seconds": 86400 if args.total is None else 0,
    })
    if status != 200:
        die(f"setting cap failed: {status} {resp}")
    return f"${dollars:g}" + ("/day" if args.total is None else " total")


def member(name: str) -> dict:
    status, agents = call("GET", "/v1/agents")
    if status != 200:
        die(f"listing members failed: {status} {agents}")
    for a in agents:
        if a["name"] == name:
            return a
    die(f"no member named {name!r}")


def print_setup(name: str, key: str) -> None:
    print(f"\nSend this to {name} (the key is shown only once). For opencode:\n")
    print(f"  export BG_API_KEY={key}")
    print('  export OPENCODE_CONFIG="$HOME/.config/opencode/budget-governor.json"')
    print(f'  curl -fsS --create-dirs -o "$OPENCODE_CONFIG" -H "Authorization: Bearer $BG_API_KEY" {GATEWAY}/v1/opencode.json')
    print(f'  bg-left() {{ curl -fsS -H "Authorization: Bearer $BG_API_KEY" "{GATEWAY}/v1/me?format=text"; }}')
    print("  opencode    # then pick a Budget Governor model with /models")
    print("\nIn that terminal, bg-left prints what they have left.")
    print("\nIt adds to their own opencode config. Other OpenAI-compatible clients:")
    print(f"base URL {GATEWAY}/v1, API key $BG_API_KEY. See docs/team-setup.md.")


def cmd_init(args: argparse.Namespace) -> None:
    platform = {"X-Platform-Token": bootstrap_token()}
    status, tenant = call("POST", "/v1/tenants", {"name": args.team}, headers=platform)
    if status != 201:
        die(f"creating team failed: {status} {tenant}")
    status, key = call("POST", f"/v1/tenants/{tenant['id']}/api-keys", {"scopes": ["admin"], "label": "team-cli"}, headers=platform)
    if status != 201:
        die(f"issuing admin key failed: {status} {key}")
    os.environ["BG_TENANT_ID"], os.environ["BG_ADMIN_KEY"] = tenant["id"], key["api_key"]
    print(f"Team {args.team!r} created with a {set_cap(args)} team cap. Keep this admin key private:\n")
    print(f"  export BG_TENANT_ID={tenant['id']}")
    print(f"  export BG_ADMIN_KEY={key['api_key']}")


def cmd_add(args: argparse.Namespace) -> None:
    status, agent = call("POST", "/v1/agents", {"name": args.name})
    if status != 201:
        die(f"adding member failed: {status} {agent}")
    print(f"Added {args.name} with a {set_cap(args, agent['id'])} cap.")
    print_setup(args.name, agent["api_key"])


def cmd_cap(args: argparse.Namespace) -> None:
    if args.name:
        print(f"{args.name}: cap set to {set_cap(args, member(args.name)['id'])}")
    else:
        print(f"team: cap set to {set_cap(args)}")
    print("Applies to their next request.")


def cmd_list(_: argparse.Namespace) -> None:
    status, agents = call("GET", "/v1/agents")
    if status != 200:
        die(f"listing members failed: {status} {agents}")
    # The gateway enforces the caps, so it knows the spend that counts against them.
    status, budgets = request("GET", f"{GATEWAY}/v1/budgets", headers={"Authorization": f"Bearer {os.environ['BG_ADMIN_KEY']}"})
    if status != 200:
        die(f"reading caps from the gateway failed: {status} {budgets}")
    by_id = {b["agent_id"]: b for b in budgets["data"]}

    print(f"{'member':<20} {'status':<8} {'cap':>14} {'spent':>10}")
    for name, state, key in [(a["name"], "active" if a["active"] else "removed", a["id"]) for a in agents] + [("TEAM TOTAL", "", "")]:
        b = by_id.get(key)
        cap = "-" if b is None else f"${b['limit_usd']:,.2f}" + ("/day" if b["window_seconds"] else " total")
        spent = "-" if b is None else f"${b['spent_usd']:,.2f}"
        print(f"{name:<20} {state:<8} {cap:>14} {spent:>10}")


def cmd_rotate(args: argparse.Namespace) -> None:
    status, resp = call("POST", f"/v1/agents/{member(args.name)['id']}/rotate-key")
    if status != 200:
        die(f"rotating key failed: {status} {resp}")
    print(f"Old key for {args.name} revoked; it stops working immediately.")
    print_setup(args.name, resp["api_key"])


def cmd_remove(args: argparse.Namespace) -> None:
    status, resp = call("DELETE", f"/v1/agents/{member(args.name)['id']}")
    if status != 204:
        die(f"removing member failed: {status} {resp}")
    print(f"{args.name}'s keys revoked; they stop working immediately. Spend history is kept.")


def cap_args(p: argparse.ArgumentParser) -> None:
    g = p.add_mutually_exclusive_group(required=True)
    g.add_argument("--daily", type=float, metavar="USD", help="cap per day (UTC)")
    g.add_argument("--total", type=float, metavar="USD", help="cap that never resets, e.g. for an event")


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="cmd", required=True)
    s = sub.add_parser("init", help="create the team and its admin key")
    s.add_argument("team")
    cap_args(s)
    s = sub.add_parser("add", help="add a member with their own key and cap")
    s.add_argument("name")
    cap_args(s)
    s = sub.add_parser("cap", help="change a member's cap, or the team cap if no name")
    s.add_argument("name", nargs="?")
    cap_args(s)
    sub.add_parser("list", help="members, caps and spend")
    s = sub.add_parser("rotate", help="revoke a member's key and issue a new one")
    s.add_argument("name")
    s = sub.add_parser("remove", help="revoke a member's keys")
    s.add_argument("name")
    args = p.parse_args()
    {"init": cmd_init, "add": cmd_add, "cap": cmd_cap, "list": cmd_list, "rotate": cmd_rotate, "remove": cmd_remove}[args.cmd](args)


if __name__ == "__main__":
    sys.exit(main())
