#!/bin/bash
# Tests goldrec-e2e.sh --transport: nats-ws is the default (NATS is the
# preferred transport everywhere), nats-tcp and direct stay selectable, and a
# comma list runs one transport after the other, each with its own --out
# subdirectory, result.txt and PASS line naming the transport. Over nats-*:
# the nats server runs on the terminal's own network with random passwords
# handed over by name (scripts/lib/nats.sh), its users file comes from
# tools/natsusers (node default, plus the login's node when MT5_LOGIN is set),
# goldrec runs -transport nats -nats-url, the terminal GOBRIDGE_TRANSPORT=nats,
# and the server and network are removed afterwards. --require-live keeps its
# meaning: a rejected login (rc 23) or a title without Read Only (rc 31) stops
# the list, nothing is retried. Runs the real script in a stubbed tree: docker,
# go and mt5ctl are stubs; no container, no network, no terminal.
# Run: bash docker/mt5/test/goldrec_e2e_transport_test.sh [SCRIPT]
# (SCRIPT: a copy of scripts/goldrec-e2e.sh to test instead, e.g. with a fault.)
set -u
source "$(dirname "$0")/exectmp.sh"  # noexec /tmp: run stubs from an exec-capable TMPDIR
here=$(cd "$(dirname "$0")" && pwd)
root="$here/../../.."
fail=0
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
tree=$T/tree image=$T/image
LOGIN=0005150123 NODE=5150123 PW=Pw-Secret-55 SRV=Broker-Demo

mkdir -p "$T/bin" "$tree/scripts/lib" "$tree/docker/mt5" "$tree/mql5/Experts/GoBridge"
cp "${1:-$root/scripts/goldrec-e2e.sh}" "$tree/scripts/goldrec-e2e.sh"
cp "$root/scripts/lib/live.sh" "$root/scripts/lib/nats.sh" "$tree/scripts/lib/" # the script sources them
echo 'ea source' >"$tree/mql5/Experts/GoBridge/GoBridge.mq5"
echo 'lib' >"$tree/docker/mt5/lib.sh"
echo 'entrypoint' >"$tree/docker/mt5/entrypoint.sh"
# The image's copy of the tree, for --require-live's content hash.
mkdir -p "$image/opt/gobridge" "$image/usr/local/lib/gomql5" "$image/usr/local/bin"
cp -r "$tree/mql5" "$image/opt/gobridge/mql5"
cp "$tree/docker/mt5/lib.sh" "$image/usr/local/lib/gomql5/lib.sh"
cp "$tree/docker/mt5/entrypoint.sh" "$image/usr/local/bin/entrypoint.sh"
# The stub mt5ctl: the window title (FAKE_TITLE, default an account on MT5_SERVER,
# Read Only) and the journal (FAKE_JOURNAL, a file); nothing else to see.
cat >"$tree/scripts/mt5ctl.sh" <<'EOF'
#!/bin/bash
case $* in
  *ui_main_window*) echo "${FAKE_TITLE:-1 - $MT5_SERVER: Demo Account - Read Only - Hedge}" ;;
  *'logs terminal'*) [ -z "${FAKE_JOURNAL:-}" ] || cat "$FAKE_JOURNAL" ;;
  *) exit 1 ;;
esac
EOF

