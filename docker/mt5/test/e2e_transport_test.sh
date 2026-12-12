#!/bin/bash
# Tests scripts/e2e.sh --transport (direct, nats-ws, nats-tcp, comma lists),
# --id and --compose without a terminal: a fake `docker` and a fake `go` on
# PATH record every call. The fake terminal (docker run of the mt5 image)
# decides the EA's transport the way the real EA does (GOBRIDGE_TRANSPORT, else
# the entrypoint's default; nats: NATS_WS_PORT = the websocket port
# docker/nats/nats.conf opens -> nats-ws, any other port -> nats-tcp) and hands
# it to the fake Go app through a FIFO, which then prints the hello, the NATS
# line and a tick like examples/basic. The fake app and probe take -transport,
# else the default of examples/basic / tools/e2eprobe, and exit 1 (no tick)
# when that is not the EA's transport, as the real ones never meet that EA.
# Fake compose reads the -f files: GOBRIDGE_TRANSPORT, the NATS_WS_PORT default
# and the app's -transport; a mismatch leaves the terminal stopped.
# The fake daemon knows which containers exist (docker logs/inspect/port of
# anything else fail, as for real) and only answers `docker port` for a port
# published with -p 127.0.0.1::4222. Failure modes:
#   FAKE_FORCE_TRANSPORT=T  the EA reports T (none: an empty transport)
#   FAKE_HANG=T / FAKE_EXIT=T  the app, once the EA reports T, never ticks / exits 1
#   FAKE_DEAD="names"       docker inspect reports these containers stopped
#   FAKE_NATS_READY_AFTER=N the nats log says "Server is ready" from the N+1th read
#   FAKE_NO_EA=T            the EA (reporting T) never reaches the app: no hello, no tick
#   FAKE_NATS_AUTH_ERR=1    the nats log has an authentication error for ea-default
#   FAKE_EXPERTS_LOG=TEXT   the terminal's MQL5 log (mt5ctl.sh logs experts)
# --check large/clients/restart/node/reconnect build tools/e2eprobe; its fake
# prints the probe's lines; for node it runs the -set-login command with the
# logins 424242 and 0 (the fake `docker exec -i` runs it here with MT5_DIR set
# to a scratch dir and records the files it leaves in MQL5/Files); for
# reconnect it runs the -disrupt command (the fake `docker restart` reports
# the container stopped until e2e.sh has looked at it once):
#   FAKE_PROBE_FAIL=C       the probe fails check C
#   FAKE_RECONNECT_TRANSPORT=T  the EA's new session reports transport T
# Run: bash docker/mt5/test/e2e_transport_test.sh
set -u
source "$(dirname "$0")/exectmp.sh"  # noexec /tmp: run stubs from an exec-capable TMPDIR
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"

cat >"$tmp/bin/go" <<'FAKE'
#!/bin/bash
# go build -o OUT ./examples/basic -> a fake app at OUT; ./tools/e2eprobe -> a fake probe;
# ./tools/natsusers -> a fake that records its arguments and writes "# fake users: NODES" to -o
[ "$1" = build ] && [ "$2" = -o ] || exit 1
echo "go $*" >>"$FAKE_DIR/calls"
if [ "$4" = ./tools/natsusers ]; then
cat >"$3" <<'USERS'
#!/bin/bash
# The nodes come by environment (NATS_EA_NODES): a node can be the login.
echo "natsusers $* NATS_EA_NODES=${NATS_EA_NODES:-}" >>"$FAKE_DIR/calls"
[ "$1" = -o ] && [ $# = 2 ] && [ -n "${NATS_EA_NODES:-}" ] || exit 2
echo "# fake users: $NATS_EA_NODES" >"$2"
USERS
chmod +x "$3"
exit 0
fi
if [ "$4" = ./tools/e2eprobe ]; then
cat >"$3" <<'PROBE'
#!/bin/bash
echo "probe $* NATS_GO_USER=${NATS_GO_USER:-} NATS_GO_PASS=${NATS_GO_PASS:-} GOBRIDGE_TOKEN=${GOBRIDGE_TOKEN:-}" >>"$FAKE_DIR/calls"
checks="" disrupt="" setlogin=""
at=$(sed -n 's/.*fs.String("transport", "\([a-z]*\)".*/\1/p' "$ROOT/tools/e2eprobe/main.go")
while [ $# -gt 0 ]; do
  case $1 in -checks) checks=$2; shift ;; -disrupt) disrupt=$2; shift ;; -set-login) setlogin=$2; shift ;; -transport) at=$2; shift ;; esac
  shift
done
IFS= read -r ea <"$FAKE_DIR/feed"
case $ea in direct) [ "$at" = direct ] ;; *) [ "$at" = nats ] ;; esac ||
  { echo "probe: FAIL fake probe on -transport $at never meets the EA ($ea)"; exit 1; }
echo "2026/12/10 10:00:01 EA 0.1.0 connected: login=0 server=\"Fake\" build=1"
[ "$ea" = direct ] || echo "2026/12/10 10:00:01 NATS node=default session=s1 transport=$ea"
echo "tick EURUSD 10:00:02.000 bid=1.1 ask=1.2"
if [ -n "${FAKE_HANG:-}" ] && [ "$ea" = "$FAKE_HANG" ]; then read -r _ <"$FAKE_DIR/never"; fi
IFS=, read -ra cl <<<"$checks"
for c in "${cl[@]}"; do
  if [ "${FAKE_PROBE_FAIL:-}" = "$c" ]; then echo "probe: FAIL $c: fake $c failure"; exit 1; fi
  case $c in
    large) echo "large: ok EURUSD M1 count=100000: 100000 bars, 5164058 bytes in 0.50s (attempt 1); ping ok" ;;
    clients) echo "clients: ok second client on node=default session=s1; fake" ;;
    restart) echo "restart: ok node=default session s1 found again; fake" ;;
    node)
      for l in 424242 0; do
        printf '%s\n' "$l" | sh -c "$setlogin" || { echo "probe: FAIL node: set login $l failed"; exit 1; }
        echo "node: ok login $l: fake"
      done ;;
    reconnect)
      echo "reconnect: disrupt: $disrupt"
      sh -c "$disrupt" || { echo "probe: FAIL reconnect: disrupt failed"; exit 1; }
      echo "reconnect: disrupt done"
      echo "reconnect: tick EURUSD 10:00:09.000 bid=1.1 ask=1.2"
      echo "reconnect: ok node=default session s1 -> s2 transport=${FAKE_RECONNECT_TRANSPORT:-$ea}; old terminal: mt5: terminal connection closed; no tick in 3 hellos before subscribe_ticks" ;;
  esac
