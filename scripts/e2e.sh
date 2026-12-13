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
#   --transport LIST nats-ws (default), nats-tcp, direct, or a comma list of them
#                    (e.g. nats-ws,nats-tcp,direct), run one after the other, each
#                    with its own PASS/FAIL line naming the transport. NATS is
#                    the default and preferred transport; direct stays
#                    supported as an explicit opt-in:
#                      nats-ws   the EA and the app (-transport nats) meet on a
#                                nats:2.15.3 server running docker/nats/nats.conf;
#                                the EA must connect over WebSocket
#                      nats-tcp  the same, but the EA's WebSocket port points at a
#                                closed port, so it must fall back to plain TCP
#                      direct    the EA dials the Go app (token auth; opt-in)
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
#   --compose        run docker-compose.yml (nats-*) or docker-compose.direct.yml
#                    (direct) instead of host mode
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
#   --account        the terminal logs in to a broker account (host mode; any
#                    transport, made for nats-ws,nats-tcp). MT5_LOGIN,
#                    MT5_PASSWORD (the read-only/investor password) and
#                    MT5_SERVER come from the environment or, for those not set
#                    there, from E2E_ENV (default .env; linted by
#                    scripts/envlint.sh first, as scripts/session.sh does),
#                    with MT5_EXPECT_SERVER and MT5_SERVERS_DAT as for
#                    scripts/goldrec-e2e.sh --require-live (scripts/lib/live.sh
#                    runs the same preflight: route, expected server, image,
#                    broker reachable). They reach the terminal as docker -e
#                    NAME only, never in an argv. Each transport then uses
#                    tools/e2eprobe -live and passes only when, within
#                    LIVE_BUDGET seconds: the EA's node is the login (after a
#                    'default' node during the login race; GOBRIDGE_NODE, when
#                    set, instead), its hello and account_info name MT5_LOGIN on
#                    the expected server, and goldrec's live classifier sees a
#                    live tick (not the cached quote). nats-*: the NATS users
#                    file has the login's node and 'default' (tools/natsusers),
#                    both with the run's one EA password. The login is masked
#                    as <login> in all output. The terminal's main window
#                    title (L3, read as goldrec-e2e.sh does) must name the
#                    expected server as an account within LIVE_BUDGET, else
#                    FAIL, and say 'Read Only' (the investor password): a
#                    title without it, on any poll or at the read just
#                    before the PASS, stops the run at once (exit 31). A
#                    login the broker rejects (the journal) stops the run at
#                    once (exit 23). Either way no other transport starts and
#                    nothing is retried. --check large and
#                    reconnect work with it; clients and restart need the
#                    unchanging quote of a terminal without an account, node
#                    sets fake logins: those three, and --compose, are refused
#   --servers-dat F  with --account: the terminal's config/servers.dat (default
#                    $MT5_SERVERS_DAT), as goldrec-e2e.sh --servers-dat
#   --state DIR      with --account: the verified servers.dat kept in DIR, as
#                    goldrec-e2e.sh --state (seeded per transport; a passed
#                    transport promotes its terminal's copy)
#   --symbol S       with --account: the symbol to tick (default BTCUSD, a 24/7
#                    symbol; pass a forex symbol when the forex market is open)
#   --live-budget S  with --account: seconds from each transport's start to a
#                    live tick (default $LIVE_BUDGET, else 60)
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
# in --out); a timeout before the EA's hello prints "reason=ea_timeout: the EA
# never connected within Ns", with the EA's own log (experts.log: where it
# connects, its last line) and the nats server's authentication error, still
# exit 1; "no tick within Ns" means the EA said hello. 2 = bad usage.
# --account adds: 11 = E2E_ENV has a line the shell would run (env_unsafe);
# 12-17 = goldrec-e2e.sh's preflight reasons
# (expect_server_missing, no_route, route_unverified, image_stale,
# broker_unreachable, terminal_running); 22 = fallback_server (the journal
# shows the terminal fell back to another server and the transport failed);
# 23 = auth_rejected (the broker rejected the login); 31 = not_read_only (the
# window title lacks 'Read Only': not the investor password): all three stop
# the run.
set -euo pipefail
cd "$(dirname "$0")/.."
# shellcheck source=scripts/lib/live.sh
. scripts/lib/live.sh # --account: goldrec-e2e.sh's preflight, journal checks, masking
# shellcheck source=scripts/lib/nats.sh
. scripts/lib/nats.sh # the nats server, its users file, the terminal's NATS env (shared with goldrec-e2e.sh)