# The stub docker. Every call is one line in $F/calls; `run -d` resolves each
# -e NAME and each name in an --env-file from its own environment, as docker
# does, and writes "run name=… net=… pub=… image=… env: K=V…". The terminal's
# run feeds the recorder's data (OUT/data, registered in $F/data-dir by the stub
# go when it builds the recorder: before the recorder or the terminal starts): a connection, the account, a tick, two observations; FAKE_FEED=noacct
# feeds only the connection. stop appends terminal_disconnected and, as --rm
# does, removes the terminal.
cat >"$T/bin/docker" <<'EOF'
#!/bin/bash
F=$FAKE_DIR
live() { grep -qxF -- "$1" "$F/live" 2>/dev/null; }
gone() { grep -vxF -- "$1" "$F/live" >"$F/live.new" 2>/dev/null; mv "$F/live.new" "$F/live"; }
case $1 in
  image) [ "$3" != -f ] || echo sha256:abcdef0123456789abcdef ;;
  network) echo "$*" >>"$F/calls" ;;
  run)
    if [ "$2 $3 $4" = "--rm --entrypoint sh" ]; then # preflight's content hash
      exec sh -c "$7" sh "$STUB_IMG$9" "$STUB_IMG${10}" "$STUB_IMG${11}"
    fi
    shift
    name="" net="" pub="" envs="" img=""
    while [ $# -gt 0 ]; do
      case $1 in
        -d | --rm) ;;
        --name) name=$2; shift ;;
        --network) net=$2; shift ;;
        -p) pub=$2; shift ;;
        --shm-size) shift ;;
        -v) echo "vol name=$name $2" >>"$F/calls"; shift ;;
        --env-file) echo "envfile name=$name $(tr '\n' ' ' <"$2")" >>"$F/calls"
          while IFS= read -r k; do envs="$envs $k=${!k:-}"; done <"$2"; shift ;;
        -e) kv=$2; shift
          case $kv in *=*) ;; *) kv="$kv=${!kv:-}" ;; esac
          envs="$envs $kv" ;;
        *) img=$1; shift; break ;;
      esac
      shift
    done
    echo "run name=$name net=$net pub=$pub image=$img env:$envs args:$*" >>"$F/calls"
    case $img in
      nats:*) [ "${FAKE_NATS_RC:-0}" = 0 ] || exit "$FAKE_NATS_RC" ;;
      *)
        d=$(cat "$F/data-dir"); mkdir -p "$d"
        n=$(($(grep -c '"kind":"terminal_connected"' "$d/events.jsonl" 2>/dev/null || true) + 1))
        echo "{\"conn\":$n,\"kind\":\"terminal_connected\",\"build\":6300,\"login\":0}" >>"$d/events.jsonl"
        if [ "${FAKE_FEED:-full}" = full ]; then
          echo "{\"conn\":$n,\"kind\":\"account\",\"login\":$NODE_LOGIN,\"server\":\"${MT5_SERVER:-x}\",\"company\":\"Fake Co\"}" >>"$d/events.jsonl"
          echo "{\"conn\":$n,\"kind\":\"terminal_info\",\"trade_server_connected\":true}" >>"$d/events.jsonl"
          echo "{\"login\":$NODE_LOGIN,\"trade_server_connected\":true,\"bid\":1}" >>"$d/prices.jsonl"
          printf '{"n":1}\n{"n":2}\n' >>"$d/sentiment.jsonl"
        fi ;;
    esac
    echo "$name" >>"$F/live"
    echo "cid-$name" ;;
  logs) # the nats server is ready at once; a terminal log says nothing (-f: the follower)
    case ${!#} in *-nats) echo "[1] Server is ready" ;; esac ;;
  port) live "$2" && echo 127.0.0.1:49222 ;;
  inspect) # inspect -f '{{.State.Running}}' NAME, or inspect NAME (gone?)
    live "${!#}" || exit 1
    [ "$2" != -f ] || echo true ;;
  stop) echo "$*" >>"$F/calls"; d=$(cat "$F/data-dir"); echo '{"kind":"terminal_disconnected"}' >>"$d/events.jsonl"; gone "${!#}" ;;
  rm) echo "$*" >>"$F/calls"; gone "${!#}" ;;
  ps) ;;
  *) exit 1 ;;
esac
EOF
# The stub go: ./tools/natsusers -> a fake that takes its nodes from
# NATS_EA_NODES only (no -nodes: a node can be the login) and writes them to
# -o; anything else -> the fake recorder, whose OUT/data it registers for the
# stub docker.
cat >"$T/bin/go" <<EOF
#!/bin/bash
[ "\$1 \$2" = "build -o" ] || exit 1
if [ "\$4" = ./tools/natsusers ]; then
  printf '#!/bin/bash\necho "natsusers \$* NATS_EA_NODES=\$NATS_EA_NODES" >>"\$FAKE_DIR/calls"\n[ "\$1" = -o ] && [ \$# = 2 ] || exit 2\necho "# fake users: \$NATS_EA_NODES" >"\$2"\n' >"\$3"
else
  cp "$T/fake-goldrec" "\$3"
  echo "\$(dirname "\$3")/data" >"\$FAKE_DIR/data-dir"
fi
chmod +x "\$3"
EOF
# The fake recorder: -check-live answers ok for the connection asked (or
# FAKE_CHECK=pending-account); a recording run writes its argv and the NATS/token
# variables it got to $F/goldrec and runs until interrupted.
cat >"$T/fake-goldrec" <<'EOF'
#!/bin/bash
if [ "${1:-}" = -check-live ]; then # -check-live -out D -expect-login L -expect-server S -min-fresh M -conn K -max-lag D
  if [ "${FAKE_CHECK:-}" = pending-account ]; then echo "reason=pending conn=${11} records=0 fresh=0/$9 waiting=account"; exit 64; fi
  echo "reason=ok conn=${11} records=4 fresh=$9/$9 last_tick_age_ms=900 max_lag_ms=150 server=\"$7\" company=\"Fake Co\""
  exit 0
