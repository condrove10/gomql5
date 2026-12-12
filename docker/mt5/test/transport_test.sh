#!/bin/bash
# Tests entrypoint.sh's GOBRIDGE_TRANSPORT handling under set -euo pipefail:
# the defaults (nats unless GOBRIDGE_TRANSPORT=direct), the transport switch
# (required variables, PEER_HOST/PEER_PORTS) and the EA preset it writes
# (InpTransport=nats ... or InpTransport=direct and the direct-mode inputs:
# the EA's own InpTransport default is nats, so a direct preset must say so).
# The real resolution block runs between the two, with getent stubbed to give
# each name its own address, so a preset that writes the unresolved service
# name (NATS_HOST/GOBRIDGE_HOST) instead of the resolved EA_HOST fails here:
# the terminal's allow-list rejects single-label names (entrypoint.sh).
# Run: bash docker/mt5/test/transport_test.sh
set -u
here=$(cd "$(dirname "$0")" && pwd)
ep="$here/../entrypoint.sh"
defaults=$(sed -n '/^GOBRIDGE_TRANSPORT=/,/^GOBRIDGE_PORT=/p' "$ep")
switch=$(sed -n '/^case "\$GOBRIDGE_TRANSPORT" in/,/^esac$/p' "$ep")
preset=$(sed -n '/^if \[ "\$GOBRIDGE_TRANSPORT" = nats \]; then/,/^fi$/p' "$ep")
resolve=$(sed -n '/^EA_HOST="\$PEER_HOST"/,/^fi$/p' "$ep")
[ "$(wc -l <<<"$defaults")" = 3 ] || { echo "FAIL: transport defaults not found: [$defaults]"; exit 1; }
[ -n "$switch" ] || { echo "FAIL: transport switch not found"; exit 1; }
[ -n "$preset" ] || { echo "FAIL: preset block not found"; exit 1; }
[ -n "$resolve" ] || { echo "FAIL: resolution block not found"; exit 1; }
fail=0
run() { # env assignments... -> "exit=<code> PEER=<host> PORTS=<ports>" and the preset lines
  env -i PATH="$PATH" "$@" bash -c '
    set -euo pipefail
    log() { echo "log: $*"; }
    write_utf16() { printf "%s\n" "$2"; }
    sleep() { :; }
    getent() { # ahostsv4 NAME: a distinct address per name, as Docker DNS would give
      case $2 in
        h1) echo "10.0.0.3 STREAM h1" ;;
        nats) echo "10.0.0.2 STREAM nats" ;;
        n1) echo "10.0.0.4 STREAM n1" ;;
        *) return 2 ;;
      esac
    }
    MT5_DIR=/x
    eval "$1"
    eval "$2"
    echo "PEER=$PEER_HOST PORTS=$PEER_PORTS"
    eval "$4"
    eval "$3"' _ "$defaults" "$switch" "$preset" "$resolve" 2>&1
  echo "exit=$?"
}
check() { # name, expected-substring, env assignments...
  local name=$1 want=$2 out
  shift 2
  out=$(run "$@" | tr '\n' ' ')
  if [[ "$out" == *"$want"* ]]; then echo "ok   $name"; else echo "FAIL $name: $out"; fail=1; fi
}
check "nats is the default"              "PEER=nats PORTS=8080 4222 log: resolved nats -> 10.0.0.2 InpTransport=nats InpNatsHost=10.0.0.2 InpNatsWsPort=8080 InpNatsPort=4222 InpNatsUser= InpNatsPass=p InpNode= InpHeartbeatMs=2000 exit=0" \
  NATS_EA_PASS=p
check "default needs NATS_EA_PASS, names the direct opt-in" "NATS_EA_PASS is required with GOBRIDGE_TRANSPORT=nats (the default; GOBRIDGE_TRANSPORT=direct uses GOBRIDGE_TOKEN instead) exit=1" \
  GOBRIDGE_TOKEN=t GOBRIDGE_HOST=h1
check "direct opt-in"                    "PEER=h1 PORTS=7788 log: resolved h1 -> 10.0.0.3 InpTransport=direct InpHost=10.0.0.3 InpPort=7788 InpToken=t exit=0" \
  GOBRIDGE_TRANSPORT=direct GOBRIDGE_TOKEN=t GOBRIDGE_HOST=h1
check "direct defaults"                  "PEER=host.docker.internal PORTS=7788 " GOBRIDGE_TRANSPORT=direct GOBRIDGE_TOKEN=t
check "direct needs the token"           "GOBRIDGE_TOKEN is required with GOBRIDGE_TRANSPORT=direct exit=1" GOBRIDGE_TRANSPORT=direct NATS_EA_PASS=p
check "nats defaults"                    "PEER=nats PORTS=8080 4222 log: resolved nats -> 10.0.0.2 InpTransport=nats InpNatsHost=10.0.0.2 InpNatsWsPort=8080 InpNatsPort=4222 InpNatsUser= InpNatsPass=p InpNode= InpHeartbeatMs=2000 exit=0" \
  GOBRIDGE_TRANSPORT=nats NATS_EA_PASS=p
check "nats overrides"                   "PEER=n1 PORTS=0 4223 log: resolved n1 -> 10.0.0.4 InpTransport=nats InpNatsHost=10.0.0.4 InpNatsWsPort=0 InpNatsPort=4223 InpNatsUser=u InpNatsPass=p InpNode=node-1 InpHeartbeatMs=500 exit=0" \
  GOBRIDGE_TRANSPORT=nats NATS_HOST=n1 NATS_WS_PORT=0 NATS_PORT=4223 NATS_EA_USER=u NATS_EA_PASS=p GOBRIDGE_NODE=node-1 GOBRIDGE_HEARTBEAT_MS=500
check "nats IP host passes through"      "PEER=10.1.2.3 PORTS=8080 4222 InpTransport=nats InpNatsHost=10.1.2.3 InpNatsWsPort=8080" \
  GOBRIDGE_TRANSPORT=nats NATS_HOST=10.1.2.3 NATS_EA_PASS=p
check "nats unresolvable host exits 1"   "log: cannot resolve no-such-nats exit=1" \
  GOBRIDGE_TRANSPORT=nats NATS_HOST=no-such-nats NATS_EA_PASS=p
check "nats needs no token"              "exit=0" GOBRIDGE_TRANSPORT=nats NATS_EA_PASS=p
check "nats needs NATS_EA_PASS"          "NATS_EA_PASS is required" GOBRIDGE_TRANSPORT=nats GOBRIDGE_TOKEN=t
# The EA's own default (a chart without a preset): nats, as the image's.
mq5="$here/../../../mql5/Experts/GoBridge/GoBridge.mq5"
eadef=$(sed -n 's/^input string InpTransport *= *"\([^"]*\)";.*/\1/p' "$mq5")
if [ "$eadef" = nats ]; then echo "ok   EA InpTransport default is nats"; else echo "FAIL EA InpTransport default: got [$eadef] want [nats]"; fail=1; fi
check "unknown transport exits 1"        "must be 'direct' or 'nats' (got 'grpc') exit=1" GOBRIDGE_TRANSPORT=grpc GOBRIDGE_TOKEN=t
exit $fail
