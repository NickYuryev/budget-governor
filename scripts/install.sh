#!/usr/bin/env bash
# Sets up Budget Governor on this machine and starts it: `make install`.
#
#   scripts/install.sh              # asks for an OpenRouter key if .env has none
#   scripts/install.sh --simulate   # no key, no real spend (OPENROUTER_SIMULATE=true)
#
# Safe to re-run: secrets already in .env are never replaced. Set
# MONITORING=1 to also start Prometheus, Grafana and the rest.
set -eu

cd "$(dirname "$0")/.."
ENV_FILE=.env
SIMULATE=0
[ "${1:-}" = "--simulate" ] && SIMULATE=1

if ! docker info >/dev/null 2>&1; then
  echo "Docker isn't running. Start Docker Desktop (or the docker service) and run this again." >&2
  exit 1
fi

[ -f "$ENV_FILE" ] || { cp .env.example "$ENV_FILE"; echo "Created $ENV_FILE from .env.example"; }
chmod 600 "$ENV_FILE"

get() { sed -n "s/^$1=//p" "$ENV_FILE" | tail -n 1; }

# set KEY VALUE: replaces the KEY= line, or appends one. The value goes
# through the environment, so it is never echoed or mangled by sed.
set_var() {
  VAL="$2" awk -v k="$1" 'BEGIN { v = ENVIRON["VAL"] }
    $0 ~ "^" k "=" { if (!done) print k "=" v; done = 1; next }
    { print }
    END { if (!done) print k "=" v }' "$ENV_FILE" >"$ENV_FILE.tmp"
  mv "$ENV_FILE.tmp" "$ENV_FILE"
  chmod 600 "$ENV_FILE"
}

random() { LC_ALL=C tr -dc 'a-f0-9' </dev/urandom | head -c 40; }

for k in POSTGRES_PASSWORD REDIS_PASSWORD PLATFORM_BOOTSTRAP_TOKEN GF_ADMIN_PASSWORD; do
  v="$(get "$k")"
  # The old example token is public, so it counts as unset.
  if [ -z "$v" ] || [ "$v" = "dev-only-change-me" ]; then
    set_var "$k" "$(random)"
    echo "Generated $k"
  fi
done

if [ "$SIMULATE" = 1 ]; then
  set_var OPENROUTER_SIMULATE true
  echo "Simulated: OpenRouter models answer with fake replies at real prices. No spend."
elif [ -z "$(get OPENROUTER_API_KEY)" ]; then
  key=""
  if [ -t 0 ]; then
    printf "OpenRouter API key (Enter to skip and run simulated): "
    read -rs key
    echo
  fi
  if [ -n "$key" ]; then
    set_var OPENROUTER_API_KEY "$key"
    set_var OPENROUTER_SIMULATE false
    echo "Saved the key. Calls are real and spend OpenRouter credit, within the caps you set."
  else
    echo "No key: running simulated. Re-run make install to add one."
  fi
fi

# The address teammates use: Tailscale HTTPS when this machine is on a
# tailnet (only people you invite can reach it), else the LAN address.
case "$(uname -s)" in
  Darwin) ip="$(ipconfig getifaddr en0 2>/dev/null || ipconfig getifaddr en1 2>/dev/null || true)" ;;
  *) ip="$(hostname -I 2>/dev/null | awk '{print $1}')" ;;
esac
ts_name=""
if command -v tailscale >/dev/null 2>&1 && tailscale status >/dev/null 2>&1; then
  ts_name="$(tailscale status --json 2>/dev/null | python3 -c 'import json, sys; print(json.load(sys.stdin)["Self"]["DNSName"].rstrip("."))' 2>/dev/null || true)"
fi
use_ts=0
if [ -n "$ts_name" ]; then
  answer=y
  if [ -t 0 ]; then
    printf "Serve it on https://%s over Tailscale? Only your tailnet can reach it. [Y/n] " "$ts_name"
    read -r answer || answer=y
  fi
  case "$answer" in [nN]*) ;; *) use_ts=1 ;; esac
fi
if [ "$use_ts" = 1 ]; then
  set_var PUBLIC_URL "https://$ts_name"
elif [ -n "$ip" ]; then
  set_var PUBLIC_URL "http://$ip:${TEAM_PORT:-8080}"
fi

make up

printf "Waiting for the gateway and console"
ok=0
for _ in $(seq 1 90); do
  if curl -fsS -o /dev/null http://localhost:8080/healthz 2>/dev/null &&
    curl -fsS -o /dev/null http://localhost:8080/ 2>/dev/null; then
    ok=1
    break
  fi
  printf "."
  sleep 2
done
echo
if [ "$ok" != 1 ]; then
  echo "Not healthy after 3 minutes. See: docker compose -f deploy/docker-compose.yml ps" >&2
  exit 1
fi

if [ "$use_ts" = 1 ]; then
  tailscale serve --bg http://localhost:8080 >/dev/null
fi

echo
echo "Budget Governor is running. It restarts with Docker; make down stops it."
echo "  Team address: $(get PUBLIC_URL)"
echo "  Create your team (this link only works on this computer):"
echo "    $(make -s setup-link)"
if [ "$use_ts" != 1 ]; then
  echo "  Teammates must be on this network. Anyone on it can reach the address;"
  echo "  with Tailscale only people you invite can: https://tailscale.com/download"
fi
if [ "$(uname -s)" = Darwin ]; then
  echo "  Keep this Mac awake during the event: caffeinate -dims (in its own terminal)"
fi