fi
echo "goldrec $* | NATS_GO_USER=${NATS_GO_USER:-} NATS_GO_PASS=${NATS_GO_PASS:-} GOBRIDGE_TOKEN=${GOBRIDGE_TOKEN:-}" >>"$FAKE_DIR/goldrec"
exec env --default-signal=INT sleep 120
EOF
chmod +x "$T/bin/docker" "$T/bin/go" "$T/fake-goldrec" "$tree/scripts/mt5ctl.sh"
printf 'servers' >"$T/servers.dat"

# run [VAR=VALUE...] -- ARGS: the script in the tree, with the stubs; output in
# OUT, exit status in RC, the fake's records under $F. No account unless given.
F=$T/fake
run() {
  local envs=()
  while [ "$1" != -- ]; do envs+=("$1"); shift; done
  shift
  rm -rf "$F" "$T/out"; mkdir -p "$F"; : >"$F/calls"; : >"$F/live"; : >"$F/goldrec"
  OUT=$(env -i PATH="$T/bin:$PATH" HOME="$HOME" TMPDIR="${TMPDIR:-/tmp}" FAKE_DIR="$F" STUB_IMG="$image" \
    E2E_IMAGE=stub/image NODE_LOGIN="$NODE" ${envs[@]+"${envs[@]}"} \
    timeout 120 bash "$tree/scripts/goldrec-e2e.sh" --out "$T/out" --min-ticks 1 --timeout 30 "$@" 2>&1)
  RC=$?
}
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1: $2"; printf '%s\n' "$OUT" | sed 's/^/     | /'; fail=1; }
has() { grep -qF -- "$2" <<<"$1"; }
field() { grep -o " $2=[^ ]*" <<<"$1" | head -1 | sed "s/^ $2=//"; } # LINE NAME: NAME's value in a run line
ACCT=(MT5_LOGIN="$LOGIN" MT5_PASSWORD="$PW" MT5_SERVER="$SRV")

# --- option parsing: usage errors, before anything runs ------------------------
usage() { # name, want, args...
  local name=$1 want=$2; shift 2
  run -- "$@"
  if [ "$RC" != 2 ]; then bad "$name" "exit $RC, want 2"
  elif ! has "$OUT" "$want"; then bad "$name" "no '$want'"
  elif [ -s "$F/calls" ] || [ -s "$F/goldrec" ]; then bad "$name" "something ran: $(head -1 "$F/calls")"
  else ok "$name"; fi
}
usage "unknown transport"       "unknown transport 'nats'" --transport nats
usage "unknown in a list"       "unknown transport 'grpc'" --transport nats-ws,grpc
usage "empty item"              "empty item" --transport nats-ws,,direct
usage "trailing comma"          "empty item" --transport direct,
usage "repeated transport"      "'nats-ws' given twice" --transport nats-ws,direct,nats-ws
usage "--transport needs value" "--transport needs a value" --transport

