#!/bin/bash
# e2e.sh - end-to-end smoke test: real MT5 terminal (Wine, Docker) + GoBridge EA
# + the Go example app. Passes only when the app receives a tick through the EA,
# over every transport asked for. Evidence (logs, screenshots) is always
# collected, pass or fail.
#
# Usage: scripts/e2e.sh [options]
#   --build          build the image ($E2E_IMAGE, default gomql5/mt5:local) first
#                    (else it must exist)
#   --image-only     with --build: build the image and exit (no test run)
#   --transport LIST direct (default), nats-ws, nats-tcp, or a comma list of them
#                    (e.g. direct,nats-ws,nats-tcp), run one after the other, each
#                    with its own PASS/FAIL line naming the transport:
#                      direct    the EA dials the Go app (token auth)
#                      nats-ws   the EA and the app (-transport nats) meet on a
#                                nats:2.15.3 server running docker/nats/nats.conf;
#                                the EA must connect over WebSocket
#                      nats-tcp  the same, but the EA's WebSocket port points at a
#                                closed port, so it must fall back to plain TCP
#                    nats-*: the transport the EA reports in its hello must match.
#   --compose        run docker-compose.yml (plus docker-compose.nats.yml for nats-*)
#                    instead of host mode
#   --id ID          prefix of every container, network and compose project the run
#                    creates (default gomql5-e2e-<timestamp>; [a-z0-9][a-z0-9_-]*)
#   --keep           leave the terminal running afterwards (inspect with scripts/mt5ctl.sh)
#   --token T        token given to the EA (default e2e-token)
#   --app-token T    token the Go app expects (default: same; set differently to test
#                    rejection; direct transport in host mode only)
#   --port P         Go server port, direct host mode (default 7788)
#   --timeout S      seconds to wait for the first tick, per transport (default 300)
#   --out DIR        evidence directory (default e2e-out/<timestamp>), one
#                    subdirectory per transport
#
# Host mode runs the Go app on the host. direct: the terminal uses host
# networking and dials 127.0.0.1:P. nats-*: the terminal and the nats server
# share the network <id>-<transport>-net; the EA reaches the server by its
# container name (the entrypoint resolves it), the app through a port published
# on 127.0.0.1. The NATS passwords are random for every run.
#
# Build-time environment (all optional, for proxies/rate limits):
#   E2E_CA_CERT=path  CA bundle passed as the ca_cert build secret
#   HTTPS_PROXY/HTTP_PROXY  passed as build args, and builds use --network host
#   BASE_IMAGE, GO_IMAGE    base image overrides (e.g. mirror.gcr.io/library/...)
#
# E2E_IMAGE=tag (default gomql5/mt5:local): image to build (--build) and run
#   (--compose passes it as MT5_IMAGE).
# E2E_POLL=S (default 5): seconds between checks while waiting for the tick.
#
# Exit 0 = a tick over every transport; 1 = failure (reasons printed, evidence
# in --out); 2 = bad usage.
set -euo pipefail
cd "$(dirname "$0")/.."

NATS_IMAGE=nats:2.15.3
# nats-tcp: the EA's WebSocket port. nats.conf opens 4222 and 8080 only, so the
# connection to 8081 is refused and the EA falls back to 4222.
NATS_CLOSED_WS_PORT=8081
APP_IMAGE=gomql5e2e-app

usage_err() { echo "e2e: $*" >&2; exit 2; }
val() { [ -n "${2:-}" ] || usage_err "$1 needs a value"; }

