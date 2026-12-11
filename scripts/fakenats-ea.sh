#!/bin/bash
# fakenats-ea.sh - the real, compiled GoBridge EA (InpTransport=nats) against
# a scripted fake NATS server (tools/fakenats). Both run in containers on a
# private docker network. The fake server plays fault and lifecycle scenarios
# (see tools/fakenats/main.go) and checks what the EA puts on the wire. Then
# `fakenats checklog` reads the EA's Experts log (MQL5/Logs) and checks the
# EA's own account of each scenario. Every check prints an "ok" or "FAIL" line.
#
# Usage: scripts/fakenats-ea.sh [options]
#   --only a,c       scenarios to run (default: all but w, n and v, in the order
#                    g,c,b,a,e,d,f,h,i,j,k,y,z)
#   --ws-port N      NATS_WS_PORT for the terminal (default 8080; 0 = TCP only,
#                    for scenario w)
#   --node VALUE     GOBRIDGE_NODE for the terminal (default t3). An empty value
#                    leaves it unset, so the EA picks its own node ('default'
#                    without a login; scenario n). An invalid one is for v.
#   --heartbeat-ms N InpHeartbeatMs for the terminal (GOBRIDGE_HEARTBEAT_MS;
#                    default 2000). Outside [100, 600000] it is for v alone: the
#                    EA refuses it at init, and v then checks that refusal, not
#                    the node (--only v --heartbeat-ms 600001).
#   --mql5 DIR       EA sources, bind-mounted on /opt/gobridge/mql5 and compiled
#                    by the container's MetaEditor at start (default: this
#                    checkout's mql5/, so the image's own copy never matters).
#                    The checkout's docker/mt5/lib.sh (UI coordinates) is
#                    bind-mounted over the image's copy the same way.
#   --image TAG      terminal image (default $E2E_IMAGE, else gomql5/mt5:local).
#                    It is built (scripts/e2e.sh --build --image-only) when it is
#                    missing or its entrypoint predates GOBRIDGE_TRANSPORT=nats
#   --build          build the image even if it looks current
#   --id ID          prefix of the network and container names (default t3-<time>)
#   --out DIR        evidence directory (default e2e-out/fakenats-<time>)
#   --timeout S      seconds to wait for the EA's first connection (default 600)
#   --gap DUR        the fake server's -gap, the pause after each trickled byte
#                    in scenario a (Go duration, default 30ms; fakenats rejects
#                    one that does not fit the EA's deadlines)
#   --keep           leave the containers and the network in place
#
# Scenarios y and z ask this script to act on the terminal: the fake server
# prints "fakenats: TRIGGER reinit|stop <n>", the script re-initialises the EA
# (switches its chart between M5 and M1, ui_ea_chart_timeframe in
# docker/mt5/lib.sh, under the UI lock) or stops the container, and answers
# with <out>/trigger-<n>.done.
#
# Exit 0 = every scenario and every log check passed; 1 = a check failed or the
# run broke (reason printed); 2 = bad usage. Evidence: fakenats.log (server
# output), events.log (every operation per connection), results.json,
# container.log (includes MetaEditor's "Result:" line), mql5-logs/, logcheck.log.
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$(pwd)

GAP="" ONLY="" MQL5="$ROOT/mql5" IMAGE=${E2E_IMAGE:-gomql5/mt5:local} BUILD=0 KEEP=0 TIMEOUT=600 OUT="" ID=""
WS_PORT=8080 NODE=t3 HEARTBEAT_MS=""
while [ $# -gt 0 ]; do
  case $1 in
    --only) ONLY=$2; shift ;;
    --mql5) MQL5=$2; shift ;;
    --image) IMAGE=$2; shift ;;
    --build) BUILD=1 ;;
    --id) ID=$2; shift ;;
    --out) OUT=$2; shift ;;
    --timeout) TIMEOUT=$2; shift ;;
    --gap) GAP=$2; shift ;;
    --ws-port) WS_PORT=$2; shift ;;
    --node) NODE=$2; shift ;;
    --heartbeat-ms) HEARTBEAT_MS=$2; shift ;;
    --keep) KEEP=1 ;;
    -h | --help) sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
    *) echo "fakenats-ea: unknown option $1" >&2; exit 2 ;;
  esac
  shift