# --- default: nats-ws -------------------------------------------------------------
name="default is nats-ws"
run --
c=$(cat "$F/calls"); g=$(cat "$F/goldrec")
nrun=$(grep '^run name=gomql5-goldrec-.*-nats-ws-nats ' <<<"$c")
trun=$(grep '^run name=gomql5-goldrec-[0-9-]*-nats-ws ' <<<"$c")
net=$(field "$trun" net) nc=$(field "$nrun" name)
gop=$(field "$nrun" NATS_GO_PASS) eap=$(field "$nrun" NATS_EA_PASS_default)
if [ "$RC" != 0 ]; then bad "$name" "exit $RC"
elif [ "$(grep -c '^\[goldrec-e2e\] PASS' <<<"$OUT")" != 1 ] || ! has "$OUT" "[goldrec-e2e] PASS nats-ws: 1 ticks"; then bad "$name" "PASS line naming nats-ws"
elif [ "$(grep -c '^run ' <<<"$c")" != 2 ] || [ -z "$nrun" ] || [ -z "$trun" ]; then bad "$name" "want the nats server and the terminal: $(grep '^run ' <<<"$c")"
elif ! grep -qxF "network create $net" <<<"$c" || [ "$net" != "${nc%-nats}-net" ]; then bad "$name" "network: $(grep '^network' <<<"$c") terminal net=$net"
elif [ "$(field "$nrun" net)" != "$net" ] || [ "$(field "$nrun" pub)" != 127.0.0.1::4222 ] || ! has "$nrun" "image=nats:2.15.3 " || ! has "$nrun" "args:-c /etc/nats/nats.conf"; then bad "$name" "nats server: $nrun"
elif ! grep -qx "natsusers -o $T/out/users.conf NATS_EA_NODES=default" <<<"$c" || ! grep -qx "vol name=$nc $T/out/users.conf:/etc/nats/users.conf:ro" <<<"$c"; then bad "$name" "users file: $(grep -e '^natsusers' -e "^vol name=$nc" <<<"$c")"
elif ! grep -qx "envfile name=$nc NATS_EA_PASS_default " <<<"$c"; then bad "$name" "EA password names: $(grep '^envfile' <<<"$c")"
elif [ "${#gop}" != 24 ] || [ "${#eap}" != 24 ] || [ "$gop" = "$eap" ]; then bad "$name" "passwords empty or equal: EA [$eap] Go [$gop]"
elif ! has "$trun" " env: GOBRIDGE_TRANSPORT=nats NATS_HOST=$nc NATS_WS_PORT=8080 NATS_EA_PASS=$eap "; then bad "$name" "terminal: $trun"
elif has "$trun" GOBRIDGE_TOKEN || has "$trun" GOBRIDGE_PORT; then bad "$name" "direct settings on the terminal: $trun"
elif ! grep -qxF "goldrec -out $T/out/data -source replay -interval 15s -transport nats -nats-url nats://127.0.0.1:49222 -broker-symbol XAUUSD | NATS_GO_USER=go NATS_GO_PASS=$gop GOBRIDGE_TOKEN=" <<<"$g"; then bad "$name" "goldrec: $g"
elif has "$g" "-listen"; then bad "$name" "goldrec got -listen: $g"
elif ! grep -qx "rm -f $nc" <<<"$c" || ! grep -qx "network rm $net" <<<"$c"; then bad "$name" "nats server or network not removed: $(grep -e '^rm' -e '^network rm' <<<"$c")"
elif [ -s "$F/live" ]; then bad "$name" "left running: $(cat "$F/live")"
elif [ "$(sed -n 1p "$T/out/result.txt")" != reason=ok ] || ! grep -q 'Server is ready' "$T/out/nats.log"; then bad "$name" "result.txt or nats.log"
else ok "$name"; fi

name="nats-tcp: the EA's WebSocket port is the closed one"
run -- --transport nats-tcp
trun=$(grep '^run name=gomql5-goldrec-[0-9-]*-nats-tcp ' "$F/calls")
if [ "$RC" != 0 ]; then bad "$name" "exit $RC"
elif ! has "$OUT" "[goldrec-e2e] PASS nats-tcp: 1 ticks"; then bad "$name" "PASS line"
elif ! has "$trun" "GOBRIDGE_TRANSPORT=nats NATS_HOST=$(field "$trun" name)-nats NATS_WS_PORT=8081 NATS_EA_PASS="; then bad "$name" "terminal: $trun"
else ok "$name"; fi

name="direct still selectable"
run -- --transport direct
c=$(cat "$F/calls"); g=$(cat "$F/goldrec")
if [ "$RC" != 0 ]; then bad "$name" "exit $RC"
elif ! has "$OUT" "[goldrec-e2e] PASS direct: 1 ticks"; then bad "$name" "PASS line"
elif [ "$(grep -c '^run ' <<<"$c")" != 1 ] || ! grep -q '^run name=gomql5-goldrec-[0-9-]*-direct net=host pub= image=stub/image env: GOBRIDGE_TRANSPORT=direct GOBRIDGE_TOKEN=goldrec-e2e GOBRIDGE_HOST=127.0.0.1 GOBRIDGE_PORT=7789 ' <<<"$c"; then bad "$name" "runs: $(grep '^run ' <<<"$c")"
elif grep -q -e '^network' -e '^natsusers' <<<"$c"; then bad "$name" "NATS set up for direct: $c"
elif ! has "$g" "-transport direct -listen 127.0.0.1:7789 -broker-symbol XAUUSD | NATS_GO_USER= NATS_GO_PASS= GOBRIDGE_TOKEN=goldrec-e2e"; then bad "$name" "goldrec: $g"
else ok "$name"; fi

