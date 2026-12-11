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
#   --check LIST     what each transport must pass, a comma list (host mode only):
#                      tick       the first tick after subscribe_ticks (default;
#                                 always checked)
#                      large      copy_rates_from_pos EURUSD M1 count=100000: a
#                                 result over 1 MiB (about 5 MB) within 30s,
#                                 decoded, then a ping. Catches a quadratic
#                                 response builder and a max_payload (nats.conf)
#                                 or MAX_FRAME below the response
#                      reconnect  nats-* only (direct: see goldrec-e2e.sh
#                                 --restart): the nats server is restarted; the
#                                 old Terminal must close, the EA come back as a
#                                 new session, send no tick for 3 hellos (its tick
#                                 subscriptions are gone) and tick again once the
#                                 Go side subscribes on the new Terminal
#                      clients    nats-* only: a second Go client (its own
#                                 connection and natsbridge.Server) gets the same
#                                 node and session from the EA's reply to
#                                 discover (within 1s of a heartbeat hello, so
#                                 not the next heartbeat, 2s later); that
#                                 discover clears the first client's tick
#                                 subscription (decision 2c); after that the
#                                 subscriptions are the EA's, one set shared
#                                 by both clients (its unsubscribe_ticks("")
#                                 removes the first one's)
#                      restart    nats-* only: the Go side closes and starts
#                                 again; discover finds the same session (timed
#                                 as for clients) and clears the dead
#                                 process's tick subscriptions (decision 2c):
#                                 no tick before the new process subscribes,
#                                 one right after
#                      node       nats-* only: the EA's node id follows the login
#                                 while it runs (424242, 777001, then logged out):
#                                 bye for the old node, the new node with a new
#                                 session and no subscriptions. The terminal has
#                                 no account, so the EA is a copy of the tree
#                                 (E2E_MQL5 or mql5/) built with
#                                 GOBRIDGE_E2E_LOGIN_FILE, and the probe writes
#                                 the login to that file with docker exec
#                    The checks run in this order on one terminal and use
#                    tools/e2eprobe instead of examples/basic. direct skips the
#                    nats-* only ones; clients and node need the unchanging
#                    quote of a terminal without an account.
#   --compose        run docker-compose.yml (plus docker-compose.nats.yml for nats-*)
#                    instead of host mode
#   --id ID          prefix of every container, network and compose project the run
#                    creates (default gomql5-e2e-<timestamp>; [a-z0-9][a-z0-9_-]*)
#   --keep           leave the terminal running afterwards (inspect with scripts/mt5ctl.sh)
#   --token T        token given to the EA (default e2e-token)
#   --app-token T    token the Go app expects (default: same; set differently to test
#                    rejection; direct transport in host mode only)
#   --port P         Go server port, direct host mode (default 7788)
#   --timeout S      seconds to wait for the first tick (with --check large or
#                    reconnect: for every check), per transport (default 300; 600
#                    with large/reconnect)
#   --out DIR        evidence directory (default e2e-out/<timestamp>), one
#                    subdirectory per transport
#
# Host mode runs the Go app on the host. direct: the terminal uses host
# networking and dials 127.0.0.1:P. nats-*: the terminal and the nats server
# share the network <id>-<transport>-net; the EA reaches the server by its
# container name (the entrypoint resolves it), the app through a port published
# on 127.0.0.1 (with --check reconnect a fixed free port, which a restart keeps).
# The NATS passwords are random for every run. nats.conf has one user per node
# (docs/protocol.md, "Auth"): the shipped docker/nats/users.conf has node
# "default", the node of a terminal without an account; --check node writes a
# users file for every node it moves the EA through (tools/natsusers), which
# share the run's EA password (the EA has one InpNatsPass).
#
# Build-time environment (all optional, for proxies/rate limits):
#   E2E_CA_CERT=path  CA bundle passed as the ca_cert build secret
#   HTTPS_PROXY/HTTP_PROXY  passed as build args, and builds use --network host
#   BASE_IMAGE, GO_IMAGE    base image overrides (e.g. mirror.gcr.io/library/...)
#
# E2E_IMAGE=tag (default gomql5/mt5:local): image to build (--build) and run
#   (--compose passes it as MT5_IMAGE).
# E2E_POLL=S (default 5): seconds between checks while waiting for the tick.
# E2E_MQL5=dir (host mode): mount this mql5/ tree over the image's
#   /opt/gobridge/mql5, so the terminal compiles that EA at start (test an EA
#   change, or inject a fault, without rebuilding the image).
# E2E_LARGE_REFUSED=1 (with --check large): the EA's MAX_FRAME (direct, e.g.
#   lowered in an E2E_MQL5 tree) or the nats server's max_payload is below the
#   large response on purpose. large then passes only when the call fails
#   within 30s with the EA's "response too large: " error, followed by a ping
#   (tools/e2eprobe -large-refused); an EA that drops the response fails.
#
# Exit 0 = a tick (and every --check) over every transport; 1 = failure (reasons printed, evidence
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