done
echo "probe: ok"
PROBE
chmod +x "$3"
exit 0
fi
cat >"$3" <<'APP'
#!/bin/bash
echo "app $* NATS_GO_USER=${NATS_GO_USER:-} NATS_GO_PASS=${NATS_GO_PASS:-} GOBRIDGE_TOKEN=${GOBRIDGE_TOKEN:-}" >>"$FAKE_DIR/calls"
at=$(sed -n 's/.*"transport", "\([a-z]*\)".*/\1/p' "$ROOT/examples/basic/main.go")
for ((i = 1; i < $#; i++)); do [ "${!i}" != -transport ] || { j=$((i + 1)); at=${!j}; }; done
echo "2026/12/10 10:00:00 waiting"
IFS= read -r ea <"$FAKE_DIR/feed" # blocks until the fake terminal starts
case $ea in direct) [ "$at" = direct ] ;; *) [ "$at" = nats ] ;; esac ||
  { echo "2026/12/10 10:00:01 fake app on -transport $at never meets the EA ($ea)"; exit 1; }
# Nobody writes "never": the EA never arrives until e2e.sh kills the app.
if [ -n "${FAKE_NO_EA:-}" ] && [ "$ea" = "$FAKE_NO_EA" ]; then read -r _ <"$FAKE_DIR/never"; fi
echo "2026/12/10 10:00:01 EA 0.1.0 connected: login=0 server=\"Fake\" build=1"
[ "$ea" = direct ] || echo "2026/12/10 10:00:01 NATS node=default session=s1 transport=$ea"
if [ -n "${FAKE_EXIT:-}" ] && [ "$ea" = "$FAKE_EXIT" ]; then echo "2026/12/10 10:00:01 fake app error"; exit 1; fi
# Nobody writes "never": blocks until e2e.sh kills the app.
if [ -n "${FAKE_HANG:-}" ] && [ "$ea" = "$FAKE_HANG" ]; then read -r _ <"$FAKE_DIR/never"; fi
echo "tick EURUSD 10:00:02.000 bid=1.1 ask=1.2"
APP
chmod +x "$3"
FAKE