# --- the login's node: the EA's node follows the login --------------------------
name="MT5_LOGIN set: users file has default and the login's node"
run "${ACCT[@]}" -- --transport nats-ws
c=$(cat "$F/calls")
nrun=$(grep '^run name=gomql5-goldrec-.*-nats-ws-nats ' <<<"$c") nc=$(field "$nrun" name)
eap=$(field "$nrun" NATS_EA_PASS_default)
if [ "$RC" != 0 ]; then bad "$name" "exit $RC"
elif ! grep -qx "natsusers -o $T/out/users.conf NATS_EA_NODES=default $NODE" <<<"$c"; then bad "$name" "users file: $(grep '^natsusers' <<<"$c")"
elif ! grep -qx "envfile name=$nc NATS_EA_PASS_default NATS_EA_PASS_$NODE " <<<"$c"; then bad "$name" "EA password names: $(grep '^envfile' <<<"$c")"
elif [ -z "$eap" ] || [ "$(field "$nrun" "NATS_EA_PASS_$NODE")" != "$eap" ]; then bad "$name" "both nodes must have the EA's one password: $nrun"
elif ! grep -q "^run name=gomql5-goldrec-[0-9-]*-nats-ws .* MT5_LOGIN=$LOGIN MT5_PASSWORD=$PW MT5_SERVER=$SRV GOBRIDGE_TRANSPORT=nats " <<<"$c"; then bad "$name" "terminal account: $(grep -- '-nats-ws net' <<<"$c")"
else ok "$name"; fi

# The recorder's JSON names the login (without its leading zeros): with
# MT5_LOGIN set every line the script prints has it as <login>, as e2e.sh does.
name="MT5_LOGIN set: the login is <login> in the output"
run "${ACCT[@]}" -- --transport nats-ws
if [ "$RC" != 0 ]; then bad "$name" "exit $RC"
elif ! has "$OUT" '[goldrec-e2e]       first tick: {"login":<login>,"trade_server_connected":true,"bid":1}'; then bad "$name" "first tick line"
elif has "$OUT" "$NODE" || has "$OUT" "$LOGIN"; then bad "$name" "the login is printed: $(grep -n -e "$NODE" -e "$LOGIN" <<<"$OUT" | cut -c1-80)"
else ok "$name"; fi

# --- comma lists ------------------------------------------------------------------
name="nats-ws,direct: one run each, in order, the options forwarded"
run -- --transport nats-ws,direct --broker-symbol EURUSD
g=$(cat "$F/goldrec")
if [ "$RC" != 0 ]; then bad "$name" "exit $RC"
elif ! has "$OUT" "[goldrec-e2e] PASS nats-ws: 1 ticks" || ! has "$OUT" "[goldrec-e2e] PASS direct: 1 ticks"; then bad "$name" "PASS lines"
elif [ "$(grep -o '\] PASS [a-z-]*' <<<"$OUT" | tr '\n' ' ')" != "] PASS nats-ws ] PASS direct " ]; then bad "$name" "order"
elif ! has "$OUT" "[goldrec-e2e] summary: passed: nats-ws direct; failed: none"; then bad "$name" "summary"
elif [ "$(grep -c -- "-out $T/out/nats-ws/data .*-transport nats .*-broker-symbol EURUSD " <<<"$g")" != 1 ] ||
  [ "$(grep -c -- "-out $T/out/direct/data .*-transport direct .*-broker-symbol EURUSD " <<<"$g")" != 1 ]; then bad "$name" "goldrec runs: $g"
elif [ "$(sed -n 1p "$T/out/nats-ws/result.txt") $(sed -n 1p "$T/out/direct/result.txt")" != "reason=ok reason=ok" ]; then bad "$name" "per-transport result.txt"
elif [ "$(sed -n '1p;$p' "$T/out/result.txt" | tr '\n' ' ')" != "reason=ok transport=nats-ws,direct " ]; then bad "$name" "result.txt: $(cat "$T/out/result.txt")"
else ok "$name"; fi

name="a failed transport, no --require-live: the list goes on"
run FAKE_NATS_RC=1 -- --transport nats-ws,direct
if [ "$RC" != 1 ]; then bad "$name" "exit $RC, want the failure's 1"
elif ! has "$OUT" "FAIL reason=unclassified: docker run gomql5-goldrec-" || ! has "$OUT" "[goldrec-e2e] PASS direct: 1 ticks"; then bad "$name" "nats-ws FAIL then direct PASS"
elif ! has "$OUT" "[goldrec-e2e] summary: passed: direct; failed: nats-ws"; then bad "$name" "summary"
elif [ "$(sed -n '1p;$p' "$T/out/result.txt" | tr '\n' ' ')" != "reason=unclassified transport=nats-ws " ]; then bad "$name" "result.txt: $(cat "$T/out/result.txt")"
elif grep -q '^network create' "$F/calls" && ! grep -q '^network rm' "$F/calls"; then bad "$name" "network not removed"
else ok "$name"; fi

