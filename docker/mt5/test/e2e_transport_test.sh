#!/bin/bash
# Tests scripts/e2e.sh --transport (direct, nats-ws, nats-tcp, comma lists),
# --id and --compose without a terminal: a fake `docker` and a fake `go` on
# PATH record every call. The fake terminal (docker run of the mt5 image)
# decides the EA's transport the way the real EA does (GOBRIDGE_TRANSPORT=nats:
# WebSocket port 8080 open -> nats-ws, any other port -> nats-tcp) and hands it
# to the fake Go app through a FIFO, which then prints the hello, the NATS
# line and a tick like examples/basic.
# Run: bash docker/mt5/test/e2e_transport_test.sh
set -u
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"

cat >"$tmp/bin/go" <<'FAKE'
#!/bin/bash
# go build -o OUT ./examples/basic -> a fake app at OUT
[ "$1" = build ] && [ "$2" = -o ] || exit 1
cat >"$3" <<'APP'
#!/bin/bash
echo "app $* NATS_GO_USER=${NATS_GO_USER:-} NATS_GO_PASS=${NATS_GO_PASS:-} GOBRIDGE_TOKEN=${GOBRIDGE_TOKEN:-}" >>"$FAKE_DIR/calls"
echo "2026/12/10 10:00:00 waiting"
IFS= read -r ea <"$FAKE_DIR/feed" # blocks until the fake terminal starts
echo "2026/12/10 10:00:01 EA 0.1.0 connected: login=0 server=\"Fake\" build=1"
[ "$ea" = direct ] || echo "2026/12/10 10:00:01 NATS node=default session=s1 transport=$ea"
echo "tick EURUSD 10:00:02.000 bid=1.1 ask=1.2"
APP
chmod +x "$3"
FAKE