IMAGE_ONLY=0 BUILD=0 COMPOSE=0 KEEP=0 TOKEN=e2e-token APP_TOKEN="" PORT=7788 TIMEOUT=300 OUT=""
TRANSPORTS=direct ID=""
while [ $# -gt 0 ]; do
  case $1 in
    --build) BUILD=1 ;;
    --image-only) IMAGE_ONLY=1 ;;
    --transport) val "$1" "${2:-}"; TRANSPORTS=$2; shift ;;
    --compose) COMPOSE=1 ;;
    --id) val "$1" "${2:-}"; ID=$2; shift ;;
    --keep) KEEP=1 ;;
    --token) val "$1" "${2:-}"; TOKEN=$2; shift ;;
    --app-token) val "$1" "${2:-}"; APP_TOKEN=$2; shift ;;
    --port) val "$1" "${2:-}"; PORT=$2; shift ;;
    --timeout) val "$1" "${2:-}"; TIMEOUT=$2; shift ;;
    --out) val "$1" "${2:-}"; OUT=$2; shift ;;
    -h | --help) sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
    *) usage_err "unknown option $1" ;;
  esac
  shift
done

# --transport: a comma list of known names, no empty item, no repeat.
case ",$TRANSPORTS," in *,,*) usage_err "--transport '$TRANSPORTS': empty item" ;; esac
IFS=, read -ra TLIST <<<"$TRANSPORTS"
seen=","
HAS_NATS=0
for t in "${TLIST[@]}"; do
  case $t in
    direct) ;;
    nats-ws | nats-tcp) HAS_NATS=1 ;;
    *) usage_err "--transport: unknown transport '$t' (want direct, nats-ws or nats-tcp)" ;;
  esac
  case $seen in *",$t,"*) usage_err "--transport: '$t' given twice" ;; esac
  seen="$seen$t,"
done

TS=$(date +%Y%m%d-%H%M%S)
ID="${ID:-gomql5-e2e-$TS}"
[[ "$ID" =~ ^[a-z0-9][a-z0-9_-]*$ ]] || usage_err "--id '$ID': want [a-z0-9][a-z0-9_-]*"
if [ -n "$APP_TOKEN" ] && [ "$APP_TOKEN" != "$TOKEN" ]; then
  [ $COMPOSE = 0 ] || usage_err "--app-token is host mode only"
  [ $HAS_NATS = 0 ] || usage_err "--app-token applies to the direct transport only"
fi
APP_TOKEN="${APP_TOKEN:-$TOKEN}"
OUT="${OUT:-e2e-out/$TS}"
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
IMAGE=${E2E_IMAGE:-gomql5/mt5:local}
POLL=${E2E_POLL:-5}

say() { echo "[e2e] $*"; }