APP_IMAGE=gomql5e2e-app

usage_err() { echo "e2e: $*" >&2; exit 2; }
val() { [ -n "${2:-}" ] || usage_err "$1 needs a value"; }

IMAGE_ONLY=0 BUILD=0 COMPOSE=0 KEEP=0 TOKEN=e2e-token APP_TOKEN="" PORT=7788 TIMEOUT="" OUT=""
TRANSPORTS=nats-ws ID="" CHECKS=tick
ACCOUNT=0 SERVERS_DAT="" STATE_DIR="" SYMBOL="" BUDGET_OPT=""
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
    --account) ACCOUNT=1 ;;
    --servers-dat) val "$1" "${2:-}"; SERVERS_DAT=$2; shift ;;
    --state) val "$1" "${2:-}"; STATE_DIR=$2; shift ;;
    --symbol) val "$1" "${2:-}"; SYMBOL=$2; shift ;;
    --live-budget) val "$1" "${2:-}"; BUDGET_OPT=$2; shift ;;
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
if [ $ACCOUNT = 1 ]; then
  [ $COMPOSE = 0 ] || usage_err "--account is host mode only: --compose runs no account"
  [ $NODE = 0 ] || usage_err "--check node sets fake logins on a terminal without an account: not with --account"
  [ $CLIENTS = 0 ] || usage_err "--check clients needs the unchanging quote of a terminal without an account: not with --account"
  [ $RESTART = 0 ] || usage_err "--check restart needs the unchanging quote of a terminal without an account (its repeated subscribe_ticks must bring no tick): not with --account"
elif [ -n "$SERVERS_DAT$STATE_DIR$SYMBOL$BUDGET_OPT" ]; then
  usage_err "--servers-dat, --state, --symbol and --live-budget need --account"