cat >"$tmp/bin/docker" <<'FAKE'
#!/bin/bash
calls=$FAKE_DIR/calls live=$FAKE_DIR/live
# The port nats.conf's websocket block opens; the EA's WebSocket works only there.
wsopen=$(sed -n '/^websocket {/,/^}/s/^ *port: *//p' "$ROOT/docker/nats/nats.conf")
# The image's transport when GOBRIDGE_TRANSPORT is not set.
epdef=$(sed -n 's/^GOBRIDGE_TRANSPORT="\${GOBRIDGE_TRANSPORT:-\([a-z]*\)}"$/\1/p' "$ROOT/docker/mt5/entrypoint.sh")
ea_transport() { # GOBRIDGE_TRANSPORT NATS_WS_PORT -> what the EA would report
  if [ "${FAKE_FORCE_TRANSPORT:-}" = none ]; then echo ""
  elif [ -n "${FAKE_FORCE_TRANSPORT:-}" ]; then echo "$FAKE_FORCE_TRANSPORT"
  elif [ "${1:-$epdef}" != nats ]; then echo direct
  elif [ -n "$wsopen" ] && [ "$2" = "$wsopen" ]; then echo nats-ws
  else echo nats-tcp; fi
}
exists() { grep -qxF -- "$1" "$live" 2>/dev/null; }
nosuch() { echo "Error response from daemon: No such container: $1" >&2; exit 1; }
case $1 in
  run)
    shift
    name="" net="" envs="" img="" gt="" ws="" pub=""
    while [ $# -gt 0 ]; do
      case $1 in
        -d) ;;
        --name) name=$2; shift ;;
        --network) net=$2; shift ;;
        -p) pub=$2; shift ;;
        --shm-size) shift ;;
        -v) echo "vol name=$name $2" >>"$calls"; shift ;;
        -e)
          kv=$2; shift
          case $kv in *=*) ;; *) kv="$kv=${!kv:-}" ;; esac # -e VAR takes the caller's value
          envs="$envs $kv"
          case $kv in GOBRIDGE_TRANSPORT=*) gt=${kv#*=} ;; NATS_WS_PORT=*) ws=${kv#*=} ;; esac ;;
        *) img=$1; shift; break ;;
      esac
      shift
    done
    echo "run name=$name net=$net image=$img env:$envs args:$*" >>"$calls"
    echo "$name" >>"$live"
    printf '%s\n' "$pub" >"$FAKE_DIR/pub-$name"
    if [ "$img" = "$E2E_IMAGE" ]; then
      ea=$(ea_transport "$gt" "$ws")
      timeout 10 bash -c 'echo "$1" >"$2"' _ "$ea" "$FAKE_DIR/feed" || exit 1
    fi
    echo "cid-$name" ;;
  logs)
    exists "$2" || nosuch "$2"
    echo "logs $2" >>"$calls"
    case $2 in
      *-nats | *-nats-1)
        n=$(($(cat "$FAKE_DIR/reads-$2" 2>/dev/null || echo 0) + 1))
        echo "$n" >"$FAKE_DIR/reads-$2"
        echo "[1] Starting nats-server"
        [ "$n" -le "${FAKE_NATS_READY_AFTER:-0}" ] || echo "[1] Server is ready"
        [ -z "${FAKE_NATS_AUTH_ERR:-}" ] || {
          echo '[1] 2026/12/10 10:00:03.000000 [ERR] 172.30.0.3:49272 - wid:6 - authentication error - User "ea-default"'
          echo '[1] 2026/12/10 10:00:03.000001 [ERR] 172.30.0.3:49272 - wid:6 - read error: authentication error'; } ;;
      *) echo "fake terminal" ;;
    esac ;;
  port) # port NAME 4222/tcp: only what run -p published (random or fixed host port)
    exists "$2" || nosuch "$2"
    pub=$(cat "$FAKE_DIR/pub-$2" 2>/dev/null)
    [ "$3" = 4222/tcp ] || { echo "Error: No public port '$3' published for $2" >&2; exit 1; }
    case $pub in
      127.0.0.1::4222) echo "127.0.0.1:49222" ;;
      127.0.0.1:[0-9]*:4222) p=${pub#127.0.0.1:}; echo "127.0.0.1:${p%:4222}" ;;
      *) echo "Error: No public port '$3' published for $2" >&2; exit 1 ;;
    esac ;;
  inspect) # inspect -f '{{.State.Running}}' NAME
    exists "$4" || nosuch "$4"
    echo "inspect $4" >>"$calls"
    if [ -p "$FAKE_DIR/down-$4" ]; then # being restarted: wake the restart
      echo false; timeout 10 bash -c 'echo seen >"$1"' _ "$FAKE_DIR/down-$4"; exit 0
    fi
    case " ${FAKE_DEAD:-} $(cat "$FAKE_DIR/dead" 2>/dev/null) " in *" $4 "*) echo false ;; *) echo true ;; esac ;;
  restart) # restart -t N NAME: stopped until e2e.sh has inspected it once
    n=${!#}
    exists "$n" || nosuch "$n"
    echo "$*" >>"$calls"
    mkfifo "$FAKE_DIR/down-$n"
    timeout 30 bash -c 'read -r _ <"$1"' _ "$FAKE_DIR/down-$n"; rc=$?
    rm -f "$FAKE_DIR/down-$n"
    [ $rc = 0 ] || { echo "fake restart: never inspected" >&2; exit 1; } ;;
  stop) echo "$*" >>"$calls" ;;
  rm)
    echo "$*" >>"$calls"
    grep -vxF -- "$3" "$live" >"$live.new"; mv "$live.new" "$live" ;;
  network) echo "$*" >>"$calls" ;;
  compose)
    echo "$*" >>"$calls"
    envf="" proj="" files=() ; args=("$@")
    for ((i = 0; i < ${#args[@]}; i++)); do
      case ${args[i]} in --env-file) envf=${args[i + 1]} ;; -p) proj=${args[i + 1]} ;; -f) files+=("$ROOT/${args[i + 1]}") ;; esac
    done
    case " $* " in
      *" up "*)
        sed 's/^/envfile /' "$envf" >>"$calls"
        cat "${files[@]}" >/dev/null || exit 1 # a file that does not exist: compose fails
        # Unset: the compose files' default (the last file wins, as in a merge).
        ws=$(sed -n 's/^NATS_WS_PORT=//p' "$envf")
        [ -n "$ws" ] || ws=$(sed -n 's/.*\${NATS_WS_PORT:-\([0-9]*\)}.*/\1/p' "${files[@]}" | tail -1)
        gt=$(sed -n 's/^ *GOBRIDGE_TRANSPORT: *\([a-z]*\).*/\1/p' "${files[@]}" | tail -1)
        at=$(sed -n 's/.*"-transport", "\([a-z]*\)".*/\1/p' "${files[@]}" | tail -1)
        [ -n "$at" ] || at=$(sed -n 's/.*"transport", "\([a-z]*\)".*/\1/p' "$ROOT/examples/basic/main.go")
        printf '%s\n' "$proj-mt5-1" "$proj-app-1" >>"$live"
        ! grep -q '^  nats:' "${files[@]}" || echo "$proj-nats-1" >>"$live"
        ea=$(ea_transport "$gt" "$ws")
        if case $ea in direct) [ "$at" = direct ] ;; *) [ "$at" = nats ] ;; esac; then
          { echo "2026/12/10 10:00:01 EA 0.1.0 connected: login=0 server=\"Fake\" build=1"
            [ "$ea" = direct ] || echo "2026/12/10 10:00:01 NATS node=default session=s1 transport=$ea"
            echo "tick EURUSD 10:00:02.000 bid=1.1 ask=1.2"; } >"$FAKE_DIR/compose-app.log"
        else # the two never meet: the terminal gives up
          echo "2026/12/10 10:00:00 app on -transport $at, EA on $ea" >"$FAKE_DIR/compose-app.log"
          echo "$proj-mt5-1" >>"$FAKE_DIR/dead"
        fi ;;
      *" logs "*) cat "$FAKE_DIR/compose-app.log" ;;
      *" down "*) grep -v -- "^$proj-[a-z0-9]*-1\$" "$live" >"$live.new"; mv "$live.new" "$live" ;;
    esac ;;
  exec) # exec -i NAME CMD...: run CMD here, MT5_DIR in a per-container dir (with a space, like the image's)
    if [ "$2" = -i ]; then
      exists "$3" || nosuch "$3"
      echo "exec -i $3" >>"$calls"
      d="$FAKE_DIR/mt5 $3"; mkdir -p "$d"
      name=$3; shift 3
      MT5_DIR=$d "$@"; rc=$?
      for f in "$d"/MQL5/Files/*; do [ -f "$f" ] && echo "file name=$name ${f#"$d"/}=$(cat "$f")" >>"$calls"; done
      exit $rc
    fi
    # mt5ctl.sh logs experts: the terminal's MQL5 log
    case $* in *MQL5/*) printf '%s\n' "${FAKE_EXPERTS_LOG:-}" ;; esac ;;
  *) ;; # build, image inspect, exec (mt5ctl), cp: succeed silently
esac
exit 0
FAKE
chmod +x "$tmp/bin/go" "$tmp/bin/docker"

fail=0
OUTPUT="" RC=0
e2e() { # env assignments... -- e2e args...
  local envs=()
  while [ "$1" != -- ]; do envs+=("$1"); shift; done
  shift
  rm -rf "$tmp/fake" "$tmp/out"
  mkdir -p "$tmp/fake"
  mkfifo "$tmp/fake/feed" "$tmp/fake/never"
  : >"$tmp/fake/calls"
  : >"$tmp/fake/live"
  OUTPUT=$(cd "$root" && env -i PATH="$tmp/bin:$PATH" HOME="$HOME" TMPDIR="${TMPDIR:-/tmp}" \
    FAKE_DIR="$tmp/fake" ROOT="$root" E2E_POLL=0.1 E2E_IMAGE=fake/mt5:t "${envs[@]}" \
    timeout 60 bash scripts/e2e.sh --out "$tmp/out" "$@" 2>&1)
  RC=$?
}
calls() { cat "$tmp/fake/calls"; }
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1: $2"; echo "$OUTPUT" | sed 's/^/     | /'; fail=1; }
expect_rc() { [ "$RC" = "$2" ] || { bad "$1" "exit $RC, want $2"; return 1; }; }
has() { grep -qF -- "$2" <<<"$1"; }

# --- option parsing ----------------------------------------------------------
usage() { # name, want-substring, e2e args...
  local name=$1 want=$2
  shift 2
  e2e -- "$@"
  expect_rc "$name" 2 || return
  has "$OUTPUT" "$want" || { bad "$name" "no '$want'"; return; }
  [ ! -s "$tmp/fake/calls" ] || { bad "$name" "docker/app called: $(calls | head -1)"; return; }
  ok "$name"
}
usage "unknown transport"       "unknown transport 'grpc'" --transport grpc
usage "unknown in a list"       "unknown transport 'nats'" --transport direct,nats
usage "empty item"              "empty item" --transport direct,,nats-ws
usage "trailing comma"          "empty item" --transport nats-ws,
usage "leading comma"           "empty item" --transport ,nats-ws
usage "repeated transport"      "'nats-ws' given twice" --transport nats-ws,nats-tcp,nats-ws
usage "--transport needs value" "--transport needs a value" --transport
usage "--id is validated"       "--id 'Bad.ID'" --id Bad.ID
usage "--app-token not on nats" "direct transport only" --transport direct,nats-tcp --app-token other
usage "unknown check"           "unknown check 'huge'" --check large,huge
usage "repeated check"          "'large' given twice" --check large,reconnect,large
usage "empty check"             "empty item" --check large,
usage "--check needs value"     "--check needs a value" --check
usage "reconnect needs nats"    "reconnect needs a nats-* transport" --check reconnect --transport direct
usage "clients needs nats"      "--check clients needs a nats-* transport" --check large,clients --transport direct
usage "restart needs nats"      "--check restart needs a nats-* transport" --check restart --transport direct
usage "node needs nats"         "--check node needs a nats-* transport" --check node --transport direct
usage "node host mode only"     "host mode only" --check node --compose --transport nats-tcp
usage "probe checks host only"  "host mode only" --check large --compose --transport nats-ws

# --- nats-tcp's closed port ---------------------------------------------------
# nats-tcp only tests the fallback if the WebSocket port e2e.sh gives the EA is
# one nats.conf leaves closed (neither its websocket nor its client port).
name="NATS_CLOSED_WS_PORT is closed in nats.conf"
conf="$root/docker/nats/nats.conf"
closed=$(sed -n 's/^NATS_CLOSED_WS_PORT=//p' "$root/scripts/lib/nats.sh")
open_ports=$(sed -n -e '/^websocket {/,/^}/s/^ *port: *//p' -e 's/^port: *//p' "$conf" | sort -u | tr '\n' ' ')
if ! grep -qx '[0-9][0-9]*' <<<"$closed"; then bad "$name" "NATS_CLOSED_WS_PORT not found in scripts/lib/nats.sh: [$closed]"
elif [ "$(wc -w <<<"$open_ports")" != 2 ]; then bad "$name" "want nats.conf's client and websocket ports, got [$open_ports]"
elif has " $open_ports" " $closed "; then bad "$name" "$closed is open in nats.conf (ports: $open_ports)"
else ok "$name"; fi