build_args() {
  local a=()
  if [ -n "${HTTPS_PROXY:-${https_proxy:-}}" ]; then
    local p="${HTTPS_PROXY:-${https_proxy:-}}"
    a+=(--network host --build-arg "HTTPS_PROXY=$p" --build-arg "https_proxy=$p"
      --build-arg "HTTP_PROXY=${HTTP_PROXY:-$p}" --build-arg "http_proxy=${HTTP_PROXY:-$p}")
  fi
  [ -n "${E2E_CA_CERT:-}" ] && a+=(--secret "id=ca_cert,src=$E2E_CA_CERT")
  [ -n "${BASE_IMAGE:-}" ] && a+=(--build-arg "BASE_IMAGE=$BASE_IMAGE")
  [ -n "${GO_IMAGE:-}" ] && a+=(--build-arg "GO_IMAGE=$GO_IMAGE")
  # printf on an empty array still prints one empty line, which mapfile turns
  # into an empty "" argument (docker then reads it as the build context).
  [ ${#a[@]} -eq 0 ] || printf '%s\n' "${a[@]}"
}

if [ $BUILD = 1 ]; then
  say "building $IMAGE (log: $OUT/build.log)"
  mapfile -t BA < <(build_args)
  DOCKER_BUILDKIT=1 docker build "${BA[@]}" -f docker/mt5/Dockerfile -t "$IMAGE" . >"$OUT/build.log" 2>&1 ||
    { say "FAIL: image build failed"; tail -20 "$OUT/build.log"; exit 1; }
fi
docker image inspect "$IMAGE" >/dev/null 2>&1 || { say "FAIL: $IMAGE missing (use --build)"; exit 1; }
if [ $IMAGE_ONLY = 1 ]; then
  say "PASS: image $IMAGE $(docker image inspect -f '{{.Id}} {{.Created}}' "$IMAGE")"
  exit 0
fi

# The app, built once for every transport.
if [ $COMPOSE = 0 ]; then
  go build -o "$OUT/basic" ./examples/basic
else
  mapfile -t BA < <(build_args)
  DOCKER_BUILDKIT=1 docker build "${BA[@]}" -f examples/basic/Dockerfile -t "$APP_IMAGE" . >"$OUT/app-build.log" 2>&1 ||
    { say "FAIL: app image build failed"; tail -20 "$OUT/app-build.log"; exit 1; }
fi

randhex() { od -An -N12 -tx1 /dev/urandom | tr -d ' \n'; }
running() { [ "$(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = "true" ]; }

# State of the transport being run; cleanup_one undoes what it names.
T="" TOUT="" CONTAINER="" NATS_C="" NET="" PROJECT="" ENVF="" APP_PID=""
CFILES=()

app_log() {
  if [ -n "$PROJECT" ]; then
    docker compose -p "$PROJECT" "${CFILES[@]}" --env-file "$ENVF" logs --no-log-prefix app 2>&1
  else
    cat "$TOUT/app.log" 2>/dev/null
  fi
}

collect() {
  local c=$CONTAINER
  say "collecting evidence in $TOUT"
  docker logs "$c" >"$TOUT/container.log" 2>&1 || true
  [ -z "$NATS_C" ] || docker logs "$NATS_C" >"$TOUT/nats.log" 2>&1 || true
  if running "$c"; then
    scripts/mt5ctl.sh -c "$c" -o "$TOUT" status >"$TOUT/status.txt" 2>&1 || true
    scripts/mt5ctl.sh -c "$c" -o "$TOUT" logs terminal 200 >"$TOUT/terminal.log" 2>&1 || true
    scripts/mt5ctl.sh -c "$c" -o "$TOUT" logs compile >"$TOUT/compile.log" 2>&1 || true
    scripts/mt5ctl.sh -c "$c" -o "$TOUT" shot screen >/dev/null 2>&1 || true
    scripts/mt5ctl.sh -c "$c" -o "$TOUT" goto experts-log >/dev/null 2>&1 || true
  fi
}

cleanup_one() {
  if [ -n "$APP_PID" ]; then kill "$APP_PID" 2>/dev/null || true; fi
  if [ $KEEP = 1 ]; then
    [ -z "$CONTAINER" ] || say "--keep: $T terminal left running as $CONTAINER (scripts/mt5ctl.sh -c $CONTAINER status)"
  elif [ -n "$PROJECT" ]; then
    docker compose -p "$PROJECT" "${CFILES[@]}" --env-file "$ENVF" down -v -t 30 >/dev/null 2>&1 || true
    rm -f "$ENVF"
  else
    # Stop first (the EA sends its bye), then remove: rm is synchronous, so the
    # network is free of endpoints afterwards.
    local c
    for c in $CONTAINER $NATS_C; do
      docker stop -t 30 "$c" >/dev/null 2>&1 || true
      docker rm -f "$c" >/dev/null 2>&1 || true
    done
    [ -z "$NET" ] || docker network rm "$NET" >/dev/null 2>&1 || true
  fi
  T="" CONTAINER="" NATS_C="" NET="" PROJECT="" ENVF="" APP_PID=""
  CFILES=()
}
trap cleanup_one EXIT
trap 'exit 130' INT TERM

start_host() { # transport, ws port, EA password, Go password -> sets CONTAINER, NATS_C, NET, APP_PID
  local t=$1 ws=$2 eap=$3 gop=$4 addr="" deadline
  CONTAINER="$ID-$t-mt5"
  if [ "$t" = direct ]; then
    say "$t: Go app on 127.0.0.1:$PORT, terminal $CONTAINER (host network)"
    GOBRIDGE_TOKEN="$APP_TOKEN" "$OUT/basic" -listen "127.0.0.1:$PORT" -ticks 1 >"$TOUT/app.log" 2>&1 &
    APP_PID=$!
    docker run -d --name "$CONTAINER" --network host --shm-size 512m \
      -e GOBRIDGE_TOKEN="$TOKEN" -e GOBRIDGE_HOST=127.0.0.1 -e GOBRIDGE_PORT="$PORT" "$IMAGE" >/dev/null ||
      { START_ERR="docker run $CONTAINER failed"; return 1; }
    return 0
  fi
  NET="$ID-$t-net" NATS_C="$ID-$t-nats"
  docker network create "$NET" >/dev/null || { START_ERR="docker network create $NET failed"; return 1; }
  NATS_EA_PASS=$eap NATS_GO_PASS=$gop docker run -d --name "$NATS_C" --network "$NET" -p 127.0.0.1::4222 \
    -e NATS_EA_PASS -e NATS_GO_PASS -v "$(pwd)/docker/nats/nats.conf:/etc/nats/nats.conf:ro" \
    "$NATS_IMAGE" -c /etc/nats/nats.conf >/dev/null || { START_ERR="docker run $NATS_C failed"; return 1; }
  deadline=$((SECONDS + 60))
  until docker logs "$NATS_C" 2>&1 | grep -q 'Server is ready'; do
    running "$NATS_C" || { START_ERR="nats server exited: $(docker logs "$NATS_C" 2>&1 | tail -1)"; return 1; }
    [ $SECONDS -lt $deadline ] || { START_ERR="nats server not ready within 60s"; return 1; }
    sleep "$POLL"
  done
  addr=$(docker port "$NATS_C" 4222/tcp | head -1)
  [ -n "$addr" ] || { START_ERR="no published port for $NATS_C 4222"; return 1; }
  say "$t: nats $NATS_C (app: nats://$addr), terminal $CONTAINER on $NET, EA WebSocket port $ws"
  NATS_GO_USER=go NATS_GO_PASS=$gop "$OUT/basic" -transport nats -nats-url "nats://$addr" -ticks 1 >"$TOUT/app.log" 2>&1 &
  APP_PID=$!
  NATS_EA_PASS=$eap docker run -d --name "$CONTAINER" --network "$NET" --shm-size 512m \
    -e GOBRIDGE_TRANSPORT=nats -e NATS_HOST="$NATS_C" -e NATS_WS_PORT="$ws" -e NATS_EA_PASS "$IMAGE" >/dev/null ||
    { START_ERR="docker run $CONTAINER failed"; return 1; }
}

start_compose() { # transport, ws port, EA password, Go password -> sets PROJECT, CONTAINER, NATS_C
  local t=$1 ws=$2 eap=$3 gop=$4
  PROJECT="$ID-$t" CONTAINER="$ID-$t-mt5-1"
  ENVF="$TOUT/compose.env" # removed by cleanup_one (holds the token and passwords)
  CFILES=(-f docker-compose.yml)
  (
    umask 077
    printf 'GOBRIDGE_TOKEN=%s\nMT5_IMAGE=%s\nAPP_IMAGE=%s\n' "$TOKEN" "$IMAGE" "$APP_IMAGE"
    [ "$t" = direct ] || printf 'NATS_EA_PASS=%s\nNATS_GO_PASS=%s\nNATS_WS_PORT=%s\n' "$eap" "$gop" "$ws"
  ) >"$ENVF"
  if [ "$t" != direct ]; then
    CFILES+=(-f docker-compose.nats.yml)
    NATS_C="$ID-$t-nats-1"
  fi
  say "$t: compose project $PROJECT (${CFILES[*]})"
  docker compose -p "$PROJECT" "${CFILES[@]}" --env-file "$ENVF" up -d --no-build >"$TOUT/compose-up.log" 2>&1 ||
    { START_ERR="compose up: $(tail -3 "$TOUT/compose-up.log" | tr '\n' ' ')"; return 1; }
}

wait_tick() { # -> RESULT=pass|fail, REASON
  local deadline=$((SECONDS + TIMEOUT)) alive log
  RESULT="" REASON=""
  while :; do
    # Liveness before the log: a log read after the app exited is complete.
    alive=1
    if [ -n "$APP_PID" ] && ! kill -0 "$APP_PID" 2>/dev/null; then alive=0; fi
    log=$(app_log || true)
    if grep -q '^tick ' <<<"$log"; then RESULT=pass; return; fi
    if grep -q 'handshake rejected' <<<"$log"; then
      RESULT=fail REASON="Go server rejected the EA: $(grep -o 'handshake rejected[^"]*' <<<"$log" | head -1)"; return
    fi
    if [ $alive = 0 ]; then RESULT=fail REASON="Go app exited: $(tail -1 <<<"$log")"; return; fi
    if docker logs "$CONTAINER" 2>&1 | grep -qE 'compilation failed|cannot resolve'; then
      RESULT=fail REASON="container: $(docker logs "$CONTAINER" 2>&1 | grep -E 'compilation failed|cannot resolve' | head -1)"; return
    fi
    running "$CONTAINER" || { RESULT=fail REASON="terminal container exited"; return; }
    if [ -n "$NATS_C" ] && ! running "$NATS_C"; then RESULT=fail REASON="nats server exited"; return; fi
    [ $SECONDS -lt $deadline ] || { RESULT=fail REASON="no tick within ${TIMEOUT}s"; return; }
    sleep "$POLL"
  done
}

run_one() { # transport -> appends to PASSED or FAILED; prints its PASS/FAIL line
  local t=$1 want="" ws=8080 eap="" gop="" log got conn node tick
  T=$t TOUT="$OUT/$t"
  mkdir -p "$TOUT"
  case $t in
    nats-ws) want=nats-ws ;;
    nats-tcp) want=nats-tcp ws=$NATS_CLOSED_WS_PORT ;;
  esac
  [ -z "$want" ] || { eap=$(randhex); gop=$(randhex); }
  START_ERR=""
  if [ $COMPOSE = 0 ]; then start_host "$t" "$ws" "$eap" "$gop" || true; else start_compose "$t" "$ws" "$eap" "$gop" || true; fi
  if [ -n "$START_ERR" ]; then
    RESULT=fail REASON=$START_ERR
  else
    wait_tick
  fi
  log=$(app_log || true)
  printf '%s\n' "$log" >"$TOUT/app.log.final"
  [ -z "$CONTAINER" ] || collect
  if [ "$RESULT" = pass ] && [ -n "$want" ]; then
    got=$(grep -m1 -o ' NATS node=.* transport=[a-z-]*' <<<"$log" | sed 's/.*transport=//' || true)
    [ "$got" = "$want" ] || RESULT=fail REASON="EA connected via '${got:-?}', want '$want'"
  fi
  cleanup_one
  if [ "$RESULT" = pass ]; then
    conn=$(grep -m1 'connected:' <<<"$log" | sed 's/^[0-9/: ]*//' || true)
    node=$(grep -m1 ' NATS node=' <<<"$log" | sed 's/^.* NATS //' || true)
    tick=$(grep -m1 '^tick ' <<<"$log" || true)
    say "PASS $t: $conn${node:+ [$node]}; $tick"
    PASSED+=("$t")
  else
    say "FAIL $t: $REASON"
    say "      evidence: $TOUT (container.log, app.log.final, terminal.log, screen.png, experts-log.png)"
    FAILED+=("$t")
  fi
}

PASSED=() FAILED=()
for t in "${TLIST[@]}"; do run_one "$t"; done
if [ ${#TLIST[@]} -gt 1 ]; then
  say "summary: passed: ${PASSED[*]:-none}; failed: ${FAILED[*]:-none}"
fi
[ ${#FAILED[@]} -eq 0 ]