IMAGE_ONLY=0 BUILD=0 COMPOSE=0 KEEP=0 TOKEN=e2e-token APP_TOKEN="" PORT=7788 TIMEOUT="" OUT=""
TRANSPORTS=direct ID="" CHECKS=tick
while [ $# -gt 0 ]; do
  case $1 in
    --build) BUILD=1 ;;
    --image-only) IMAGE_ONLY=1 ;;
    --transport) val "$1" "${2:-}"; TRANSPORTS=$2; shift ;;
    --check) val "$1" "${2:-}"; CHECKS=$2; shift ;;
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

# --check: the same rules.
case ",$CHECKS," in *,,*) usage_err "--check '$CHECKS': empty item" ;; esac
IFS=, read -ra CLIST <<<"$CHECKS"
seen="," LARGE=0 RECONNECT=0 CLIENTS=0 RESTART=0 NODE=0
for c in "${CLIST[@]}"; do
  case $c in
    tick) ;;
    large) LARGE=1 ;;
    clients) CLIENTS=1 ;;
    restart) RESTART=1 ;;
    node) NODE=1 ;;
    reconnect) RECONNECT=1 ;;
    *) usage_err "--check: unknown check '$c' (want tick, large, clients, restart, node or reconnect)" ;;
  esac
  case $seen in *",$c,"*) usage_err "--check: '$c' given twice" ;; esac
  seen="$seen$c,"
done
for c in "${CLIST[@]}"; do
  case $c in clients | restart | node | reconnect)
    [ $HAS_NATS = 1 ] || usage_err "--check $c needs a nats-* transport" ;;
  esac
done
PROBE=$((LARGE | CLIENTS | RESTART | NODE | RECONNECT))
if [ $PROBE = 1 ] && [ $COMPOSE = 1 ]; then usage_err "--check other than tick: host mode only"; fi
# The file in the terminal's MQL5\Files that the node test build reads as its
# login (GoBridge.mq5 NodeLogin).
E2E_LOGIN_FILE=gobridge-e2e-login.txt
# --check node: the logins the probe sets in turn (0 = logged out: node
# "default"). The NATS nodes the server has users for, and their users file.
NODE_LOGINS=424242,777001,0
NATS_NODES=default
USERS_CONF="$(pwd)/docker/nats/users.conf"
MQL5_MOUNT=()
if [ -n "${E2E_MQL5:-}" ]; then
  [ $COMPOSE = 0 ] || usage_err "E2E_MQL5 is host mode only"
  [ -f "$E2E_MQL5/Experts/GoBridge/GoBridge.mq5" ] || usage_err "E2E_MQL5=$E2E_MQL5: no Experts/GoBridge/GoBridge.mq5"
  MQL5_MOUNT=(-v "$(cd "$E2E_MQL5" && pwd):/opt/gobridge/mql5:ro")