# --- e2e.sh default: nats-ws only ---------------------------------------------
# NATS is the default and preferred transport everywhere: no --transport means
# nats-ws (the image, examples/basic and tools/e2eprobe default to nats too);
# direct is asked for explicitly on every side.
name="default is nats-ws"
e2e -- --id t4stub
if expect_rc "$name" 0; then
  c=$(calls)
  runs=$(grep '^run ' <<<"$c")
  if [ "$(grep -c '^\[e2e\] PASS' <<<"$OUTPUT")" != 1 ]; then bad "$name" "want exactly one PASS line"
  elif ! has "$OUTPUT" '[e2e] PASS nats-ws: EA 0.1.0 connected: login=0 server="Fake" build=1 [node=default session=s1 transport=nats-ws]; tick EURUSD 10:00:02.000'; then bad "$name" "PASS line"
  elif [ "$(wc -l <<<"$runs")" != 2 ] || ! has "$runs" "run name=t4stub-nats-ws-nats net=t4stub-nats-ws-net image=nats:2.15.3 " ||
    ! has "$runs" "run name=t4stub-nats-ws-mt5 net=t4stub-nats-ws-net image=fake/mt5:t env: GOBRIDGE_TRANSPORT=nats NATS_HOST=t4stub-nats-ws-nats NATS_WS_PORT=8080 NATS_EA_PASS="; then bad "$name" "runs: $runs"
  elif has "$c" "direct"; then bad "$name" "direct used: $(grep direct <<<"$c" | head -1)"
  elif ! grep -q '^app -transport nats -nats-url nats://127.0.0.1:49222 -ticks 1 NATS_GO_USER=go NATS_GO_PASS=' <<<"$c"; then bad "$name" "app args: $(grep '^app' <<<"$c")"
  else ok "$name"; fi
fi
name="direct still selectable"
e2e -- --transport direct --id t4stub
if expect_rc "$name" 0; then
  runs=$(calls | grep '^run ')
  if [ "$(grep -c '^\[e2e\] PASS' <<<"$OUTPUT")" != 1 ]; then bad "$name" "want exactly one PASS line"
  elif ! has "$OUTPUT" '[e2e] PASS direct: EA 0.1.0 connected: login=0 server="Fake" build=1; tick EURUSD 10:00:02.000 bid=1.1 ask=1.2'; then bad "$name" "PASS line"
  elif [ "$(wc -l <<<"$runs")" != 1 ] || ! has "$runs" "run name=t4stub-direct-mt5 net=host image=fake/mt5:t env: GOBRIDGE_TRANSPORT=direct GOBRIDGE_TOKEN=e2e-token GOBRIDGE_HOST=127.0.0.1 GOBRIDGE_PORT=7788"; then bad "$name" "terminal run: $runs"
  elif ! calls | grep -q '^app -transport direct -listen 127.0.0.1:7788 -ticks 1 .*GOBRIDGE_TOKEN=e2e-token'; then bad "$name" "app args: $(calls | grep '^app')"
  else ok "$name"; fi
fi

