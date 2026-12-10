#!/bin/bash
# Tests entrypoint.sh's GOBRIDGE_TRANSPORT handling under set -euo pipefail:
# the transport switch (required variables, PEER_HOST/PEER_PORTS) and the EA
# preset it writes (InpTransport=nats ... or the direct-mode inputs).
# Run: bash docker/mt5/test/transport_test.sh
set -u
here=$(cd "$(dirname "$0")" && pwd)
ep="$here/../entrypoint.sh"
switch=$(sed -n '/^case "\$GOBRIDGE_TRANSPORT" in/,/^esac$/p' "$ep")
preset=$(sed -n '/^if \[ "\$GOBRIDGE_TRANSPORT" = nats \]; then/,/^fi$/p' "$ep")
[ -n "$switch" ] || { echo "FAIL: transport switch not found"; exit 1; }
[ -n "$preset" ] || { echo "FAIL: preset block not found"; exit 1; }
fail=0
run() { # env assignments... -> "exit=<code> PEER=<host> PORTS=<ports>" and the preset lines
  env -i PATH="$PATH" "$@" bash -c '
    set -euo pipefail
    log() { echo "log: $*"; }
    write_utf16() { printf "%s\n" "$2"; }
    GOBRIDGE_TRANSPORT="${GOBRIDGE_TRANSPORT:-direct}"
    GOBRIDGE_HOST="${GOBRIDGE_HOST:-host.docker.internal}"
    GOBRIDGE_PORT="${GOBRIDGE_PORT:-7788}"
    MT5_DIR=/x
    eval "$1"
    echo "PEER=$PEER_HOST PORTS=$PEER_PORTS"
    EA_HOST=$PEER_HOST
    eval "$2"' _ "$switch" "$preset" 2>&1
  echo "exit=$?"
}
check() { # name, expected-substring, env assignments...
  local name=$1 want=$2 out
  shift 2
  out=$(run "$@" | tr '\n' ' ')
  if [[ "$out" == *"$want"* ]]; then echo "ok   $name"; else echo "FAIL $name: $out"; fail=1; fi
}
check "direct is the default"            "PEER=h1 PORTS=7788 InpHost=h1 InpPort=7788 InpToken=t exit=0" \
  GOBRIDGE_TOKEN=t GOBRIDGE_HOST=h1
check "direct needs the token"           "GOBRIDGE_TOKEN is required" GOBRIDGE_TRANSPORT=direct
check "direct without token exits 1"     "exit=1" GOBRIDGE_TRANSPORT=direct
check "nats defaults"                    "PEER=nats PORTS=8080 4222 InpTransport=nats InpNatsHost=nats InpNatsWsPort=8080 InpNatsPort=4222 InpNatsUser=ea InpNatsPass=p InpNode= InpHeartbeatMs=2000 exit=0" \
  GOBRIDGE_TRANSPORT=nats NATS_EA_PASS=p
check "nats overrides"                   "PEER=n1 PORTS=0 4223 InpTransport=nats InpNatsHost=n1 InpNatsWsPort=0 InpNatsPort=4223 InpNatsUser=u InpNatsPass=p InpNode=node-1 InpHeartbeatMs=500 exit=0" \
  GOBRIDGE_TRANSPORT=nats NATS_HOST=n1 NATS_WS_PORT=0 NATS_PORT=4223 NATS_EA_USER=u NATS_EA_PASS=p GOBRIDGE_NODE=node-1 GOBRIDGE_HEARTBEAT_MS=500
check "nats needs no token"              "exit=0" GOBRIDGE_TRANSPORT=nats NATS_EA_PASS=p
check "nats needs NATS_EA_PASS"          "NATS_EA_PASS is required" GOBRIDGE_TRANSPORT=nats GOBRIDGE_TOKEN=t
check "unknown transport exits 1"        "must be 'direct' or 'nats' (got 'grpc') exit=1" GOBRIDGE_TRANSPORT=grpc GOBRIDGE_TOKEN=t
exit $fail