fi
case ${E2E_LARGE_REFUSED:-} in
  "" | 0) ;;
  1) [ $LARGE = 1 ] || usage_err "E2E_LARGE_REFUSED=1 needs --check large" ;;
  *) usage_err "E2E_LARGE_REFUSED='$E2E_LARGE_REFUSED': want 0 or 1" ;;
esac
if [ -z "$TIMEOUT" ]; then TIMEOUT=300; [ $PROBE = 0 ] || TIMEOUT=600; fi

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

# --check node: the nats-* terminals compile a copy of the EA tree whose
# GoBridge.mq5 starts with the GOBRIDGE_E2E_LOGIN_FILE define.
NODE_MOUNT=()
if [ $NODE = 1 ]; then
  NODE_MQL5="$OUT/node-mql5"
  rm -rf "$NODE_MQL5"
  cp -R "${E2E_MQL5:-mql5}" "$NODE_MQL5"
  ea="$NODE_MQL5/Experts/GoBridge/GoBridge.mq5"
  { printf '#define GOBRIDGE_E2E_LOGIN_FILE "%s" // scripts/e2e.sh --check node\n' "$E2E_LOGIN_FILE"; cat "$ea"; } >"$ea.new"
  mv "$ea.new" "$ea"
  NODE_MOUNT=(-v "$NODE_MQL5:/opt/gobridge/mql5:ro")