cat >"$tmp/bin/docker" <<'FAKE'
#!/bin/bash
calls=$FAKE_DIR/calls
ea_transport() { # GOBRIDGE_TRANSPORT NATS_WS_PORT -> what the EA would report
  if [ -n "${FAKE_FORCE_TRANSPORT:-}" ]; then echo "$FAKE_FORCE_TRANSPORT"
  elif [ "$1" != nats ]; then echo direct
  elif [ "$2" = 8080 ]; then echo nats-ws
  else echo nats-tcp; fi
}
case $1 in
  run)
    shift
    name="" net="" envs="" img="" gt="" ws=""
    while [ $# -gt 0 ]; do
      case $1 in
        -d) ;;
        --name) name=$2; shift ;;
        --network) net=$2; shift ;;
        --shm-size | -p | -v) shift ;;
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
    if [ "$img" = "$E2E_IMAGE" ]; then
      ea=$(ea_transport "$gt" "$ws")
      timeout 10 bash -c 'echo "$1" >"$2"' _ "$ea" "$FAKE_DIR/feed" || exit 1
    fi
    echo "cid-$name" ;;
  logs) case $2 in *nats*) echo "[1] Server is ready" ;; *) echo "fake terminal" ;; esac ;;
  port) echo "127.0.0.1:49222" ;;
  inspect) echo true ;;
  stop | rm | network) echo "$*" >>"$calls" ;;
  compose)
    echo "$*" >>"$calls"
    envf="" ; args=("$@")
    for ((i = 0; i < ${#args[@]}; i++)); do [ "${args[i]}" = --env-file ] && envf=${args[i + 1]}; done
    case " $* " in
      *" up "*)
        sed 's/^/envfile /' "$envf" >>"$calls"
        ws=$(sed -n 's/^NATS_WS_PORT=//p' "$envf")
        gt=direct; case " $* " in *" -f docker-compose.nats.yml "*) gt=nats ;; esac
        ea=$(ea_transport "$gt" "$ws")
        { echo "2026/12/10 10:00:01 EA 0.1.0 connected: login=0 server=\"Fake\" build=1"
          [ "$ea" = direct ] || echo "2026/12/10 10:00:01 NATS node=default session=s1 transport=$ea"
          echo "tick EURUSD 10:00:02.000 bid=1.1 ask=1.2"; } >"$FAKE_DIR/compose-app.log" ;;
      *" logs "*) cat "$FAKE_DIR/compose-app.log" ;;
    esac ;;
  *) ;; # build, image inspect, exec, cp: succeed silently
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
  mkfifo "$tmp/fake/feed"
  : >"$tmp/fake/calls"
  OUTPUT=$(cd "$root" && env -i PATH="$tmp/bin:$PATH" HOME="$HOME" TMPDIR="${TMPDIR:-/tmp}" \
    FAKE_DIR="$tmp/fake" E2E_POLL=0.1 E2E_IMAGE=fake/mt5:t "${envs[@]}" \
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

# --- default: direct only ----------------------------------------------------
name="default is direct"
e2e -- --id t4stub
if expect_rc "$name" 0; then
  runs=$(calls | grep '^run ')
  if [ "$(grep -c '^\[e2e\] PASS' <<<"$OUTPUT")" != 1 ]; then bad "$name" "want exactly one PASS line"
  elif ! has "$OUTPUT" '[e2e] PASS direct: EA 0.1.0 connected: login=0 server="Fake" build=1; tick EURUSD 10:00:02.000 bid=1.1 ask=1.2'; then bad "$name" "PASS line"
  elif [ "$(wc -l <<<"$runs")" != 1 ] || ! has "$runs" "run name=t4stub-direct-mt5 net=host image=fake/mt5:t env: GOBRIDGE_TOKEN=e2e-token GOBRIDGE_HOST=127.0.0.1 GOBRIDGE_PORT=7788"; then bad "$name" "terminal run: $runs"
  elif ! calls | grep -q '^app -listen 127.0.0.1:7788 -ticks 1 .*GOBRIDGE_TOKEN=e2e-token'; then bad "$name" "app args: $(calls | grep '^app')"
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
  eap=$(grep -o 'NATS_EA_PASS=[^ ]*' <<<"$nats_ws")
  gop=$(grep -o 'NATS_GO_PASS=[^ ]*' <<<"$nats_ws")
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
  elif [ "$eap" = NATS_EA_PASS= ] || [ "$gop" = NATS_GO_PASS= ] || [ "${eap#*=}" = "${gop#*=}" ]; then bad "$name" "passwords empty or equal: $eap $gop"
  elif ! has "$ws_run" " $eap"; then bad "$name" "EA password differs from the server's"
  elif ! has "$app_ws" "-transport nats -nats-url nats://127.0.0.1:49222 -ticks 1 NATS_GO_USER=go $gop "; then bad "$name" "app: $app_ws"
  elif [ "$created" != "$removed" ] || [ "$(wc -l <<<"$created")" != 2 ]; then bad "$name" "networks created [$created] removed [$removed]"
  elif [ "$started" != "$rmd" ]; then bad "$name" "containers started [$started] removed [$rmd]"
  elif grep -v '^t4stub-' <<<"$started$(printf '\n%s' $created)" | grep -q .; then bad "$name" "name without the id prefix: $started $created"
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

# --- compose -----------------------------------------------------------------
name="compose nats-tcp"
e2e -- --compose --transport nats-tcp --id t4c
if expect_rc "$name" 0; then
  c=$(calls)
  if ! has "$OUTPUT" '[e2e] PASS nats-tcp: EA 0.1.0 connected: login=0 server="Fake" build=1 [node=default session=s1 transport=nats-tcp]; tick'; then bad "$name" "PASS line"
  elif ! grep -q '^compose -p t4c-nats-tcp -f docker-compose.yml -f docker-compose.nats.yml --env-file .* up -d --no-build' <<<"$c"; then bad "$name" "compose up: $(grep '^compose' <<<"$c")"
  elif ! grep -qx 'envfile NATS_WS_PORT=8081' <<<"$c" || ! grep -qx 'envfile MT5_IMAGE=fake/mt5:t' <<<"$c" || ! grep -q '^envfile NATS_EA_PASS=.' <<<"$c" || ! grep -q '^envfile NATS_GO_PASS=.' <<<"$c"; then bad "$name" "env file: $(grep '^envfile' <<<"$c" | tr '\n' ' ')"
  elif ! grep -q '^compose -p t4c-nats-tcp -f docker-compose.yml -f docker-compose.nats.yml --env-file .* down -v' <<<"$c"; then bad "$name" "no compose down"
  elif [ -e "$tmp/out/nats-tcp/compose.env" ]; then bad "$name" "compose.env (passwords) left in the evidence"
  else ok "$name"; fi
fi
name="compose direct"
e2e -- --compose --id t4c
if expect_rc "$name" 0; then
  c=$(calls)
  if ! has "$OUTPUT" '[e2e] PASS direct: EA 0.1.0 connected'; then bad "$name" "PASS line"
  elif ! grep -q '^compose -p t4c-direct -f docker-compose.yml --env-file .* up -d --no-build' <<<"$c"; then bad "$name" "compose up: $(grep '^compose' <<<"$c")"
  elif grep -q '^envfile NATS_' <<<"$c"; then bad "$name" "NATS settings in a direct env file"
  else ok "$name"; fi
fi
exit $fail