# --- --require-live over NATS ---------------------------------------------------
live() { run "${ACCT[@]}" "$@" --require-live --servers-dat "$T/servers.dat" --live-budget 30; }
name="--require-live nats-ws: LIVE PASS naming the transport"
live -- --transport nats-ws
if [ "$RC" != 0 ]; then bad "$name" "exit $RC"
elif ! has "$OUT" "[goldrec-e2e] LIVE PASS nats-ws: server=$SRV symbol=XAUUSD fresh=3 "; then bad "$name" "LIVE PASS line"
elif ! grep -qx "natsusers -o $T/out/users.conf NATS_EA_NODES=default $NODE" "$F/calls"; then bad "$name" "users file: $(grep '^natsusers' "$F/calls")"
else ok "$name"; fi

printf '0\t1\t10:00:00.000\tNetwork\t%s\n' "'$NODE': authorization on $SRV failed (Invalid account)" >"$T/journal"
name="--require-live, rejected login: rc 23, no other transport"
live FAKE_FEED=noacct FAKE_CHECK=pending-account FAKE_JOURNAL="$T/journal" -- --transport nats-ws,direct
if [ "$RC" != 23 ]; then bad "$name" "exit $RC, want 23"
elif ! has "$OUT" "FAIL reason=auth_rejected: $SRV rejected the login"; then bad "$name" "reason"
elif ! has "$OUT" "[goldrec-e2e] stopped: --require-live starts no further transport after a failure"; then bad "$name" "no stop line"
elif [ -e "$T/out/direct" ] || grep -q 'net=host' "$F/calls"; then bad "$name" "direct ran after the rejection"
elif [ "$(grep -c '^run .*image=stub/image' "$F/calls")" != 1 ]; then bad "$name" "the login was sent again: $(grep -c '^run .*image=stub/image' "$F/calls") terminals"
elif [ "$(sed -n '1p;2p;$p' "$T/out/result.txt" | tr '\n' ' ')" != "reason=auth_rejected rc=23 transport=nats-ws " ]; then bad "$name" "result.txt: $(cat "$T/out/result.txt")"
else ok "$name"; fi

name="--require-live, no Read Only in the title: rc 31, no other transport"
live FAKE_TITLE="1 - $SRV: Demo Account - Hedge" -- --transport nats-tcp,direct
if [ "$RC" != 31 ]; then bad "$name" "exit $RC, want 31"
elif ! has "$OUT" "FAIL reason=not_read_only: the window title lacks 'Read Only'"; then bad "$name" "reason"
elif [ -e "$T/out/direct" ] || grep -q 'net=host' "$F/calls"; then bad "$name" "direct ran after not_read_only"
else ok "$name"; fi

# --- --restart and --keep over NATS -----------------------------------------------
name="--restart over nats-ws: a second terminal on the same server"
run -- --restart
c=$(cat "$F/calls")
if [ "$RC" != 0 ]; then bad "$name" "exit $RC"
elif [ "$(grep -c '^run .*image=nats:' <<<"$c")" != 1 ] || [ "$(grep -c '^run .*image=stub/image .*GOBRIDGE_TRANSPORT=nats ' <<<"$c")" != 2 ]; then bad "$name" "runs: $(grep '^run ' <<<"$c")"
elif ! has "$OUT" "[goldrec-e2e] PASS nats-ws: 2 ticks"; then bad "$name" "PASS line"
else ok "$name"; fi

name="--keep over nats-ws: the server and the network stay"
run -- --keep
c=$(cat "$F/calls")
if [ "$RC" != 0 ]; then bad "$name" "exit $RC"
elif grep -q -e '^rm ' -e '^network rm' -e '^stop ' <<<"$c"; then bad "$name" "removed: $(grep -e '^rm ' -e '^network rm' -e '^stop ' <<<"$c")"
elif ! has "$OUT" "--keep: nats server gomql5-goldrec-" || [ "$(grep -c . "$F/live")" != 2 ]; then bad "$name" "no --keep note, or not both left: $(cat "$F/live")"
else ok "$name"; fi

exit $fail