# --- all three transports, host mode -----------------------------------------
name="direct,nats-ws,nats-tcp"
e2e -- --transport direct,nats-ws,nats-tcp --id t4stub
if expect_rc "$name" 0; then
  c=$(calls)
  ws_run=$(grep '^run name=t4stub-nats-ws-mt5 ' <<<"$c")
  tcp_run=$(grep '^run name=t4stub-nats-tcp-mt5 ' <<<"$c")
  nats_ws=$(grep '^run name=t4stub-nats-ws-nats ' <<<"$c")
  app_ws=$(grep '^app -transport nats' <<<"$c" | head -1)
  eap=$(grep -o 'NATS_EA_PASS[A-Za-z0-9_]*=[^ ]*' <<<"$nats_ws" | tr '\n' ' ')
  gop=$(grep -o 'NATS_GO_PASS=[^ ]*' <<<"$nats_ws")
  eapw=$(grep -o ' NATS_EA_PASS=[^ ]*' <<<"$ws_run" | sed 's/^ NATS_EA_PASS=//')
  created=$(grep -o '^network create [^ ]*' <<<"$c" | awk '{print $3}' | sort)
  removed=$(grep -o '^network rm [^ ]*' <<<"$c" | awk '{print $3}' | sort)
  started=$(grep -o '^run name=[^ ]*' <<<"$c" | sed 's/^run name=//' | sort)
  rmd=$(grep -o '^rm -f [^ ]*' <<<"$c" | awk '{print $3}' | sort)
  if ! has "$OUTPUT" '[e2e] PASS direct: EA 0.1.0 connected'; then bad "$name" "no direct PASS"
  elif ! has "$OUTPUT" '[e2e] PASS nats-ws: EA 0.1.0 connected: login=0 server="Fake" build=1 [node=default session=s1 transport=nats-ws]; tick EURUSD 10:00:02.000'; then bad "$name" "nats-ws PASS line"
  elif ! has "$OUTPUT" '[e2e] PASS nats-tcp: EA 0.1.0 connected: login=0 server="Fake" build=1 [node=default session=s1 transport=nats-tcp]; tick EURUSD 10:00:02.000'; then bad "$name" "nats-tcp PASS line"
  elif ! has "$OUTPUT" '[e2e] summary: passed: direct nats-ws nats-tcp; failed: none'; then bad "$name" "summary"
  elif ! has "$ws_run" "net=t4stub-nats-ws-net image=fake/mt5:t env: GOBRIDGE_TRANSPORT=nats NATS_HOST=t4stub-nats-ws-nats NATS_WS_PORT=8080 NATS_EA_PASS="; then bad "$name" "nats-ws terminal: $ws_run"
  elif ! has "$tcp_run" "net=t4stub-nats-tcp-net image=fake/mt5:t env: GOBRIDGE_TRANSPORT=nats NATS_HOST=t4stub-nats-tcp-nats NATS_WS_PORT=8081 NATS_EA_PASS="; then bad "$name" "nats-tcp terminal: $tcp_run"
  elif ! has "$nats_ws" "net=t4stub-nats-ws-net image=nats:2.15.3 " || ! has "$nats_ws" "args:-c /etc/nats/nats.conf"; then bad "$name" "nats server: $nats_ws"
  elif ! grep -qx "vol name=t4stub-nats-ws-nats $root/docker/nats/nats.conf:/etc/nats/nats.conf:ro" <<<"$c" ||
    ! grep -qx "vol name=t4stub-nats-ws-nats $root/docker/nats/users.conf:/etc/nats/users.conf:ro" <<<"$c"; then bad "$name" "nats server mounts: $(grep '^vol name=t4stub-nats-ws-nats' <<<"$c")"
  elif [ -z "$eapw" ] || [ "$gop" = NATS_GO_PASS= ] || [ "$eapw" = "${gop#*=}" ]; then bad "$name" "passwords empty or equal: EA [$eapw] $gop"
  elif [ "$eap" != "NATS_EA_PASS_default=$eapw " ]; then bad "$name" "server's EA passwords [$eap], want only NATS_EA_PASS_default, the EA's [$eapw]"
  elif ! has "$app_ws" "-transport nats -nats-url nats://127.0.0.1:49222 -ticks 1 NATS_GO_USER=go $gop "; then bad "$name" "app: $app_ws"
  elif [ "$created" != "$removed" ] || [ "$(wc -l <<<"$created")" != 2 ]; then bad "$name" "networks created [$created] removed [$removed]"
  elif [ "$started" != "$rmd" ]; then bad "$name" "containers started [$started] removed [$rmd]"
  elif grep -v '^t4stub-' <<<"$started$(printf '\n%s' $created)" | grep -q .; then bad "$name" "name without the id prefix: $started $created"
  elif [ "$(cat "$tmp/out/nats-ws/container.log")" != "fake terminal" ]; then bad "$name" "container.log: $(cat "$tmp/out/nats-ws/container.log")"
  elif ! grep -q 'Server is ready' "$tmp/out/nats-tcp/nats.log"; then bad "$name" "nats.log: $(cat "$tmp/out/nats-tcp/nats.log")"
  else ok "$name"; fi
fi

# --- the EA's transport must match -------------------------------------------
name="transport mismatch fails, the rest still runs"
e2e FAKE_FORCE_TRANSPORT=nats-ws -- --transport nats-tcp,nats-ws --id t4stub
if expect_rc "$name" 1; then
  if ! has "$OUTPUT" "[e2e] FAIL nats-tcp: EA connected via 'nats-ws', want 'nats-tcp'"; then bad "$name" "no mismatch FAIL"
  elif ! has "$OUTPUT" '[e2e] PASS nats-ws:'; then bad "$name" "nats-ws did not run after the failure"
  elif ! has "$OUTPUT" '[e2e] summary: passed: nats-ws; failed: nats-tcp'; then bad "$name" "summary"
  else ok "$name"; fi
fi
# The hello must carry the transport asked for: no transport at all (an EA that
# drops the field), the TCP fallback when WebSocket was asked for, and compose.
for args in "nats-tcp nats-ws" "none nats-ws" "nats-ws nats-tcp --compose"; do
  set -- $args
  name="EA reports '$1' for $2${3:+ $3}"
  e2e FAKE_FORCE_TRANSPORT="$1" -- --transport "$2" --id t4stub ${3:-}
  if expect_rc "$name" 1; then
    want=$1; [ "$want" != none ] || want="?"
    if has "$OUTPUT" "[e2e] FAIL $2: EA connected via '$want', want '$2'"; then ok "$name"; else bad "$name" "no mismatch FAIL"; fi
  fi
done

# --- compose -----------------------------------------------------------------
name="compose nats-tcp"
e2e -- --compose --transport nats-tcp --id t4c
if expect_rc "$name" 0; then
  c=$(calls)
  if ! has "$OUTPUT" '[e2e] PASS nats-tcp: EA 0.1.0 connected: login=0 server="Fake" build=1 [node=default session=s1 transport=nats-tcp]; tick'; then bad "$name" "PASS line"
  elif ! grep -q '^compose -p t4c-nats-tcp -f docker-compose.yml --env-file .* up -d --no-build' <<<"$c"; then bad "$name" "compose up: $(grep '^compose' <<<"$c")"
  elif grep -q '^envfile GOBRIDGE_TOKEN' <<<"$c"; then bad "$name" "a token in the NATS env file"
  elif ! grep -qx 'envfile NATS_WS_PORT=8081' <<<"$c" || ! grep -qx 'envfile MT5_IMAGE=fake/mt5:t' <<<"$c" || ! grep -qx 'envfile APP_IMAGE=gomql5e2e-app' <<<"$c" || ! grep -q '^envfile NATS_EA_PASS=.' <<<"$c" || ! grep -q '^envfile NATS_GO_PASS=.' <<<"$c"; then bad "$name" "env file: $(grep '^envfile' <<<"$c" | tr '\n' ' ')"
  elif [ "$(cat "$tmp/out/nats-tcp/container.log")" != "fake terminal" ]; then bad "$name" "container.log (terminal t4c-nats-tcp-mt5-1): $(cat "$tmp/out/nats-tcp/container.log")"
  elif ! grep -q 'Server is ready' "$tmp/out/nats-tcp/nats.log"; then bad "$name" "nats.log (t4c-nats-tcp-nats-1): $(cat "$tmp/out/nats-tcp/nats.log")"
  elif ! grep -q '^compose -p t4c-nats-tcp -f docker-compose.yml --env-file .* down -v' <<<"$c"; then bad "$name" "no compose down"
  elif [ -e "$tmp/out/nats-tcp/compose.env" ]; then bad "$name" "compose.env (passwords) left in the evidence"
  else ok "$name"; fi