fi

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
if [ $PROBE = 1 ]; then
  go build -o "$OUT/e2eprobe" ./tools/e2eprobe
  if [ $NODE = 1 ]; then
    for l in ${NODE_LOGINS//,/ }; do [ "$l" = 0 ] || NATS_NODES="$NATS_NODES $l"; done
    USERS_CONF="$OUT/users.conf"
    go build -o "$OUT/natsusers" ./tools/natsusers
    "$OUT/natsusers" -nodes "$NATS_NODES" -o "$USERS_CONF"
  fi
elif [ $COMPOSE = 0 ]; then
  go build -o "$OUT/basic" ./examples/basic
else
  mapfile -t BA < <(build_args)
  DOCKER_BUILDKIT=1 docker build "${BA[@]}" -f examples/basic/Dockerfile -t "$APP_IMAGE" . >"$OUT/app-build.log" 2>&1 ||
    { say "FAIL: app image build failed"; tail -20 "$OUT/app-build.log"; exit 1; }
fi

randhex() { od -An -N12 -tx1 /dev/urandom | tr -d ' \n'; }
# A local port nothing listens on (bash connects to it: refused = free).
free_port() {
  local p
  for _ in $(seq 1 20); do
    p=$((20000 + RANDOM % 20000))
    if ! (: <"/dev/tcp/127.0.0.1/$p") 2>/dev/null; then echo "$p"; return 0; fi
  done
  return 1
}
# app_cmd transport: the Go side's program (APP) and the arguments that end its
# command line (APP_ARGS).
app_cmd() {
  if [ $PROBE = 0 ]; then
    APP=("$OUT/basic") APP_ARGS=(-ticks 1)
    return
  fi
  local c=""
  [ $LARGE = 0 ] || c=large
  if [ "$1" != direct ]; then
    [ $CLIENTS = 0 ] || c="${c:+$c,}clients"
    [ $RESTART = 0 ] || c="${c:+$c,}restart"
    [ $NODE = 0 ] || c="${c:+$c,}node"
    [ $RECONNECT = 0 ] || c="${c:+$c,}reconnect"
  fi
  APP=("$OUT/e2eprobe") APP_ARGS=(-tick-wait 60s -checks "$c")
  [ "${E2E_LARGE_REFUSED:-}" != 1 ] || APP_ARGS+=(-large-refused)
  [ $NODE = 0 ] || [ "$1" = direct ] || APP_ARGS+=(-node-logins "$NODE_LOGINS")
}
running() { [ "$(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = "true" ]; }

# State of the transport being run; cleanup_one undoes what it names.
T="" TOUT="" CONTAINER="" NATS_C="" NET="" PROJECT="" ENVF="" APP_PID=""
CFILES=() APP=() APP_ARGS=()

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
  local t=$1 ws=$2 eap=$3 gop=$4 addr="" deadline pub=127.0.0.1::4222 hp
  CONTAINER="$ID-$t-mt5"
  if [ "$t" = direct ]; then
    say "$t: Go app on 127.0.0.1:$PORT, terminal $CONTAINER (host network)"
    app_cmd "$t"
    [ $RECONNECT = 0 ] || say "$t: --check reconnect is for nats-* (direct: scripts/goldrec-e2e.sh --restart)"
    [ $((CLIENTS | RESTART | NODE)) = 0 ] || say "$t: --check clients, restart and node are for nats-*"
    GOBRIDGE_TOKEN="$APP_TOKEN" "${APP[@]}" -listen "127.0.0.1:$PORT" "${APP_ARGS[@]}" >"$TOUT/app.log" 2>&1 &
    APP_PID=$!
    docker run -d --name "$CONTAINER" --network host --shm-size 512m "${MQL5_MOUNT[@]}" \
      -e GOBRIDGE_TOKEN="$TOKEN" -e GOBRIDGE_HOST=127.0.0.1 -e GOBRIDGE_PORT="$PORT" "$IMAGE" >/dev/null ||
      { START_ERR="docker run $CONTAINER failed"; return 1; }
    return 0
  fi
  NET="$ID-$t-net" NATS_C="$ID-$t-nats"
  if [ $RECONNECT = 1 ]; then
    # docker restart gives a port published as 127.0.0.1::4222 a new number.
    hp=$(free_port) || { START_ERR="no free local port for the nats server"; return 1; }
    pub="127.0.0.1:$hp:4222"
  fi
  docker network create "$NET" >/dev/null || { START_ERR="docker network create $NET failed"; return 1; }
  # One password variable per node (users.conf: NATS_EA_PASS_<node>, '-' as
  # '_'), all the EA's. The subshell exports them with the shell builtin and
  # docker takes them by name (-e NAME), so no password is in any command's argv.
  local n passvars=()
  for n in $NATS_NODES; do passvars+=(-e "NATS_EA_PASS_${n//-/_}"); done
  (
    for n in $NATS_NODES; do export "NATS_EA_PASS_${n//-/_}=$eap"; done
    export NATS_GO_PASS="$gop"
    docker run -d --name "$NATS_C" --network "$NET" -p "$pub" \
      "${passvars[@]}" -e NATS_GO_PASS -v "$(pwd)/docker/nats/nats.conf:/etc/nats/nats.conf:ro" \
      -v "$USERS_CONF:/etc/nats/users.conf:ro" \
      "$NATS_IMAGE" -c /etc/nats/nats.conf >/dev/null
  ) || { START_ERR="docker run $NATS_C failed"; return 1; }
  deadline=$((SECONDS + 60))
  until docker logs "$NATS_C" 2>&1 | grep -q 'Server is ready'; do
    running "$NATS_C" || { START_ERR="nats server exited: $(docker logs "$NATS_C" 2>&1 | tail -1)"; return 1; }
    [ $SECONDS -lt $deadline ] || { START_ERR="nats server not ready within 60s"; return 1; }
    sleep "$POLL"
  done
  addr=$(docker port "$NATS_C" 4222/tcp | head -1)
  [ -n "$addr" ] || { START_ERR="no published port for $NATS_C 4222"; return 1; }
  say "$t: nats $NATS_C (app: nats://$addr), terminal $CONTAINER on $NET, EA WebSocket port $ws"
  app_cmd "$t"
  [ $RECONNECT = 0 ] || APP_ARGS+=(-disrupt "docker restart -t 10 $NATS_C")
  # The probe writes each login to stdin; the file is replaced whole (mv), so
  # the EA never reads half a login.
  [ $NODE = 0 ] || APP_ARGS+=(-set-login "docker exec -i $CONTAINER sh -c 'f=\"\$MT5_DIR/MQL5/Files/$E2E_LOGIN_FILE\"; mkdir -p \"\${f%/*}\" && cat >\"\$f.tmp\" && mv -f \"\$f.tmp\" \"\$f\"'")
  NATS_GO_USER=go NATS_GO_PASS=$gop "${APP[@]}" -transport nats -nats-url "nats://$addr" "${APP_ARGS[@]}" >"$TOUT/app.log" 2>&1 &
  APP_PID=$!
  local mount=("${MQL5_MOUNT[@]}")
  [ $NODE = 0 ] || mount=("${NODE_MOUNT[@]}")
  NATS_EA_PASS=$eap docker run -d --name "$CONTAINER" --network "$NET" --shm-size 512m "${mount[@]}" \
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

restarting_nats() { # app log -> 0 between the probe's disrupt lines
  grep -q '^reconnect: disrupt: ' <<<"$1" && ! grep -q '^reconnect: disrupt done$' <<<"$1"
}

wait_tick() { # -> RESULT=pass|fail, REASON
  local deadline=$((SECONDS + TIMEOUT)) alive log done_re='^tick '
  # The probe exits after its last check.
  [ $PROBE = 0 ] || done_re='^probe: ok$'
  RESULT="" REASON=""
  while :; do
    # Liveness before the log: a log read after the app exited is complete.
    alive=1
    if [ -n "$APP_PID" ] && ! kill -0 "$APP_PID" 2>/dev/null; then alive=0; fi
    log=$(app_log || true)
    if grep -q "$done_re" <<<"$log"; then RESULT=pass; return; fi
    if grep -q 'handshake rejected' <<<"$log"; then
      RESULT=fail REASON="Go server rejected the EA: $(grep -o 'handshake rejected[^"]*' <<<"$log" | head -1)"; return
    fi
    if [ $alive = 0 ]; then RESULT=fail REASON="Go app exited: $(tail -1 <<<"$log")"; return; fi
    if docker logs "$CONTAINER" 2>&1 | grep -qE 'compilation failed|cannot resolve'; then
      RESULT=fail REASON="container: $(docker logs "$CONTAINER" 2>&1 | grep -E 'compilation failed|cannot resolve' | head -1)"; return
    fi
    running "$CONTAINER" || { RESULT=fail REASON="terminal container exited"; return; }
    # Down on purpose while the reconnect check restarts it.
    if [ -n "$NATS_C" ] && ! running "$NATS_C" && ! restarting_nats "$log"; then
      RESULT=fail REASON="nats server exited"; return
    fi
    if [ $SECONDS -ge $deadline ]; then
      RESULT=fail REASON="no tick within ${TIMEOUT}s"
      [ $PROBE = 0 ] || REASON="probe not done within ${TIMEOUT}s (last: $(tail -1 <<<"$log"))"
      return
    fi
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
    if [ "$RESULT" = pass ] && [ $RECONNECT = 1 ]; then
      got=$(grep -m1 -o '^reconnect: ok .* transport=[a-z-]*' <<<"$log" | sed 's/.*transport=//' || true)
      [ "$got" = "$want" ] || RESULT=fail REASON="EA reconnected via '${got:-?}', want '$want'"
    fi
  fi
  cleanup_one
  if [ "$RESULT" = pass ]; then
    conn=$(grep -m1 'connected:' <<<"$log" | sed 's/^[0-9/: ]*//' || true)
    node=$(grep -m1 ' NATS node=' <<<"$log" | sed 's/^.* NATS //' || true)
    tick=$(grep -m1 '^tick ' <<<"$log" || true)
    say "PASS $t: $conn${node:+ [$node]}; $tick"
    while IFS= read -r l; do say "      $l"; done < <(grep -E '^(large|clients|restart|node|reconnect): ok ' <<<"$log" || true)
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