fi
# load_account_env: MT5_LOGIN/MT5_PASSWORD/MT5_SERVER from the environment; for
# any not set there, E2E_ENV (default .env) is linted, then sourced as
# scripts/session.sh does, and the environment keeps what it already set.
# Errors name variables and keys, never values.
load_account_env() {
  local v f=${E2E_ENV:-.env} missing="" kv keep=()
  for v in MT5_LOGIN MT5_PASSWORD MT5_SERVER; do [ -n "${!v:-}" ] || missing+=" $v"; done
  if [ -n "$missing" ] && [ -f "$f" ]; then
    bash scripts/envlint.sh "$f" >&2 || { echo "e2e: FAIL reason=env_unsafe: $f has a line the shell would run (key above); nothing ran" >&2; exit 11; }
    for v in MT5_LOGIN MT5_PASSWORD MT5_SERVER MT5_EXPECT_SERVER MT5_SERVERS_DAT GOBRIDGE_NODE LIVE_BUDGET; do
      [ -z "${!v:-}" ] || keep+=("$v=${!v}")
    done
    set -a
    # shellcheck disable=SC1090
    . "$f"
    set +a
    # shellcheck disable=SC2163 # kv is NAME=VALUE: export it, not a variable named kv
    for kv in ${keep[@]+"${keep[@]}"}; do export "$kv"; done
    missing=""
    for v in MT5_LOGIN MT5_PASSWORD MT5_SERVER; do [ -n "${!v:-}" ] || missing+=" $v"; done
  fi
  [ -z "$missing" ] || usage_err "--account needs$missing (set in the environment or in ${E2E_ENV:-.env})"
  [[ "$MT5_LOGIN" =~ ^[0-9]+$ ]] && [ "$((10#$MT5_LOGIN))" -gt 0 ] || usage_err "--account: MT5_LOGIN is not an account login (digits, not 0)"
  [ -z "${GOBRIDGE_NODE:-}" ] || [[ "$GOBRIDGE_NODE" =~ ^[A-Za-z0-9_-]+$ ]] || usage_err "--account: GOBRIDGE_NODE is not one subject token ([A-Za-z0-9_-])"
  # The canonical login (no leading zeros): the terminal, the probe and the masking use it.
  MT5_LOGIN=$((10#$MT5_LOGIN))
  export MT5_LOGIN MT5_PASSWORD MT5_SERVER
}
if [ $ACCOUNT = 1 ]; then
  case $- in *x*) usage_err "--account does not run under set -x: the trace would print MT5_PASSWORD" ;; esac
  load_account_env
  LIVE_BUDGET=${BUDGET_OPT:-${LIVE_BUDGET:-60}}
  [[ "$LIVE_BUDGET" =~ ^[1-9][0-9]*$ ]] || usage_err "--live-budget (LIVE_BUDGET): want whole seconds > 0"
  SYMBOL=${SYMBOL:-BTCUSD}
  [[ "$SYMBOL" =~ ^[A-Za-z0-9._#-]+$ ]] || usage_err "--symbol '$SYMBOL': not a symbol name"
  # The node the EA derives from the login (no leading zeros), or GOBRIDGE_NODE.
  LOGIN_NODE=$((10#$MT5_LOGIN))
  EXPECT_NODE=${GOBRIDGE_NODE:-$LOGIN_NODE}
  SERVERS_DAT=${SERVERS_DAT:-${MT5_SERVERS_DAT:-}}
  # From here on every line this script and its children print has the login
  # replaced by <login> (scripts/lib/live.sh mask_login).
  exec > >(mask_login_stream) 2> >(mask_login_stream >&2)
fi
PROBE=$((LARGE | CLIENTS | RESTART | NODE | RECONNECT | ACCOUNT))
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
[ $ACCOUNT = 0 ] || [ "$LIVE_BUDGET" -lt "$TIMEOUT" ] ||
  usage_err "--live-budget ${LIVE_BUDGET}s must be less than --timeout ${TIMEOUT}s: the wait would end before the live check"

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

# --account: goldrec-e2e.sh's preflight (scripts/lib/live.sh), before anything
# starts. Sets EXPECT_SERVER.
EXPECT_SERVER=""
if [ $ACCOUNT = 1 ]; then
  live_fail() { say "FAIL reason=$1: $3"; exit "$2"; }
  live_preflight_env --account
  case ",$TRANSPORTS," in *,direct,*) live_preflight_port "$PORT" ;; esac # direct: host networking on PORT
  live_preflight_broker
  say "account: login <login>, expected server $EXPECT_SERVER, node $EXPECT_NODE, symbol $SYMBOL, live budget ${LIVE_BUDGET}s"
fi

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
# The image must hold the local EA and entrypoint (an E2E_MQL5 tree is mounted over it).
if [ $ACCOUNT = 1 ] && [ $IMAGE_ONLY = 0 ] && [ -z "${E2E_MQL5:-}" ]; then live_preflight_image; fi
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
    nats_users_conf "$OUT/natsusers" "$USERS_CONF" "$NATS_NODES"
  fi
  if [ $ACCOUNT = 1 ] && [ $HAS_NATS = 1 ]; then
    # The EA's node follows the login: "default" while the terminal logs in,
    # then the login's (GOBRIDGE_NODE pins it). One user each, sharing the EA's
    # one password (InpNatsPass), so the node change does not fail auth. The
    # nodes go by environment: the login is in no argv.
    NATS_NODES="default $LOGIN_NODE"
    [ -z "${GOBRIDGE_NODE:-}" ] || NATS_NODES=$GOBRIDGE_NODE
    USERS_CONF="$OUT/users.conf"
    go build -o "$OUT/natsusers" ./tools/natsusers
    nats_users_conf "$OUT/natsusers" "$USERS_CONF" "$NATS_NODES"
  fi
elif [ $COMPOSE = 0 ]; then
  go build -o "$OUT/basic" ./examples/basic
else
  mapfile -t BA < <(build_args)
  DOCKER_BUILDKIT=1 docker build "${BA[@]}" -f examples/basic/Dockerfile -t "$APP_IMAGE" . >"$OUT/app-build.log" 2>&1 ||
    { say "FAIL: app image build failed"; tail -20 "$OUT/app-build.log"; exit 1; }
fi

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
  # -live reads the login from MT5_LOGIN (the environment), never from argv.
  if [ $ACCOUNT = 1 ]; then
    # -live-fresh 3: goldrec's --require-live floor (one copy of the cached quote is not a tick).
    APP_ARGS+=(-live -expect-server "$EXPECT_SERVER" -live-budget "${LIVE_BUDGET}s" -live-dir "$TOUT/live" -symbol "$SYMBOL" -live-fresh 3)
    [ "$1" = direct ] || [ -z "${GOBRIDGE_NODE:-}" ] || APP_ARGS+=(-expect-node "$GOBRIDGE_NODE")
  fi
}
# acct_args: the terminal's account (ACCT): names only (-e NAME takes the
# exported value), the servers.dat and the run's own state copy.
acct_args() {
  ACCT=()
  [ $ACCOUNT = 1 ] || return 0
  ACCT=(-e MT5_LOGIN -e MT5_PASSWORD -e MT5_SERVER)
  [ -z "${GOBRIDGE_NODE:-}" ] || ACCT+=(-e GOBRIDGE_NODE)
  if [ -n "$SERVERS_DAT" ]; then
    ACCT+=(-v "$(cd "$(dirname "$SERVERS_DAT")" && pwd)/$(basename "$SERVERS_DAT"):/gomql5/servers.dat:ro" -e MT5_SERVERS_DAT=/gomql5/servers.dat)
  fi
  [ -z "$STATE_DIR" ] || ACCT+=(-v "$TOUT/state:/gomql5-state" -e GOMQL5_STATE_DIR=/gomql5-state)
}
# journal_failure: login_failure (scripts/lib/live.sh) on the terminal's journal.
journal_failure() { scripts/mt5ctl.sh -c "$CONTAINER" logs terminal 5000 2>/dev/null | login_failure "${MT5_SERVER:-}" "${EXPECT_SERVER:-}"; }
running() { [ "$(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = "true" ]; }

# State of the transport being run; cleanup_one undoes what it names.
T="" TOUT="" CONTAINER="" NATS_C="" NET="" PROJECT="" ENVF="" APP_PID=""
CFILES=() APP=() APP_ARGS=() ACCT=() JOURNAL_HINT="" TITLE_AT="" TSTART=$SECONDS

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
    # The EA's Print output as text (the Toolbox screenshot below depends on the tab layout).
    scripts/mt5ctl.sh -c "$c" -o "$TOUT" logs experts 1000 >"$TOUT/experts.log" 2>&1 || true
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
  local t=$1 ws=$2 eap=$3 gop=$4 addr="" pub=127.0.0.1::4222 hp
  CONTAINER="$ID-$t-mt5"
  if [ "$t" = direct ]; then
    say "$t: Go app on 127.0.0.1:$PORT, terminal $CONTAINER (host network)"
    app_cmd "$t"
    [ $RECONNECT = 0 ] || say "$t: --check reconnect is for nats-* (direct: scripts/goldrec-e2e.sh --restart)"
    [ $((CLIENTS | RESTART | NODE)) = 0 ] || say "$t: --check clients, restart and node are for nats-*"
    acct_args
    # The app never needs the account password.
    # direct is opt-in on both sides: the app and the image default to nats.
    (unset MT5_PASSWORD; GOBRIDGE_TOKEN="$APP_TOKEN" exec "${APP[@]}" -transport direct -listen "127.0.0.1:$PORT" "${APP_ARGS[@]}") >"$TOUT/app.log" 2>&1 &
    APP_PID=$!
    docker run -d --name "$CONTAINER" --network host --shm-size 512m "${MQL5_MOUNT[@]}" ${ACCT[@]+"${ACCT[@]}"} \
      -e GOBRIDGE_TRANSPORT=direct -e GOBRIDGE_TOKEN="$TOKEN" -e GOBRIDGE_HOST=127.0.0.1 -e GOBRIDGE_PORT="$PORT" "$IMAGE" >/dev/null ||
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
  # '_'), all the EA's, by name only (scripts/lib/nats.sh). --account: a node
  # is the login, so the names go in a file and the login is in no argv either.
  local names=""
  [ $ACCOUNT = 0 ] || names="$TOUT/nats-ea-pass.names"
  nats_passvars "$NATS_NODES" "$names"
  nats_run "$NATS_C" "$NET" "$pub" "$USERS_CONF" "$NATS_NODES" "$eap" "$gop" || { START_ERR="docker run $NATS_C failed"; return 1; }
  nats_wait_ready "$NATS_C" 60 "$POLL" || { START_ERR=$NATS_ERR; return 1; }
  addr=$(nats_addr "$NATS_C")
  [ -n "$addr" ] || { START_ERR="no published port for $NATS_C 4222"; return 1; }
  say "$t: nats $NATS_C (app: nats://$addr), terminal $CONTAINER on $NET, EA WebSocket port $ws"
  app_cmd "$t"
  [ $RECONNECT = 0 ] || APP_ARGS+=(-disrupt "docker restart -t 10 $NATS_C")
  # The probe writes each login to stdin; the file is replaced whole (mv), so
  # the EA never reads half a login.
  [ $NODE = 0 ] || APP_ARGS+=(-set-login "docker exec -i $CONTAINER sh -c 'f=\"\$MT5_DIR/MQL5/Files/$E2E_LOGIN_FILE\"; mkdir -p \"\${f%/*}\" && cat >\"\$f.tmp\" && mv -f \"\$f.tmp\" \"\$f\"'")
  (unset MT5_PASSWORD; NATS_GO_USER=go NATS_GO_PASS=$gop exec "${APP[@]}" -transport nats -nats-url "nats://$addr" "${APP_ARGS[@]}") >"$TOUT/app.log" 2>&1 &
  APP_PID=$!
  local mount=("${MQL5_MOUNT[@]}")
  [ $NODE = 0 ] || mount=("${NODE_MOUNT[@]}")
  acct_args
  nats_terminal_env "$NATS_C" "$ws"
  NATS_EA_PASS=$eap docker run -d --name "$CONTAINER" --network "$NET" --shm-size 512m "${mount[@]}" ${ACCT[@]+"${ACCT[@]}"} \
    "${NATS_TERM_ENV[@]}" "$IMAGE" >/dev/null ||
    { START_ERR="docker run $CONTAINER failed"; return 1; }
}

start_compose() { # transport, ws port, EA password, Go password -> sets PROJECT, CONTAINER, NATS_C
  local t=$1 ws=$2 eap=$3 gop=$4
  PROJECT="$ID-$t" CONTAINER="$ID-$t-mt5-1"
  ENVF="$TOUT/compose.env" # removed by cleanup_one (holds the token and passwords)
  # docker-compose.yml is the NATS setup; docker-compose.direct.yml replaces
  # it for direct (each file asks only for its own secrets).
  (
    umask 077
    printf 'MT5_IMAGE=%s\nAPP_IMAGE=%s\n' "$IMAGE" "$APP_IMAGE"
    if [ "$t" = direct ]; then
      printf 'GOBRIDGE_TOKEN=%s\n' "$TOKEN"
    else
      printf 'NATS_EA_PASS=%s\nNATS_GO_PASS=%s\nNATS_WS_PORT=%s\n' "$eap" "$gop" "$ws"
    fi
  ) >"$ENVF"
  if [ "$t" = direct ]; then
    CFILES=(-f docker-compose.direct.yml)
  else
    CFILES=(-f docker-compose.yml)
    NATS_C="$ID-$t-nats-1"
  fi
  say "$t: compose project $PROJECT (${CFILES[*]})"
  docker compose -p "$PROJECT" "${CFILES[@]}" --env-file "$ENVF" up -d --no-build >"$TOUT/compose-up.log" 2>&1 ||
    { START_ERR="compose up: $(tail -3 "$TOUT/compose-up.log" | tr '\n' ' ')"; return 1; }
}

restarting_nats() { # app log -> 0 between the probe's disrupt lines
  grep -q '^reconnect: disrupt: ' <<<"$1" && ! grep -q '^reconnect: disrupt done$' <<<"$1"
}

wait_tick() { # -> RESULT=pass|fail|rejected|not_read_only, REASON
  local deadline=$((SECONDS + TIMEOUT)) alive fin log el done_re='^tick '
  # The probe exits after its last check.
  [ $PROBE = 0 ] || done_re='^probe: ok$'
  RESULT="" REASON=""
  while :; do
    # Liveness before the log: a log read after the app exited is complete.
    alive=1
    if [ -n "$APP_PID" ] && ! kill -0 "$APP_PID" 2>/dev/null; then alive=0; fi
    log=$(app_log || true)
    # --account: L3 and the read-only guard (scripts/lib/live.sh), from the
    # terminal itself, on every poll (and once more before the PASS, run_one):
    # a title without Read Only, whenever it shows, means the master password
    # logged in, and the run stops at once. The first hold counts only within
    # the live budget, measured after the read returns (a slow read is late).
    if [ $ACCOUNT = 1 ] && title_holds "$CONTAINER"; then
      el=$((SECONDS - TSTART))
      if ! title_read_only; then
        RESULT=not_read_only REASON="$READ_ONLY_LACK: $MAIN_TITLE; ${el}s since the terminal started"; return
      fi
      if [ -z "$TITLE_AT" ]; then
        if [ "$el" -gt "$LIVE_BUDGET" ]; then
          RESULT=fail REASON="no window title naming $EXPECT_SERVER as an account (L3, read-only guard) within the ${LIVE_BUDGET}s live budget; title: $MAIN_TITLE (first read holding it: ${el}s since the terminal started)"
          return
        fi
        TITLE_AT=$el
        say "$T: window title names $EXPECT_SERVER, Read Only (${TITLE_AT}s since the terminal started)"
      fi
    fi
    fin=0
    if grep -q "$done_re" <<<"$log"; then
      fin=1
      # PASS needs the read-only title too; until the live budget ends (below) the probe may be done first.
      if [ $ACCOUNT = 0 ] || [ -n "$TITLE_AT" ]; then RESULT=pass; return; fi
    fi
    if grep -q 'handshake rejected' <<<"$log"; then
      RESULT=fail REASON="Go server rejected the EA: $(grep -o 'handshake rejected[^"]*' <<<"$log" | head -1)"; return
    fi
    # --account: a login the broker rejects ends the run (D3: never sent again).
    # A fallback to another server is a hint until the probe decides.
    if [ $ACCOUNT = 1 ] && why=$(journal_failure); then
      case $why in
        *'fell back to'*) JOURNAL_HINT=$why ;;
        *) RESULT=rejected REASON=$why; return ;;
      esac
    fi
    if [ $alive = 0 ] && [ $fin = 0 ]; then RESULT=fail REASON="Go app exited: $(tail -1 <<<"$log")"; return; fi
    if docker logs "$CONTAINER" 2>&1 | grep -qE 'compilation failed|cannot resolve'; then
      RESULT=fail REASON="container: $(docker logs "$CONTAINER" 2>&1 | grep -E 'compilation failed|cannot resolve' | head -1)"; return
    fi
    running "$CONTAINER" || { RESULT=fail REASON="terminal container exited"; return; }
    # Down on purpose while the reconnect check restarts it.
    if [ -n "$NATS_C" ] && ! running "$NATS_C" && ! restarting_nats "$log"; then
      RESULT=fail REASON="nats server exited"; return
    fi
    # --account: a title that never holds within the live budget fails (the
    # probe's own verdict, when it gave one first, is the reason above).
    if [ $ACCOUNT = 1 ] && [ -z "$TITLE_AT" ] && [ $((SECONDS - TSTART)) -ge "$LIVE_BUDGET" ]; then
      RESULT=fail REASON="no window title naming $EXPECT_SERVER as an account (L3, read-only guard) within the ${LIVE_BUDGET}s live budget; title: ${MAIN_TITLE:-nothing readable}"
      return
    fi
    if [ $SECONDS -ge $deadline ]; then
      TIMED_OUT=1
      RESULT=fail REASON="no tick within ${TIMEOUT}s"
      [ $PROBE = 0 ] || REASON="probe not done within ${TIMEOUT}s (last: $(tail -1 <<<"$log"))"
      return
    fi
    sleep "$POLL"
  done
}

# check_live TRANSPORT LOG (--account): the probe's "live: ok" line must name
# the expected login (masked by the probe as <login>), the expected server
# and node (- on direct); else RESULT=fail with the mismatch.
check_live() {
  local line login server node wantnode=$EXPECT_NODE
  [ "$1" != direct ] || wantnode=-
  [ "$wantnode" != "$LOGIN_NODE" ] || wantnode="<login>"
  line=$(grep -m1 '^live: ok ' <<<"$2" || true)
  if [ -z "$line" ]; then RESULT=fail REASON="the probe passed without a live verdict (no 'live: ok' line)"; return; fi
  login=$(sed -n 's/^live: ok login=\([^ ]*\) .*/\1/p' <<<"$line")
  server=$(sed -n 's/^live: ok .* server="\([^"]*\)" node=.*/\1/p' <<<"$line")
  node=$(sed -n 's/^live: ok .* node=\([^ ]*\) .*/\1/p' <<<"$line")
  if [ "$login" != "<login>" ] && [ "$login" != "$MT5_LOGIN" ]; then
    RESULT=fail REASON="the live verdict names login '$login', not MT5_LOGIN"
  elif [ "$server" != "$EXPECT_SERVER" ]; then
    RESULT=fail REASON="the live verdict names server '$server', not the expected $EXPECT_SERVER"
  elif [ "$node" != "$wantnode" ] && ! { [ "$wantnode" = "<login>" ] && [ "$node" = "$LOGIN_NODE" ]; }; then
    RESULT=fail REASON="the live verdict names node '$node', want $wantnode"
  fi
}

# ea_diag: what the evidence says about an EA that never connected, for the
# ea_timeout reason: "; EA log: <the line naming where it connects> ... <its
# last line>" from TOUT/experts.log and "; nats server: <authentication error
# for a user>" from TOUT/nats.log; nothing for what is missing.
ea_diag() {
  local msgs first last auth
  msgs=$(tr -d '\r' <"$TOUT/experts.log" 2>/dev/null | awk -F'\t' 'NF >= 5 && $4 ~ /^GoBridge/ { m = $5; for (i = 6; i <= NF; i++) m = m "\t" $i; print m }' || true)
  if [ -n "$msgs" ]; then
    first=$(grep -m1 'will connect to' <<<"$msgs" || true)
    last=$(tail -1 <<<"$msgs")
    if [ -n "$first" ] && [ "$first" != "$last" ]; then printf '; EA log: %s ... %s' "$first" "$last"; else printf '; EA log: %s' "$last"; fi
  fi
  auth=$(grep -m1 -o 'authentication error - User "[^"]*"' "$TOUT/nats.log" 2>/dev/null || true)
  [ -z "$auth" ] || printf '; nats server: %s' "$auth"
}

run_one() { # transport -> appends to PASSED or FAILED; prints its PASS/FAIL line
  local t=$1 want="" ws eap="" gop="" log got conn node tick
  T=$t TOUT="$OUT/$t"
  mkdir -p "$TOUT"
  ws=$(nats_ws_port "$t")
  [ "$t" = direct ] || want=$t
  [ -z "$want" ] || { eap=$(nats_randhex); gop=$(nats_randhex); }
  JOURNAL_HINT="" TITLE_AT="" MAIN_TITLE="" TIMED_OUT=0
  [ -z "$STATE_DIR" ] || seed_state "$TOUT/state"
  START_ERR=""
  if [ $COMPOSE = 0 ]; then start_host "$t" "$ws" "$eap" "$gop" || true; else start_compose "$t" "$ws" "$eap" "$gop" || true; fi
  if [ -n "$START_ERR" ]; then
    RESULT=fail REASON=$START_ERR
  else
    TSTART=$SECONDS # the terminal's start (start_* runs it last): the title's live budget counts from here
    wait_tick
  fi
  log=$(app_log || true)
  printf '%s\n' "$log" >"$TOUT/app.log.final"
  # --account: a rejection the journal shows only now still ends the run (the login is not sent again).
  if [ $ACCOUNT = 1 ] && [ "$RESULT" != pass ] && [ "$RESULT" != rejected ] && [ "$RESULT" != not_read_only ] && why=$(journal_failure); then
    case $why in
      *'fell back to'*) [ -n "$JOURNAL_HINT" ] || JOURNAL_HINT=$why ;;
      *) RESULT=rejected REASON=$why ;;
    esac
  fi
  [ -z "$CONTAINER" ] || collect
  # Timed out before the EA ever said hello: ea_timeout (goldrec-e2e.sh's name;
  # the exit status stays 1), with what the EA and the nats server logged.
  if [ "$RESULT" = fail ] && [ "$TIMED_OUT" = 1 ] && ! grep -q ' connected: login=' <<<"$log"; then
    REASON="reason=ea_timeout: the EA never connected within ${TIMEOUT}s$(ea_diag)"
  fi
  [ "$RESULT" != pass ] || [ $ACCOUNT = 0 ] || check_live "$t" "$log"
  if [ "$RESULT" = pass ] && [ -n "$want" ]; then
    got=$(grep -m1 -o ' NATS node=.* transport=[a-z-]*' <<<"$log" | sed 's/.*transport=//' || true)
    [ "$got" = "$want" ] || RESULT=fail REASON="EA connected via '${got:-?}', want '$want'"
    if [ "$RESULT" = pass ] && [ $RECONNECT = 1 ]; then
      got=$(grep -m1 -o '^reconnect: ok .* transport=[a-z-]*' <<<"$log" | sed 's/.*transport=//' || true)
      [ "$got" = "$want" ] || RESULT=fail REASON="EA reconnected via '${got:-?}', want '$want'"
    fi
  fi
  # --account: the read-only guard once more, as the last check before the PASS
  # (the container still runs): the title may have changed since wait_tick read it.
  if [ "$RESULT" = pass ] && [ $ACCOUNT = 1 ]; then
    if ! title_holds "$CONTAINER"; then
      RESULT=fail REASON="at PASS the window title no longer names $EXPECT_SERVER as an account (L3, read-only guard); title: ${MAIN_TITLE:-nothing readable}"
    elif ! title_read_only; then
      RESULT=not_read_only REASON="$READ_ONLY_LACK: $MAIN_TITLE; at PASS, $((SECONDS - TSTART))s since the terminal started"
    fi
  fi
  cleanup_one
  if [ "$RESULT" = rejected ]; then
    say "FAIL $t: reason=auth_rejected: $REASON"
    say "      evidence: $TOUT (container.log, app.log.final, terminal.log, experts.log, screen.png, experts-log.png)"
    say "stopped: the broker rejected the login; no other transport is started and nothing is retried with these credentials"
    exit 23
  fi
  if [ "$RESULT" = not_read_only ]; then
    say "FAIL $t: reason=not_read_only: $REASON"
    say "      evidence: $TOUT (container.log, app.log.final, terminal.log, experts.log, screen.png, experts-log.png)"
    say "stopped: the terminal is logged in without Read Only (not the investor password); no other transport is started and nothing is retried with these credentials"
    exit 31
  fi
  if [ "$RESULT" != pass ] && [ -n "$JOURNAL_HINT" ]; then
    say "FAIL $t: reason=fallback_server: $JOURNAL_HINT ($REASON)"
    say "      evidence: $TOUT (container.log, app.log.final, terminal.log, experts.log, screen.png, experts-log.png)"
    say "stopped: the terminal sent the login to another server; no other transport is started"
    exit 22
  fi
  if [ "$RESULT" = pass ] && [ $ACCOUNT = 1 ]; then
    say "PASS $t (account <login> on $EXPECT_SERVER): $(grep -m1 '^live: ok ' <<<"$log")"
    while IFS= read -r l; do say "      $l"; done < <(grep -E '^(large|reconnect): ok ' <<<"$log" || true)
    [ -z "$STATE_DIR" ] || [ $KEEP = 1 ] || promote_state "$TOUT/state"
    PASSED+=("$t")
  elif [ "$RESULT" = pass ]; then
    conn=$(grep -m1 'connected:' <<<"$log" | sed 's/^[0-9/: ]*//' || true)
    node=$(grep -m1 ' NATS node=' <<<"$log" | sed 's/^.* NATS //' || true)
    tick=$(grep -m1 '^tick ' <<<"$log" || true)
    say "PASS $t: $conn${node:+ [$node]}; $tick"
    while IFS= read -r l; do say "      $l"; done < <(grep -E '^(large|clients|restart|node|reconnect): ok ' <<<"$log" || true)
    PASSED+=("$t")
  else
    say "FAIL $t: $REASON"
    say "      evidence: $TOUT (container.log, app.log.final, terminal.log, experts.log, screen.png, experts-log.png)"
    FAILED+=("$t")
    # A failure the journal did not name is not a licence to send the login again on another transport.
    if [ $ACCOUNT = 1 ]; then
      say "stopped: --account starts no further transport after a failure (the login is not sent again)"
      exit 1
    fi
  fi
}

PASSED=() FAILED=()
for t in "${TLIST[@]}"; do run_one "$t"; done
if [ ${#TLIST[@]} -gt 1 ]; then
  say "summary: passed: ${PASSED[*]:-none}; failed: ${FAILED[*]:-none}"
fi
[ ${#FAILED[@]} -eq 0 ]
