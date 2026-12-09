#!/usr/bin/env bash
# ==============================================================================
# AgentFinOps - marketplace egress lockdown (host firewall)
#
# Added after the 2026-12-09 React2Shell compromise of agentfinops-marketplace,
# where the attacker used the container to download a second stage from r2.dev.
#
# Policy for the marketplace container (fixed IP on the `edge` network):
#   * replies to connections opened TO it (users, reverse proxy, healthcheck)
#     are allowed;
#   * the ONLY new connection it may open is TCP to gateway:8000;
#   * everything else is logged (rate-limited) and dropped: internet, other
#     containers, the host itself, cloud metadata (100.100.100.200), and
#     usually external DNS as well (internal names like `gateway` still work).
#
# Usage (as root on the Docker host):
#   ./marketplace-egress.sh apply | remove | status
#
# Settings can be overridden via environment or /etc/default/agentfinops-egress.
# EDGE_NET must match EDGE_NET used by docker-compose.prod.yml.
# ==============================================================================
set -euo pipefail

[[ -f /etc/default/agentfinops-egress ]] && . /etc/default/agentfinops-egress

EDGE_NET="${EDGE_NET:-10.231.250}"        # /24 prefix of the `edge` network
MP_IP="${MP_IP:-${EDGE_NET}.30}"          # marketplace
GW_IP="${GW_IP:-${EDGE_NET}.10}"          # gateway
GW_PORT="${GW_PORT:-8000}"
MP_CONTAINER="${MP_CONTAINER:-agentfinops-marketplace}"
CHAIN="AF-MP-EGRESS"
IPT="${IPT:-iptables}"

log() { echo "[marketplace-egress] $*"; }
die() { echo "[marketplace-egress] ERROR: $*" >&2; exit 1; }

[[ $EUID -eq 0 ]] || die "run as root"
command -v "$IPT" >/dev/null || die "$IPT not found"

hook() { # hook <builtin-chain>: idempotently jump from it into $CHAIN, first rule
  "$IPT" -C "$1" -s "$MP_IP" -j "$CHAIN" 2>/dev/null || "$IPT" -I "$1" 1 -s "$MP_IP" -j "$CHAIN"
}
unhook() {
  while "$IPT" -C "$1" -s "$MP_IP" -j "$CHAIN" 2>/dev/null; do
    "$IPT" -D "$1" -s "$MP_IP" -j "$CHAIN"
  done
}

apply() {
  # Container-to-container traffic on the same bridge only hits iptables when
  # br_netfilter is active (Docker normally enables it; make sure).
  modprobe br_netfilter 2>/dev/null || true
  sysctl -qw net.bridge.bridge-nf-call-iptables=1 2>/dev/null || log "WARN: could not enable bridge-nf-call-iptables"

  # Docker keeps DOCKER-USER (and our rules in it) across dockerd restarts.
  # Creating it ourselves lets this script run BEFORE docker.service at boot,
  # so containers with restart policies never start unprotected.
  "$IPT" -N DOCKER-USER 2>/dev/null || true
  "$IPT" -C FORWARD -j DOCKER-USER 2>/dev/null || "$IPT" -I FORWARD 1 -j DOCKER-USER

  "$IPT" -N "$CHAIN" 2>/dev/null || "$IPT" -F "$CHAIN"
  "$IPT" -A "$CHAIN" -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
  "$IPT" -A "$CHAIN" -d "$GW_IP" -p tcp --dport "$GW_PORT" -m conntrack --ctstate NEW -j RETURN
  "$IPT" -A "$CHAIN" -m limit --limit 6/min --limit-burst 10 \
         -j LOG --log-prefix "AF-MP-EGRESS DROP: " --log-level 4
  "$IPT" -A "$CHAIN" -j DROP

  hook DOCKER-USER   # routed traffic: internet, metadata, other bridges, same bridge
  hook INPUT         # traffic addressed to the host itself (sshd, docker-proxy, ...)

  log "applied: $MP_IP may only open tcp -> $GW_IP:$GW_PORT"
  check_ip
}

remove() {
  unhook DOCKER-USER
  unhook INPUT
  "$IPT" -F "$CHAIN" 2>/dev/null || true
  "$IPT" -X "$CHAIN" 2>/dev/null || true
  log "removed"
}

check_ip() {
  command -v docker >/dev/null || return 0
  local ip
  ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$MP_CONTAINER" 2>/dev/null || true)
  if [[ -z "$ip" ]]; then
    log "note: container $MP_CONTAINER not running (rules apply as soon as it starts with $MP_IP)"
  elif [[ " $ip " != *" $MP_IP "* ]]; then
    log "WARN: $MP_CONTAINER has IP(s) '$ip', expected $MP_IP - rules DO NOT cover it!"
    log "      Recreate it with docker-compose.prod.yml (fixed ipv4_address) or fix EDGE_NET."
    return 1
  else
    log "ok: $MP_CONTAINER is $MP_IP"
  fi
}

status() {
  "$IPT" -S "$CHAIN" 2>/dev/null || { log "chain $CHAIN not present (not applied)"; return 1; }
  echo; "$IPT" -L "$CHAIN" -v -n --line-numbers
  echo; log "hooks:"
  "$IPT" -S DOCKER-USER | grep -- "-j $CHAIN" || log "  MISSING in DOCKER-USER"
  "$IPT" -S INPUT       | grep -- "-j $CHAIN" || log "  MISSING in INPUT"
  check_ip || true
}

case "${1:-}" in
  apply)  apply ;;
  remove) remove ;;
  status) status ;;
  *) echo "usage: $0 apply|remove|status" >&2; exit 2 ;;
esac