fi
name="compose direct"
e2e -- --compose --transport direct --id t4c
if expect_rc "$name" 0; then
  c=$(calls)
  if ! has "$OUTPUT" '[e2e] PASS direct: EA 0.1.0 connected'; then bad "$name" "PASS line"
  elif ! grep -q '^compose -p t4c-direct -f docker-compose.direct.yml --env-file .* up -d --no-build' <<<"$c"; then bad "$name" "compose up: $(grep '^compose' <<<"$c")"
  elif grep -q '^envfile NATS_' <<<"$c"; then bad "$name" "NATS settings in a direct env file"
  elif ! grep -q '^envfile GOBRIDGE_TOKEN=e2e-token$' <<<"$c"; then bad "$name" "no token in the direct env file"
  elif ! grep -qx 'envfile APP_IMAGE=gomql5e2e-app' <<<"$c" || ! grep -qx 'envfile MT5_IMAGE=fake/mt5:t' <<<"$c"; then bad "$name" "env file: $(grep '^envfile' <<<"$c" | tr '\n' ' ')"
  elif [ "$(cat "$tmp/out/direct/container.log")" != "fake terminal" ]; then bad "$name" "container.log (terminal t4c-direct-mt5-1): $(cat "$tmp/out/direct/container.log")"
  else ok "$name"; fi
fi

# --- the nats server's readiness ----------------------------------------------
# The terminal starts only after the nats log says "Server is ready".
name="terminal waits for the nats server"
e2e FAKE_NATS_READY_AFTER=3 -- --transport nats-ws --id t4stub
if expect_rc "$name" 0; then
  # Line of the 4th read of the nats log (the first ready one) and of the terminal's run.
  ready=$(grep -n '^logs t4stub-nats-ws-nats$' "$tmp/fake/calls" | sed -n '4s/:.*//p')
  term=$(grep -n '^run name=t4stub-nats-ws-mt5 ' "$tmp/fake/calls" | sed 's/:.*//')
  if [ -z "$ready" ] || [ -z "$term" ] || [ "$term" -lt "$ready" ]; then bad "$name" "terminal started at call ${term:-?}, nats ready at call ${ready:-?}"
  else ok "$name"; fi
fi

# --- failures: reason, the next transport still runs, nothing is left -------
cleaned() { # name -> 0 if every network and container started was removed
  # (rm -f of a name that never started, e.g. a terminal after the nats server
  # failed, is harmless and allowed).
  local c created removed started rmd
  c=$(calls)
  created=$(grep -o '^network create [^ ]*' <<<"$c" | awk '{print $3}' | sort)
  removed=$(grep -o '^network rm [^ ]*' <<<"$c" | awk '{print $3}' | sort)
  started=$(grep -o '^run name=[^ ]*' <<<"$c" | sed 's/^run name=//' | sort)
  rmd=$(grep -o '^rm -f [^ ]*' <<<"$c" | awk '{print $3}' | sort)
  [ "$created" = "$removed" ] || { bad "$1" "networks created [$created] removed [$removed]"; return 1; }
  [ -z "$(comm -23 <(echo "$started") <(echo "$rmd"))" ] ||
    { bad "$1" "containers started [$(echo $started)] removed [$(echo $rmd)]"; return 1; }
}
fails() { # name, want-FAIL-line, env... -- e2e args... (each run: <failing transport>,direct)
  local name=$1 want=$2 envs=()
  shift 2
  while [ "$1" != -- ]; do envs+=("$1"); shift; done
  shift
  # 15s: a wait that misses its exit condition reports "no tick within 15s",
  # not the harness's 60s timeout. Later options win, so a case may lower it.
  e2e "${envs[@]}" -- --timeout 15 "$@"
  expect_rc "$name" 1 || return
  has "$OUTPUT" "$want" || { bad "$name" "no '$want'"; return; }
  has "$OUTPUT" '[e2e] PASS direct:' || { bad "$name" "direct did not run after the failure"; return; }
  cleaned "$name" || return
  ok "$name"
}
fails "nats server exits before ready" "[e2e] FAIL nats-ws: nats server exited: [1] Starting nats-server" \
  FAKE_NATS_READY_AFTER=1000 FAKE_DEAD=t4stub-nats-ws-nats -- --transport nats-ws,direct --id t4stub
fails "nats server dies" "[e2e] FAIL nats-ws: nats server exited" \
  FAKE_HANG=nats-ws FAKE_DEAD=t4stub-nats-ws-nats -- --transport nats-ws,direct --id t4stub
fails "Go app exits" "[e2e] FAIL nats-tcp: Go app exited: 2026/12/10 10:00:01 fake app error" \
  FAKE_EXIT=nats-tcp -- --transport nats-tcp,direct --id t4stub
fails "terminal dies" "[e2e] FAIL nats-ws: terminal container exited" \
  FAKE_HANG=nats-ws FAKE_DEAD=t4stub-nats-ws-mt5 -- --transport nats-ws,direct --id t4stub
fails "no tick" "[e2e] FAIL nats-tcp: no tick within 1s" \
  FAKE_HANG=nats-tcp -- --transport nats-tcp,direct --id t4stub --timeout 1
# The EA never reaches the app: ea_timeout (goldrec-e2e.sh's name), with what
# the EA logged (where it connects, its last line) and the nats server's
# authentication error, from the evidence collected (experts.log, nats.log).
xlog=$(printf '%s\t0\t%s\tGoBridge (EURUSD,M1)\t%s\r\n' \
  AA 10:00:00.100 'GoBridge 0.1.0: will connect to NATS at t4stub-nats-ws-nats (ws port 8080, tcp port 4222)' \
  AB 10:00:00.200 "GoBridge: nats server error: -ERR 'Authorization Violation'" \
  AC 10:00:02.200 "GoBridge: nats server error: -ERR 'Authorization Violation'")
fails "EA never joins NATS" "[e2e] FAIL nats-ws: reason=ea_timeout: the EA never connected within 1s; EA log: GoBridge 0.1.0: will connect to NATS at t4stub-nats-ws-nats (ws port 8080, tcp port 4222) ... GoBridge: nats server error: -ERR 'Authorization Violation'; nats server: authentication error - User \"ea-default\"" \
  FAKE_NO_EA=nats-ws FAKE_NATS_AUTH_ERR=1 FAKE_EXPERTS_LOG="$xlog" -- --transport nats-ws,direct --id t4stub --timeout 1
# A direct preset without InpTransport=direct: the EA runs NATS (its default)
# and never dials the app; the reason says so from the EA's own log.
name="direct: EA never dials the app"
xlog=$(printf '%s\t0\t%s\tGoBridge (EURUSD,M1)\t%s\n' \
  BA 10:00:00.100 'GoBridge 0.1.0: will connect to NATS at 127.0.0.1 (ws port 8080, tcp port 4222)' \
  BB 10:00:00.300 'GoBridge: NATS connect to 127.0.0.1 failed: connect 127.0.0.1:4222 failed: 5272')