done
TS=$(date +%Y%m%d-%H%M%S)
ID=${ID:-t3-$TS}
[[ "$ID" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ ]] || { echo "fakenats-ea: bad --id '$ID'" >&2; exit 2; }
[ -f "$MQL5/Experts/GoBridge/GoBridge.mq5" ] || { echo "fakenats-ea: no Experts/GoBridge/GoBridge.mq5 under --mql5 $MQL5" >&2; exit 2; }
MQL5=$(cd "$MQL5" && pwd)
OUT="${OUT:-e2e-out/fakenats-$TS}"
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
NET=$ID-net FAKE=$ID-fake MT5=$ID-mt5
[[ "$WS_PORT" =~ ^[0-9]+$ ]] || { echo "fakenats-ea: bad --ws-port '$WS_PORT'" >&2; exit 2; }
[[ "$TIMEOUT" =~ ^[0-9]+$ ]] || { echo "fakenats-ea: bad --timeout '$TIMEOUT'" >&2; exit 2; }
[[ "$HEARTBEAT_MS" =~ ^(-?[0-9]+)?$ ]] || { echo "fakenats-ea: bad --heartbeat-ms '$HEARTBEAT_MS'" >&2; exit 2; }
# The node the fake server expects: the EA's own choice when GOBRIDGE_NODE is
# unset (no login in this container).
FAKE_NODE=${NODE:-default}
node_env=()
[ -n "$NODE" ] && node_env=(-e "GOBRIDGE_NODE=$NODE")
hb_env=()
[ -n "$HEARTBEAT_MS" ] && hb_env=(-e "GOBRIDGE_HEARTBEAT_MS=$HEARTBEAT_MS")
# A throwaway password: CONNECT must carry it, nothing else uses it.
PASS=t3-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')

say() { echo "[fakenats-ea] $*"; }

# --- fake server binary (static: it runs inside the terminal image) -------------
# Built first: `fakenats run -check` validates --only, --gap and --timeout with
# the same flags the container gets, before any docker call.
say "building tools/fakenats"
CGO_ENABLED=0 go build -o "$OUT/fakenats" ./tools/fakenats || { say "FAIL: go build ./tools/fakenats"; exit 1; }
FAKE_ARGS=(run -out /out -node "$FAKE_NODE" -user ea -first "${TIMEOUT}s" ${ONLY:+-only "$ONLY"} ${GAP:+-gap "$GAP"})
[ -n "$HEARTBEAT_MS" ] && FAKE_ARGS+=(-v-heartbeat-ms "$HEARTBEAT_MS")
rc=0
"$OUT/fakenats" "${FAKE_ARGS[@]}" -check || rc=$?
if [ $rc != 0 ]; then
  rm -f "$OUT/fakenats"
  [ $rc = 2 ] && { echo "fakenats-ea: bad usage (see the fakenats line above)" >&2; exit 2; }
  say "FAIL: fakenats run -check exited $rc"
  exit 1
fi

# --- image ---------------------------------------------------------------------
image_current() {
  docker image inspect "$IMAGE" >/dev/null 2>&1 &&
    docker run --rm --entrypoint grep "$IMAGE" -q GOBRIDGE_TRANSPORT /usr/local/bin/entrypoint.sh
}
if [ $BUILD = 1 ] || ! image_current; then
  say "building $IMAGE (missing, predates the NATS transport, or --build)"
  E2E_IMAGE=$IMAGE scripts/e2e.sh --build --image-only --out "$OUT/image" ||
    { say "FAIL: image build (log: $OUT/image/build.log)"; exit 1; }
  image_current || { say "FAIL: $IMAGE still has no GOBRIDGE_TRANSPORT support"; exit 1; }
fi

cleanup() {
  [ -n "${FOLLOW:-}" ] && kill "$FOLLOW" 2>/dev/null || true
  if [ $KEEP = 1 ]; then
    say "--keep: left $FAKE, $MT5 and $NET running (scripts/mt5ctl.sh -c $MT5 status)"
    return
  fi
  docker rm -f "$FAKE" "$MT5" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
trap cleanup EXIT

docker network create "$NET" >/dev/null
docker run -d --name "$FAKE" --network "$NET" --user "$(id -u):$(id -g)" \
  -v "$OUT:/out" -e FAKENATS_PASS="$PASS" --entrypoint /out/fakenats "$IMAGE" "${FAKE_ARGS[@]}" >/dev/null
docker logs -f "$FAKE" 2>&1 | tee "$OUT/fakenats.log" &
FOLLOW=$!
docker run -d --name "$MT5" --network "$NET" --shm-size 512m \
  -v "$MQL5:/opt/gobridge/mql5:ro" -v "$ROOT/docker/mt5/lib.sh:/usr/local/lib/gomql5/lib.sh:ro" \
  -e GOBRIDGE_TRANSPORT=nats -e NATS_HOST="$FAKE" -e NATS_WS_PORT="$WS_PORT" -e NATS_EA_USER=ea -e NATS_EA_PASS="$PASS" \
  "${node_env[@]}" "${hb_env[@]}" "$IMAGE" >/dev/null
say "terminal $MT5 (EA sources $MQL5), fake server $FAKE, network $NET"

# --- triggers ------------------------------------------------------------------
# The fake server asks for an action with "fakenats: TRIGGER <action> <n>" and
# waits for <out>/trigger-<n>.done ("rc=<status>"). reinit switches the EA's
# chart to M5, the next one back to M1 (a timeframe change re-initialises the
# EA in place: OnDeinit, OnInit); stop is the docker stop that ends a run,
# done while the fake still listens.
TRIGGERED=0 STOPPING=0 STOP_PID="" TF=M1
handle_triggers() {
  local action n rc
  while read -r _ _ action n; do
    [[ "$n" =~ ^[0-9]+$ ]] && [ "$n" -gt "$TRIGGERED" ] || continue
    TRIGGERED=$n
    case $action in
      reinit)
        if [ $TF = M1 ]; then TF=M5; else TF=M1; fi
        say "trigger $n: re-initialising the EA (its chart to $TF)"
        rc=0
        docker exec "$MT5" bash -c 'source /usr/local/lib/gomql5/lib.sh; ui_lock 120 && ui_ea_chart_timeframe "$1"' _ "$TF" || rc=$?
        printf 'rc=%s\n' "$rc" >"$OUT/trigger-$n.done"
        ;;
      stop)
        say "trigger $n: stopping the terminal"
        STOPPING=1
        (
          rc=0
          docker stop -t 60 "$MT5" >/dev/null || rc=$?
          printf 'rc=%s\n' "$rc" >"$OUT/trigger-$n.done"
        ) &
        STOP_PID=$!
        ;;
      *) printf 'rc=unknown-action\n' >"$OUT/trigger-$n.done" ;;
    esac
  done < <(docker logs "$FAKE" 2>/dev/null | grep '^fakenats: TRIGGER ' || true)
}

