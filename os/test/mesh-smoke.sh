#!/usr/bin/env bash
# Mesh smoke test: the box's Headscale and tailscaled against the Tailscale version the dadi apps embed.
# Two userspace tailscaled nodes join a throwaway Headscale built from the box's seed config and must
# exchange TSMP pings, which only travel inside a WireGuard session (disco alone is not enough).
# Usage: mesh-smoke.sh CLIENT_TAILSCALE_DIR
#   CLIENT_TAILSCALE_DIR holds tailscale and tailscaled of the app version (thaali/net/build-tailscale.sh TS_VER).
#   HEADSCALE, HEADSCALE_CONFIG, BOX_TAILSCALE, BOX_TAILSCALED default to the paths inside the nas image.
set -euo pipefail

client_dir="${1:?usage: mesh-smoke.sh CLIENT_TAILSCALE_DIR}"
headscale="${HEADSCALE:-/usr/bin/headscale}"
headscale_config="${HEADSCALE_CONFIG:-/etc/headscale/config.yaml}"
box_tailscale="${BOX_TAILSCALE:-/usr/bin/tailscale}"
box_tailscaled="${BOX_TAILSCALED:-/usr/sbin/tailscaled}"
hs_port=18080

work="$(mktemp -d)"
pids=()
cleanup() {
  for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() {
  echo "mesh-smoke: FAIL: $*" >&2
  for f in "$work"/*.log; do
    echo "--- $(basename "$f") (last 40 lines)" >&2
    tail -n 40 "$f" >&2
  done
  exit 1
}

sed -e "s#127.0.0.1:8080#127.0.0.1:$hs_port#g" \
  -e 's#127.0.0.1:9090#127.0.0.1:19090#' \
  -e 's#127.0.0.1:50443#127.0.0.1:50444#' \
  -e "s#/var/lib/headscale#$work#g" \
  -e "s#/var/run/headscale/headscale.sock#$work/headscale.sock#" \
  "$headscale_config" >"$work/headscale.yaml"
hs() { "$headscale" -c "$work/headscale.yaml" "$@"; }

"$headscale" serve -c "$work/headscale.yaml" >"$work/headscale.log" 2>&1 &
pids+=($!)
for _ in $(seq 1 60); do hs users list >/dev/null 2>&1 && break; sleep 1; done
hs users list >/dev/null 2>&1 || fail "headscale did not answer"
hs users create smoke >/dev/null
user_id="$(hs users list -o json | jq -r '.[] | select(.name=="smoke") | .id')"
authkey="$(hs preauthkeys create --user "$user_id" --reusable --expiration 1h | tr -d '\n')"

# join NAME TAILSCALED TAILSCALE PORT: start a userspace node and bring it up on the throwaway Headscale.
join() {
  local name="$1" daemon="$2" cli="$3" port="$4"
  mkdir -p "$work/$name"
  "$daemon" --tun=userspace-networking --state=mem: --statedir="$work/$name" \
    --socket="$work/$name.sock" --port="$port" --no-logs-no-support >"$work/$name.log" 2>&1 &
  pids+=($!)
  for _ in $(seq 1 30); do "$cli" --socket="$work/$name.sock" status >/dev/null 2>&1 && break; sleep 1; done
  "$cli" --socket="$work/$name.sock" up --login-server="http://127.0.0.1:$hs_port" --authkey="$authkey" \
    --hostname="smoke-$name" --accept-dns=false --timeout=60s || fail "$name did not join"
}
join box "$box_tailscaled" "$box_tailscale" 41651
join client "$client_dir/tailscaled" "$client_dir/tailscale" 41652

box() { "$box_tailscale" --socket="$work/box.sock" "$@"; }
client() { "$client_dir/tailscale" --socket="$work/client.sock" "$@"; }
box_ip="$(box ip -4)"
client_ip="$(client ip -4)"
echo "mesh-smoke: headscale $(hs version | head -n1), box tailscale $(box version | head -n1), client tailscale $(client version | head -n1)"
# Clients gate per-peer protocol features (hybrid WireGuard handshakes from capver 152) on the Cap control reports.
caps() { echo "box sees peer Cap $(box debug netmap | jq -c '[.Peers[].Cap]'), client sees peer Cap $(client debug netmap | jq -c '[.Peers[].Cap]')"; }

# tsmp FROM_FN TO_IP: a TSMP pong within about 100s means the WireGuard data path works in that direction.
tsmp() {
  local from="$1" to="$2"
  for _ in $(seq 1 20); do
    "$from" ping --tsmp -c 1 --timeout 3s "$to" >/dev/null 2>&1 && return 0
    sleep 2 # "no matching peer" returns at once until the netmap carries the peer
  done
  return 1
}
tsmp box "$client_ip" || fail "box -> client TSMP ping got no pong (WireGuard data path); $(caps)"
tsmp client "$box_ip" || fail "client -> box TSMP ping got no pong (WireGuard data path); $(caps)"
echo "mesh-smoke: ok, WireGuard data path works both ways; $(caps)"