e2e FAKE_NO_EA=direct FAKE_EXPERTS_LOG="$xlog" -- --transport direct --id t4stub --timeout 1
if expect_rc "$name" 1; then
  if ! has "$OUTPUT" "[e2e] FAIL direct: reason=ea_timeout: the EA never connected within 1s; EA log: GoBridge 0.1.0: will connect to NATS at 127.0.0.1 (ws port 8080, tcp port 4222) ... GoBridge: NATS connect to 127.0.0.1 failed: connect 127.0.0.1:4222 failed: 5272"; then bad "$name" "FAIL line"
  elif has "$OUTPUT" "nats server:"; then bad "$name" "a nats server diagnosis on direct"
  elif ! has "$OUTPUT" "evidence: $tmp/out/direct (container.log, app.log.final, terminal.log, experts.log, "; then bad "$name" "evidence line"
  elif ! grep -qF 'will connect to NATS at 127.0.0.1' "$tmp/out/direct/experts.log" 2>/dev/null; then bad "$name" "experts.log not collected"
  else cleaned "$name" && ok "$name"; fi
fi
# --- --check large,reconnect (tools/e2eprobe) ------------------------------
name="E2E_MQL5 needs an EA"
e2e E2E_MQL5="$tmp" -- --id t4stub
if expect_rc "$name" 2; then
  if ! has "$OUTPUT" "E2E_MQL5=$tmp: no Experts/GoBridge/GoBridge.mq5"; then bad "$name" "message"
  elif [ -s "$tmp/fake/calls" ]; then bad "$name" "docker/app called: $(calls | head -1)"
  else ok "$name"; fi
fi