# --- wait for the fake server to finish ----------------------------------------
# Its own deadlines bound every step; this loop only stops early when the
# terminal cannot run the EA at all. Triggers are answered within half a
# second; the other checks run every 2 s.
reason=""
compiled=0
deadline=$((SECONDS + TIMEOUT + 1800))
tick=0
while [ "$(docker inspect -f '{{.State.Running}}' "$FAKE" 2>/dev/null)" = "true" ]; do
  handle_triggers
  tick=$((tick + 1))
  if [ $((tick % 4)) != 0 ]; then
    sleep 0.5
    continue
  fi
  if [ $compiled = 0 ] && docker logs "$MT5" 2>&1 | grep -q 'Result:'; then
    compiled=1
    say "MetaEditor: $(docker logs "$MT5" 2>&1 | grep -m1 'Result:')"
  fi
  if docker logs "$MT5" 2>&1 | grep -qE 'compilation failed|cannot resolve'; then
    reason="terminal container: $(docker logs "$MT5" 2>&1 | grep -E 'compilation failed|cannot resolve' | head -1)"; break
  fi
  if [ $STOPPING = 0 ] && [ "$(docker inspect -f '{{.State.Running}}' "$MT5" 2>/dev/null)" != "true" ]; then
    reason="terminal container exited"; break
  fi
  [ $SECONDS -lt $deadline ] || { reason="fake server still running after $((TIMEOUT + 1800))s"; break; }
  sleep 0.5
done
[ -n "$STOP_PID" ] && wait "$STOP_PID" 2>/dev/null || true
fake_rc=$(docker inspect -f '{{.State.ExitCode}}' "$FAKE" 2>/dev/null || echo 1)
[ -n "$reason" ] && fake_rc=1
kill "$FOLLOW" 2>/dev/null || true
FOLLOW=""

# --- evidence and the EA log check -----------------------------------------------
# The terminal writes the Experts log lazily; a clean stop (the entrypoint
# closes the main window) flushes it. docker cp works on the stopped container.
if [ $KEEP = 0 ]; then
  docker stop -t 60 "$MT5" >/dev/null 2>&1 || true
fi
docker logs "$MT5" >"$OUT/container.log" 2>&1 || true
docker logs "$FAKE" >"$OUT/fakenats.log" 2>&1 || true
grep -E 'Result:|error|warning' "$OUT/container.log" | grep -v ': information:' | head -20 | sed 's/^/[fakenats-ea] compile: /' || true
rm -rf "$OUT/mql5-logs"
log_rc=1
# Wine keeps the folder name the terminal created: MQL5/logs (lower case).
if docker cp "$MT5:/opt/wine/drive_c/Program Files/MetaTrader 5/MQL5/logs" "$OUT/mql5-logs" >/dev/null 2>&1 &&
  compgen -G "$OUT/mql5-logs/*.log" >/dev/null && [ -s "$OUT/results.json" ]; then
  set +e
  "$OUT/fakenats" checklog -results "$OUT/results.json" "$OUT"/mql5-logs/*.log | tee "$OUT/logcheck.log"
  log_rc=${PIPESTATUS[0]}
  set -e
else
  say "FAIL log: no Experts log or no results.json to check"
fi
if [ $KEEP = 0 ]; then
  rm -f "$OUT/fakenats"
fi

if [ -n "$reason" ]; then
  say "FAIL: $reason (evidence: $OUT)"
  exit 1
fi
if [ "$fake_rc" = 0 ] && [ "$log_rc" = 0 ]; then
  say "PASS: $(grep -c '^ok ' "$OUT/fakenats.log") server checks and $(grep -c '^ok ' "$OUT/logcheck.log") log checks ok (evidence: $OUT)"
  exit 0
fi
say "FAIL: server rc=$fake_rc, log check rc=$log_rc (evidence: $OUT)"
# fakenats exits 2 on bad usage; -check above should have caught it first.
[ "$fake_rc" = 2 ] && exit 2
exit 1