name="--check large,reconnect over direct,nats-ws"
e2e E2E_MQL5=mql5 -- --transport direct,nats-ws --check large,reconnect --id t4stub
if expect_rc "$name" 0; then
  c=$(calls)
  hp=$(cat "$tmp/fake/pub-t4stub-nats-ws-nats")
  hp=${hp#127.0.0.1:}; hp=${hp%:4222}
  pdirect=$(grep '^probe .*-listen' <<<"$c")
  pnats=$(grep '^probe .*-transport nats' <<<"$c")
  restart_line=$(grep -n '^restart ' <<<"$c" | sed 's/:.*//')
  # e2e.sh looked at the nats container while it was down (the fake restart
  # waits for that) and did not fail the run.
  if ! grep -qx 'go build -o .*/e2eprobe ./tools/e2eprobe' <<<"$c" || grep -q 'examples/basic' <<<"$c"; then bad "$name" "builds: $(grep '^go ' <<<"$c")"
  elif ! has "$pdirect" "-transport direct -listen 127.0.0.1:7788 -tick-wait 60s -checks large NATS_GO_USER= NATS_GO_PASS= GOBRIDGE_TOKEN=e2e-token"; then bad "$name" "direct probe: $pdirect"
  elif ! has "$OUTPUT" "[e2e] direct: --check reconnect is for nats-*"; then bad "$name" "no note that direct skips reconnect"
  elif ! grep -qx '[0-9][0-9]*' <<<"$hp"; then bad "$name" "nats port not fixed: $(cat "$tmp/fake/pub-t4stub-nats-ws-nats")"
  elif ! has "$pnats" "-transport nats -nats-url nats://127.0.0.1:$hp -tick-wait 60s -checks large,reconnect -disrupt docker restart -t 10 t4stub-nats-ws-nats NATS_GO_USER=go "; then bad "$name" "nats probe: $pnats"
  elif [ -z "$restart_line" ] || ! grep -qx 'restart -t 10 t4stub-nats-ws-nats' <<<"$c"; then bad "$name" "no nats restart: $(grep '^restart' <<<"$c")"
  elif ! has "$OUTPUT" '[e2e] PASS direct: EA 0.1.0 connected: login=0 server="Fake" build=1; tick EURUSD 10:00:02.000 bid=1.1 ask=1.2'; then bad "$name" "direct PASS line"
  elif ! has "$OUTPUT" "[e2e]       large: ok EURUSD M1 count=100000: 100000 bars, 5164058 bytes"; then bad "$name" "no large line"
  elif [ "$(grep -c '^\[e2e\]       large: ok' <<<"$OUTPUT")" != 2 ]; then bad "$name" "want a large line per transport"
  elif ! has "$OUTPUT" "[e2e]       reconnect: ok node=default session s1 -> s2 transport=nats-ws"; then bad "$name" "no reconnect line"
  elif [ "$(grep -c '^\[e2e\]       reconnect: ok' <<<"$OUTPUT")" != 1 ]; then bad "$name" "reconnect ran for direct"
  elif ! grep -qx "vol name=t4stub-direct-mt5 $root/mql5:/opt/gobridge/mql5:ro" <<<"$c" || ! grep -qx "vol name=t4stub-nats-ws-mt5 $root/mql5:/opt/gobridge/mql5:ro" <<<"$c"; then bad "$name" "E2E_MQL5 mounts: $(grep '^vol' <<<"$c")"
  else cleaned "$name" && ok "$name"; fi
fi

name="no E2E_MQL5: the image's EA"
e2e -- --transport nats-tcp --check large --id t4stub
if expect_rc "$name" 0; then
  if grep -q '^vol name=t4stub-nats-tcp-mt5 .*/opt/gobridge' "$tmp/fake/calls"; then bad "$name" "terminal mounts an EA tree"
  elif [ "$(cat "$tmp/fake/pub-t4stub-nats-tcp-nats")" != 127.0.0.1::4222 ]; then bad "$name" "fixed port without reconnect"
  elif grep -q '\-disrupt' "$tmp/fake/calls"; then bad "$name" "-disrupt without reconnect"
  else ok "$name"; fi
fi

# E2E_LARGE_REFUSED=1: the probe's large check wants the EA's refusal.
name="E2E_LARGE_REFUSED=1 passes -large-refused"
e2e E2E_MQL5=mql5 E2E_LARGE_REFUSED=1 -- --transport direct --check large --id t4stub
if expect_rc "$name" 0; then
  p=$(grep '^probe ' "$tmp/fake/calls")
  if ! has "$p" "-listen 127.0.0.1:7788 -tick-wait 60s -checks large -large-refused NATS_GO_USER="; then bad "$name" "probe: $p"
  else ok "$name"; fi
fi
# E2E_LARGE_REFUSED=0 is accepted (usage) and must not ask for the refusal.
name="E2E_LARGE_REFUSED=0 does not pass -large-refused"
e2e E2E_MQL5=mql5 E2E_LARGE_REFUSED=0 -- --transport direct --check large --id t4stub
if expect_rc "$name" 0; then
  p=$(grep '^probe ' "$tmp/fake/calls")
  if has "$p" "-large-refused"; then bad "$name" "probe: $p"
  else ok "$name"; fi
fi
for c in "1|tick|E2E_LARGE_REFUSED=1 needs --check large" "yes|large|E2E_LARGE_REFUSED='yes': want 0 or 1"; do
  IFS='|' read -r v chk want <<<"$c"
  name="E2E_LARGE_REFUSED=$v with --check $chk is a usage error"
  e2e E2E_LARGE_REFUSED="$v" -- --transport direct --check "$chk" --id t4stub
  if expect_rc "$name" 2; then
    if ! has "$OUTPUT" "$want"; then bad "$name" "no '$want'"
    elif [ -s "$tmp/fake/calls" ]; then bad "$name" "docker/app called: $(calls | head -1)"
    else ok "$name"; fi
  fi
done

name="--check clients,restart,node over direct,nats-tcp"
e2e E2E_MQL5=mql5 -- --transport direct,nats-tcp --check large,clients,restart,node --id t4stub
c=$(calls)
pdirect=$(grep '^probe -transport direct -listen' <<<"$c")
pnats=$(grep '^probe -transport nats' <<<"$c")
nt="$tmp/out/node-mql5/Experts/GoBridge/GoBridge.mq5"
lf="file name=t4stub-nats-tcp-mt5 MQL5/Files/gobridge-e2e-login.txt"
if expect_rc "$name" 0; then
  if ! has "$pdirect" "-tick-wait 60s -checks large NATS_GO_USER="; then bad "$name" "direct probe: $pdirect"
  elif ! has "$OUTPUT" "[e2e] direct: --check clients, restart and node are for nats-*"; then bad "$name" "no note that direct skips them"
  elif ! has "$pnats" "-tick-wait 60s -checks large,clients,restart,node -node-logins 424242,777001,0 -set-login docker exec -i t4stub-nats-tcp-mt5 sh -c 'f=\"\$MT5_DIR/MQL5/Files/gobridge-e2e-login.txt\"; "; then bad "$name" "nats probe: $pnats"
  elif ! grep -qx "natsusers -o $tmp/out/users.conf NATS_EA_NODES=default 424242 777001" <<<"$c" || [ "$(cat "$tmp/out/users.conf")" != "# fake users: default 424242 777001" ]; then bad "$name" "users file: $(grep '^natsusers' <<<"$c")"
  elif ! grep -qx "vol name=t4stub-nats-tcp-nats $tmp/out/users.conf:/etc/nats/users.conf:ro" <<<"$c"; then bad "$name" "nats server users mount: $(grep '^vol name=t4stub-nats-tcp-nats' <<<"$c")"
  elif eapw=$(grep '^run name=t4stub-nats-tcp-mt5 ' <<<"$c" | grep -o ' NATS_EA_PASS=[^ ]*' | sed 's/^ NATS_EA_PASS=//') && [ -z "$eapw" ] ||
    [ "$(grep '^run name=t4stub-nats-tcp-nats ' <<<"$c" | grep -o 'NATS_EA_PASS[A-Za-z0-9_]*=[^ ]*' | tr '\n' ' ')" != "NATS_EA_PASS_default=$eapw NATS_EA_PASS_424242=$eapw NATS_EA_PASS_777001=$eapw " ]; then
    bad "$name" "server's EA passwords: $(grep '^run name=t4stub-nats-tcp-nats ' <<<"$c")"
  elif [ "$(grep -c '^exec -i t4stub-nats-tcp-mt5$' <<<"$c")" != 2 ]; then bad "$name" "want 2 set-login execs: $(grep '^exec' <<<"$c")"
  elif [ "$(grep '^file ' <<<"$c" | tr '\n' '|')" != "$lf=424242|$lf=0|" ]; then bad "$name" "login file: $(grep '^file ' <<<"$c")"
  elif ! grep -qx "vol name=t4stub-nats-tcp-mt5 $tmp/out/node-mql5:/opt/gobridge/mql5:ro" <<<"$c"; then bad "$name" "nats terminal mount: $(grep '^vol' <<<"$c")"
  elif ! grep -qx "vol name=t4stub-direct-mt5 $root/mql5:/opt/gobridge/mql5:ro" <<<"$c"; then bad "$name" "direct terminal mount: $(grep '^vol' <<<"$c")"
  elif [ "$(head -1 "$nt")" != '#define GOBRIDGE_E2E_LOGIN_FILE "gobridge-e2e-login.txt" // scripts/e2e.sh --check node' ]; then bad "$name" "node EA starts with: $(head -1 "$nt")"
  elif ! tail -n +2 "$nt" | cmp -s - "$root/mql5/Experts/GoBridge/GoBridge.mq5"; then bad "$name" "node EA is not the tree's GoBridge.mq5 after the define"
  elif ! diff -rq --exclude GoBridge.mq5 "$tmp/out/node-mql5" "$root/mql5" >/dev/null; then bad "$name" "node tree differs from mql5/ beyond GoBridge.mq5"
  elif grep -q '^#define GOBRIDGE_E2E_LOGIN_FILE' "$root/mql5/Experts/GoBridge/GoBridge.mq5"; then bad "$name" "the repository's EA was changed"
  elif ! has "$OUTPUT" "[e2e]       clients: ok second client" || ! has "$OUTPUT" "[e2e]       restart: ok node=default" ||
    ! has "$OUTPUT" "[e2e]       node: ok login 424242: fake" || ! has "$OUTPUT" "[e2e]       node: ok login 0: fake"; then bad "$name" "check lines missing"
  elif [ "$(grep -c '^\[e2e\]       clients: ok' <<<"$OUTPUT")" != 1 ]; then bad "$name" "clients ran for direct"
  else ok "$name"; fi
fi

name="without --check node: no login file, the tree as given"
e2e -- --transport nats-ws --check clients,restart --id t4stub
c=$(calls)
if expect_rc "$name" 0; then
  if ! has "$(grep '^probe' <<<"$c")" "-checks clients,restart NATS_GO_USER=go"; then bad "$name" "probe: $(grep '^probe' <<<"$c")"
  elif grep -q -- '-set-login\|-node-logins\|^exec -i\|^natsusers\|^go build -o [^ ]* ./tools/natsusers' <<<"$c"; then bad "$name" "set-login or node users without node"
  elif grep -q '^vol name=t4stub-nats-ws-mt5 ' <<<"$c" || [ -e "$tmp/out/node-mql5" ]; then bad "$name" "node tree without node"
  else ok "$name"; fi
fi

fails "node check fails" "[e2e] FAIL nats-tcp: Go app exited: probe: FAIL node: fake node failure" \
  FAKE_PROBE_FAIL=node -- --transport nats-tcp,direct --check node --id t4stub
fails "probe check fails" "[e2e] FAIL nats-ws: Go app exited: probe: FAIL reconnect: fake reconnect failure" \
  FAKE_PROBE_FAIL=reconnect -- --transport nats-ws,direct --check reconnect --id t4stub
fails "EA reconnects over another transport" "[e2e] FAIL nats-ws: EA reconnected via 'nats-tcp', want 'nats-ws'" \
  FAKE_RECONNECT_TRANSPORT=nats-tcp -- --transport nats-ws,direct --check reconnect --id t4stub
fails "probe never finishes" "[e2e] FAIL nats-tcp: probe not done within 1s (last: tick EURUSD 10:00:02.000 bid=1.1 ask=1.2)" \
  FAKE_HANG=nats-tcp -- --transport nats-tcp,direct --check large --id t4stub --timeout 1

exit $fail
