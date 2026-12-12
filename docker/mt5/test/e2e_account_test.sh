#!/bin/bash
# Tests scripts/e2e.sh --account (a broker account, NATS transports) without a
# terminal: fake `docker`, `go` and `env` on PATH record every command's argv.
# The fake terminal (docker run of the mt5 image) reports its transport the
# way the real EA does (NATS_WS_PORT 8080 -> nats-ws, else nats-tcp); the fake
# probe (go build ./tools/e2eprobe) prints the lines tools/e2eprobe -live
# prints, its verdict chosen by FAKE_LIVE:
#   ok (default)  node default, then node <login>, a tick, "live: ok ..."
#   login|server|node  the live line names another login/server/node
#   nolive        "probe: FAIL live: no live EURUSD tick within the 60s live budget ..."
#   hang          nothing after the hello (the journal decides)
# FAKE_JOURNAL is what the terminal's journal says (mt5ctl logs terminal).
# FAKE_TITLE is the terminal's main window title (mt5ctl exec ... getwindowname,
# as title_holds reads it; default "<MT5_LOGIN> - Broker-Demo: Demo Account -
# Read Only - Hedge - Broker Ltd"; empty: nothing readable). FAKE_TITLE_LATER
# replaces it from the second read on, FAKE_TITLE_AT_PASS once the evidence
# was taken; FAKE_EXEC_SLEEP delays every title read by that many seconds.
# tools/natsusers is built for real, so users.conf is its real output.
# Checks: option parsing and usage errors; env loading (E2E_ENV) without
# printing values; users.conf for the login's node and default; argv free of
# every secret (MT5_PASSWORD, MT5_LOGIN, the NATS passwords) while the
# containers get them by name; a rejected login stops every transport with no
# retry (exit 23); any other failure stops the run too (no transport after it,
# even when the journal cannot name a rejection); PASS needs the login, server,
# node and a live tick, each mismatch FAILs; the read-only guard (L3, rc 31):
# a title without Read Only stops every transport at once with exit 31, a
# title that never names the expected server as an account within the live
# budget FAILs (a slow read that returns after it too, a stalled read is cut
# off), the words without the phrase ("Ready Only", "Read-Only") are not Read
# Only, a title that loses Read Only after the first read or only at the read
# before the PASS still stops the run (exit 31), and PASS says it saw the
# read-only title; the login is masked
# in all output
# (leading zeros included); bash -x and a live budget not below the timeout
# are refused.
# Run: bash docker/mt5/test/e2e_account_test.sh
set -u
source "$(dirname "$0")/exectmp.sh"  # noexec /tmp: run stubs from an exec-capable TMPDIR
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
tmp=$(mktemp -d)
LISTENER=""
trap '[ -z "$LISTENER" ] || kill "$LISTENER" 2>/dev/null; rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"
REALGO=$(command -v go) || { echo "FAIL: go not found"; exit 1; }
LOGIN=5150123 PW='Pw-Secret-77' SRV=Broker-Demo
# The broker's address:port must answer a TCP connect (the preflight checks it).
python3 -c '
import socket
s = socket.socket(); s.bind(("127.0.0.1", 0)); s.listen(8)
print(s.getsockname()[1], flush=True)
while True: s.accept()[0].close()
' >"$tmp/port" &
LISTENER=$!
for _ in $(seq 100); do [ -s "$tmp/port" ] && break; sleep 0.05; done
ADDR=127.0.0.1:$(cat "$tmp/port")

cat >"$tmp/bin/go" <<'FAKE'
#!/bin/bash
# go build -o OUT PKG: natsusers for real (argv-recording wrapper), e2eprobe a fake.
[ "$1" = build ] && [ "$2" = -o ] || exit 1
echo "go $*" >>"$FAKE_DIR/argv"
case $4 in
  ./tools/natsusers)
    "$REALGO" build -o "$3.real" "$ROOT/tools/natsusers" || exit 1
    printf '#!/bin/bash\necho "natsusers $*" >>"$FAKE_DIR/argv"\nexec "%s" "$@"\n' "$3.real" >"$3" ;;
  ./tools/e2eprobe)
    cat >"$3" <<'PROBE'
#!/bin/bash
echo "probe $*" >>"$FAKE_DIR/argv"
{ echo "login=${MT5_LOGIN:-} password=${MT5_PASSWORD:+set}"; } >"$FAKE_DIR/probe-env"
# -transport, else tools/e2eprobe's default (nats: direct is opt-in).
at=$(sed -n 's/.*fs.String("transport", "\([a-z]*\)".*/\1/p' "$ROOT/tools/e2eprobe/main.go")
case " $* " in *" -transport nats "*) at=nats ;; *" -transport direct "*) at=direct ;; esac
direct=1; [ "$at" = direct ] || direct=0
# The terminal starts after the probe: wait for its transport.
for _ in $(seq 1 100); do [ -s "$FAKE_DIR/transport" ] && break; sleep 0.1; done
t=$(cat "$FAKE_DIR/transport")
case $t in direct) [ $direct = 1 ] ;; *) [ $direct = 0 ] ;; esac ||
  { echo "probe: FAIL fake probe on -transport $at never meets the EA ($t)"; exit 1; }
echo "2026/12/11 10:00:01 EA 0.1.0 connected: login=0 server=\"MetaQuotes-Demo\" build=1"
[ $direct = 1 ] || echo "2026/12/11 10:00:01 NATS node=default session=s1 transport=$t"
[ "${FAKE_LIVE:-ok}" != hang ] || exec sleep 30
[ $direct = 1 ] || echo "live: node default while the terminal logs in; waiting for node <login>"
echo "2026/12/11 10:00:05 EA 0.1.0 connected: login=<login> server=\"Broker-Demo\" build=1"
[ $direct = 1 ] || echo "2026/12/11 10:00:05 NATS node=<login> session=s2 transport=$t"
echo "tick EURUSD 10:00:06.000 bid=1.1 ask=1.2"
login="<login>" server=Broker-Demo node="<login>"
[ $direct = 0 ] || node=-
case ${FAKE_LIVE:-ok} in
  login) login=424242 ;;
  server) server=Other-Server ;;
  node) node=777001 ;;
  nolive) echo "probe: FAIL live: no live EURUSD tick within the 60s live budget: goldrec's live classifier: reason=pending conn=1 records=1 fresh=0/1 waiting=ticks"; exit 1 ;;
esac
echo "live: ok login=$login server=\"$server\" node=$node transport=$t symbol=EURUSD fresh=1/1 first_live=9.0s (budget 1m0s); reason=ok conn=1 records=2 fresh=1/1 last_tick_age_ms=100 max_lag_ms=5 server=\"$server\" company=\"Broker Ltd\""
case " $* " in *" -checks "*large*) echo "large: ok EURUSD M1 count=100000: fake" ;; esac
case " $* " in *" -checks "*reconnect*) echo "reconnect: ok node=<login> session s2 -> s3 transport=$t; fake" ;; esac
echo "probe: ok"
PROBE
    ;;
  *) printf '#!/bin/bash\nexit 0\n' >"$3" ;;
esac
chmod +x "$3"
FAKE

cat >"$tmp/bin/env" <<'FAKE'
#!/bin/bash
echo "env $*" >>"$FAKE_DIR/argv"
exec /usr/bin/env "$@"
FAKE

cat >"$tmp/bin/docker" <<'FAKE'
#!/bin/bash
# Records every argv. run: the terminal checks it got the account by name and
# reports its transport; the nats server reads its --env-file names from its
# environment. Every value it got that way is a secret no argv may hold.
echo "docker $*" >>"$FAKE_DIR/argv"
case $1 in
  run)
    if [ "$2 $3 $4" = "--rm --entrypoint sh" ]; then # the image freshness hash, on the local tree
      exec sh -c "$7" sh "$ROOT/mql5" "$ROOT/docker/mt5/lib.sh" "$ROOT/docker/mt5/entrypoint.sh"
    fi
    shift; name="" envs=() ws="" gt="" img=""
    while [ $# -gt 0 ]; do
      case $1 in
        --name) name=$2; shift ;;
        --network | -p | --shm-size | -v) shift ;;
        --env-file) while IFS= read -r n; do envs+=("$n"); done <"$2"; shift ;;
        -e) case $2 in
              *=*) case $2 in NATS_WS_PORT=*) ws=${2#*=} ;; GOBRIDGE_TRANSPORT=*) gt=${2#*=} ;; esac ;;
              *) envs+=("$2") ;;
            esac; shift ;;
        -d) ;;
        *) img=$1; break ;;
      esac
      shift
    done
    echo "$name" >>"$FAKE_DIR/live"
    for n in "${envs[@]}"; do
      [ -n "${!n:-}" ] || { echo "fake docker: $name: -e $n is not set" >&2; exit 1; }
      printf '%s\n' "${!n}" >>"$FAKE_DIR/secrets"
      echo "$name got $n" >>"$FAKE_DIR/names"
    done
    if [ "$img" = "$E2E_IMAGE" ]; then
      echo "run-terminal $name" >>"$FAKE_DIR/runs"
      # What a real terminal's log would show: the login (must be masked).
      echo "fake terminal $name: logging in as ${MT5_LOGIN:-?}" >&2
      # Unset: the entrypoint's default.
      [ -n "$gt" ] || gt=$(sed -n 's/^GOBRIDGE_TRANSPORT="\${GOBRIDGE_TRANSPORT:-\([a-z]*\)}"$/\1/p' "$ROOT/docker/mt5/entrypoint.sh")
      t=direct; [ "$gt" != nats ] || { t=nats-tcp; [ "$ws" != 8080 ] || t=nats-ws; }
      echo "$t" >"$FAKE_DIR/transport"
    fi
    echo "cid-$name" ;;
  logs) case $2 in *-nats) echo "[1] Server is ready" ;; *) echo "fake terminal" ;; esac ;;
  port) echo "127.0.0.1:49222" ;;
  inspect) grep -qxF -- "${!#}" "$FAKE_DIR/live" 2>/dev/null && echo true || { echo "No such container" >&2; exit 1; } ;;
  exec) [ -z "${FAKE_EXEC_FAIL:-}" ] || { echo "Error: exec failed" >&2; exit 1; }
    case "$*" in
      *mt5_log*) cat "$FAKE_DIR/journal" 2>/dev/null ;;
      *ui_main_window*getwindowname*) # title_holds: the main window's title
        echo read >>"$FAKE_DIR/title-reads"
        [ -z "${FAKE_EXEC_SLEEP:-}" ] || sleep "$FAKE_EXEC_SLEEP"
        t=${FAKE_TITLE-"${MT5_LOGIN:-?} - Broker-Demo: Demo Account - Read Only - Hedge - Broker Ltd"}
        # FAKE_TITLE_LATER: the title of every read after the first; FAKE_TITLE_AT_PASS:
        # of every read after the evidence was taken (run_one's read before the PASS).
        [ "$(grep -c . "$FAKE_DIR/title-reads")" = 1 ] || t=${FAKE_TITLE_LATER-$t}
        [ ! -e "$FAKE_DIR/collected" ] || t=${FAKE_TITLE_AT_PASS-$t}
        [ -z "$t" ] || printf '%s\n' "$t" ;;
      *ui_toolbox_experts*) touch "$FAKE_DIR/collected" ;; # collect's last step (goto experts-log)
    esac ;;
  rm) grep -vxF -- "${!#}" "$FAKE_DIR/live" >"$FAKE_DIR/live.new"; mv "$FAKE_DIR/live.new" "$FAKE_DIR/live" ;;
  ps) ;;
  *) ;; # image inspect, stop, network: succeed
esac
exit 0
FAKE
chmod +x "$tmp/bin/go" "$tmp/bin/env" "$tmp/bin/docker"

fail=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1: $2"; fail=1; }
has() { if grep -qF -- "$3" <<<"$2"; then ok "$1"; else bad "$1" "no '$3' in: $(tail -4 <<<"$2" | tr '\n' '|')"; fi; }
hasnt() { if grep -qF -- "$3" <<<"$2"; then bad "$1" "'$3' in: $(grep -F -- "$3" <<<"$2" | head -2 | tr '\n' '|')"; else ok "$1"; fi; }
same() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1" "got '$2', want '$3'"; fi; }

# e2e VAR=VAL... -- ARGS...: run the script with only these variables (plus
# the fakes'), MT5_* as given. Sets OUTPUT (stdout+stderr), RC, F (fake dir).
OUTPUT="" RC=0 F="$tmp/fake"
e2e() {
  local envs=()
  while [ "$1" != -- ]; do envs+=("$1"); shift; done
  shift
  rm -rf "$F" "$tmp/out"; mkdir -p "$F"
  : >"$F/argv"; : >"$F/secrets"; : >"$F/live"; : >"$F/runs"; : >"$F/names"
  [ -z "${JOURNAL:-}" ] || printf '%s\n' "$JOURNAL" >"$F/journal"
  OUTPUT=$(cd "$root" && env -i PATH="$tmp/bin:$PATH" HOME="$HOME" TMPDIR="${TMPDIR:-/tmp}" \
    FAKE_DIR="$F" ROOT="$root" REALGO="$REALGO" E2E_POLL=0.1 E2E_IMAGE=fake/mt5:t E2E_ENV="$tmp/none.env" \
    GOCACHE="${GOCACHE:-$HOME/.cache/go-build}" GOPATH="${GOPATH:-$HOME/go}" GOTMPDIR="${GOTMPDIR:-}" \
    "${envs[@]}" timeout 120 bash scripts/e2e.sh --out "$tmp/out" --id acctstub "$@" 2>&1)
  RC=$?
}
ACC=("MT5_LOGIN=$LOGIN" "MT5_PASSWORD=$PW" "MT5_SERVER=$ADDR" "MT5_EXPECT_SERVER=$SRV")

# --- option parsing and usage errors -------------------------------------------
for c in "--check node|--check node sets fake logins" "--compose|--account is host mode only" \
  "--check clients|--check clients needs the unchanging quote" "--check restart|--check restart needs the unchanging quote"; do
  e2e "${ACC[@]}" -- --account --transport nats-ws ${c%%|*}
  same "usage: --account ${c%%|*}: exit 2" "$RC" 2
  has "usage: --account ${c%%|*}: message" "$OUTPUT" "${c#*|}"
done
for o in "--servers-dat x" "--state d" "--symbol BTCUSD" "--live-budget 30"; do
  e2e -- $o
  same "usage: $o without --account: exit 2" "$RC" 2
done
e2e "${ACC[@]}" -- --account --live-budget 0
same "usage: --live-budget 0: exit 2" "$RC" 2
e2e "${ACC[@]}" -- --account --transport nats-ws --timeout 30
same "usage: --live-budget 60 >= --timeout 30: exit 2" "$RC" 2
has "usage: --live-budget >= --timeout: message" "$OUTPUT" "must be less than --timeout"
e2e MT5_LOGIN=12ab$LOGIN MT5_PASSWORD=$PW MT5_SERVER=$SRV -- --account --transport nats-ws
same "usage: MT5_LOGIN not digits: exit 2" "$RC" 2
hasnt "usage: MT5_LOGIN not digits: value not printed" "$OUTPUT" "12ab"

# --- env loading -------------------------------------------------------------------
e2e -- --account --transport nats-ws
same "env: none set, no file: exit 2" "$RC" 2
has "env: names every missing variable" "$OUTPUT" "--account needs MT5_LOGIN MT5_PASSWORD MT5_SERVER"
e2e MT5_LOGIN=$LOGIN -- --account --transport nats-ws
has "env: names only the missing ones" "$OUTPUT" "--account needs MT5_PASSWORD MT5_SERVER ("
hasnt "env: missing: login not printed" "$OUTPUT" "$LOGIN"
printf "MT5_LOGIN=%s\nMT5_PASSWORD='%s'\nMT5_SERVER=%s\nMT5_EXPECT_SERVER=%s\n" "$LOGIN" "$PW" "$ADDR" "$SRV" >"$tmp/good.env"
e2e E2E_ENV="$tmp/good.env" -- --account --transport nats-ws
same "env: from E2E_ENV: exit 0" "$RC" 0
has "env: from E2E_ENV: PASS" "$OUTPUT" "PASS nats-ws (account <login> on $SRV)"
hasnt "env: from E2E_ENV: password not printed" "$OUTPUT" "$PW"
hasnt "env: from E2E_ENV: login not printed" "$OUTPUT" "$LOGIN"
printf 'MT5_LOGIN=111111\nMT5_PASSWORD=x\nMT5_SERVER=y\n' >"$tmp/other.env"
e2e "${ACC[@]}" E2E_ENV="$tmp/other.env" -- --account --transport nats-ws
same "env: all set: the file is not read (probe saw the environment's login)" "$(head -1 "$F/probe-env")" "login=$LOGIN password="
printf 'MT5_LOGIN=111111\nMT5_PASSWORD=%s\nMT5_SERVER=%s\n' "$PW" "$ADDR" >"$tmp/part.env"
e2e MT5_LOGIN=$LOGIN MT5_EXPECT_SERVER=$SRV E2E_ENV="$tmp/part.env" -- --account --transport nats-ws
same "env: partly set: the environment wins over the file" "$(head -1 "$F/probe-env")" "login=$LOGIN password="
same "env: partly set: the rest comes from the file (exit)" "$RC" 0
printf 'MT5_LOGIN=%s\nMT5_PASSWORD=$(touch %s/ran)Secret99\n' "$LOGIN" "$tmp" >"$tmp/bad.env"
e2e E2E_ENV="$tmp/bad.env" -- --account --transport nats-ws
same "env: unsafe E2E_ENV: exit 11" "$RC" 11
has "env: unsafe E2E_ENV: names the key" "$OUTPUT" "unsafe value for MT5_PASSWORD"
hasnt "env: unsafe E2E_ENV: value not printed" "$OUTPUT" "Secret99"
[ ! -e "$tmp/ran" ] && ok "env: unsafe E2E_ENV: nothing in it ran" || bad "env: unsafe E2E_ENV: nothing in it ran" "the command substitution ran"
# goldrec-e2e.sh's preflight (scripts/lib/live.sh): a server name without a route.
e2e MT5_LOGIN=$LOGIN MT5_PASSWORD=$PW MT5_SERVER=$SRV -- --account --transport nats-ws
same "preflight: a server name without servers.dat: no_route rc 13" "$RC" 13
has "preflight: no_route reason" "$OUTPUT" "FAIL reason=no_route: MT5_SERVER is a name and no servers.dat lists it"
same "preflight: no container started" "$(grep -c . "$F/runs")" 0

# --- MT5_LOGIN with leading zeros: the canonical login everywhere -------------------------
e2e MT5_LOGIN=0$LOGIN MT5_PASSWORD=$PW MT5_SERVER=$ADDR MT5_EXPECT_SERVER=$SRV -- --account --transport nats-ws
same "leading zeros: PASS, exit 0" "$RC" 0
hasnt "leading zeros: no digits of the login in any output line" "$OUTPUT" "$LOGIN"
has "leading zeros: the terminal's line is masked" "$OUTPUT" "logging in as <login>"

# --- xtrace: the trace would print MT5_PASSWORD -------------------------------------------
e2e "${ACC[@]}" SHELLOPTS=xtrace -- --account --transport nats-ws
same "xtrace: exit 2" "$RC" 2
has "xtrace: refused with the reason" "$OUTPUT" "--account does not run under set -x"
hasnt "xtrace: password not printed" "$OUTPUT" "$PW"

# --- a full run: users.conf, argv, masking, PASS --------------------------------------
e2e "${ACC[@]}" -- --account --transport nats-ws,nats-tcp
same "pass: exit 0" "$RC" 0
has "pass: nats-ws PASS names the transport, login masked" "$OUTPUT" "[e2e] PASS nats-ws (account <login> on $SRV): live: ok login=<login> server=\"$SRV\" node=<login> transport=nats-ws"
has "pass: nats-tcp PASS" "$OUTPUT" "[e2e] PASS nats-tcp (account <login> on $SRV): live: ok login=<login> server=\"$SRV\" node=<login> transport=nats-tcp"
has "pass: nats-ws saw the read-only title" "$OUTPUT" "[e2e] nats-ws: window title names $SRV, Read Only ("
has "pass: nats-tcp saw the read-only title" "$OUTPUT" "[e2e] nats-tcp: window title names $SRV, Read Only ("
hasnt "masking: the login is in no output line" "$OUTPUT" "$LOGIN"
has "masking: the terminal's own line is masked too" "$OUTPUT" "logging in as <login>"
uc=$(cat "$tmp/out/users.conf" 2>/dev/null)
has "users.conf: node default's user" "$uc" "{user: ea-default, password: \$NATS_EA_PASS_default, permissions: {"
has "users.conf: the login's node's user, same shape" "$uc" "{user: ea-$LOGIN, password: \$NATS_EA_PASS_$LOGIN, permissions: {"
has "users.conf: the login's node publishes its own hello" "$uc" "publish = [\"gomql5.hello.$LOGIN\", \"gomql5.bye.$LOGIN\", \"gomql5.$LOGIN.evt.>\"]"
same "users.conf: two EA users" "$(grep -c '{user: ea-' <<<"$uc")" 2
nm=$(cat "$F/names")
has "nats server: the EA password of node default by name" "$nm" "acctstub-nats-ws-nats got NATS_EA_PASS_default"
has "nats server: the EA password of the login's node by name" "$nm" "acctstub-nats-ws-nats got NATS_EA_PASS_$LOGIN"
pws=$(grep -F 'acctstub-nats-ws-nats got NATS_EA_PASS_' "$F/names" | wc -l)
same "nats server: both EA users get the one EA password" "$(sed -n '1,2p' "$F/secrets" | sort -u | wc -l)/$pws" "1/2"
for n in MT5_LOGIN MT5_PASSWORD MT5_SERVER; do has "terminal: gets $n by name" "$nm" "acctstub-nats-ws-mt5 got $n"; done
same "probe: MT5_LOGIN in its environment, MT5_PASSWORD not" "$(head -1 "$F/probe-env")" "login=$LOGIN password="
has "probe: -live with the expected server and budget" "$(grep '^probe ' "$F/argv" | head -1)" "-live -expect-server $SRV -live-budget 60s -live-dir "
has "probe: -live asks for 3 fresh ticks (goldrec's --require-live floor)" "$(grep '^probe ' "$F/argv" | head -1)" "-live-fresh 3"
printf '%s\n' "$PW" "$LOGIN" >>"$F/secrets"
leaked=""
while IFS= read -r s; do
  [ -n "$s" ] || continue
  if grep -qF -- "$s" "$F/argv"; then leaked="$leaked $(grep -cF -- "$s" "$F/argv")x"; fi
done <"$F/secrets"
if [ -z "$leaked" ]; then ok "argv: no secret in any of $(wc -l <"$F/argv") commands ($(sort -u "$F/secrets" | grep -c .) secrets: MT5_PASSWORD, MT5_LOGIN, NATS passwords)"
else bad "argv: no secret in any argv" "found$leaked: $(grep -F -e "$LOGIN" -e "$PW" "$F/argv" | head -2 | sed "s/$LOGIN/<L>/g; s/$PW/<P>/g" | tr '\n' '|')"; fi

# --- PASS needs login, server, node and a live tick -----------------------------------
for c in "login|names login '424242', not MT5_LOGIN" "server|names server 'Other-Server', not the expected $SRV" \
  "node|names node '777001', want <login>" "nolive|probe: FAIL live: no live EURUSD tick within"; do
  e2e "${ACC[@]}" "FAKE_LIVE=${c%%|*}" -- --account --transport nats-ws
  same "verdict: ${c%%|*} mismatch: exit 1" "$RC" 1
  has "verdict: ${c%%|*} mismatch: FAIL line" "$OUTPUT" "[e2e] FAIL nats-ws: "
  has "verdict: ${c%%|*} mismatch: reason" "$OUTPUT" "${c#*|}"
  hasnt "verdict: ${c%%|*} mismatch: no PASS" "$OUTPUT" "PASS nats-ws"
done
e2e "${ACC[@]}" GOBRIDGE_NODE=rig-1 -- --account --transport nats-ws
same "GOBRIDGE_NODE: the live line must name it (fake says <login>): exit 1" "$RC" 1
has "GOBRIDGE_NODE: reason" "$OUTPUT" "names node '<login>', want rig-1"
same "GOBRIDGE_NODE: users.conf has that node only" "$(grep -o 'user: ea-[^,]*' "$tmp/out/users.conf" | tr '\n' ' ')" "user: ea-rig-1 "
has "GOBRIDGE_NODE: probe -expect-node" "$(grep '^probe ' "$F/argv" | head -1)" "-expect-node rig-1"
e2e "${ACC[@]}" -- --account --transport direct
same "direct: exit 0" "$RC" 0
has "direct: PASS, node -" "$OUTPUT" "PASS direct (account <login> on $SRV): live: ok login=<login> server=\"$SRV\" node=- transport=direct"
e2e "${ACC[@]}" -- --account --transport nats-ws --check large,reconnect
same "--check large,reconnect with --account: accepted (exit 0)" "$RC" 0
has "--check large,reconnect: probe asked for them" "$(grep '^probe ' "$F/argv" | head -1)" "-checks large,reconnect"
has "--check large,reconnect: their lines under the PASS" "$OUTPUT" "[e2e]       reconnect: ok node=<login> "

# --- the read-only guard (L3, rc 31): the investor password only ------------------------
# A title without Read Only: the master password logged in. Stops at once, whatever the
# probe says (it would pass here), and no other transport starts.
for lv in ok hang; do
  e2e "${ACC[@]}" FAKE_LIVE=$lv FAKE_TITLE="$LOGIN - $SRV: Demo Account - Hedge - Broker Ltd" -- --account --transport nats-ws,nats-tcp
  same "not read-only ($lv): exit 31" "$RC" 31
  has "not read-only ($lv): reason, title quoted, login masked" "$OUTPUT" "[e2e] FAIL nats-ws: reason=not_read_only: the window title lacks 'Read Only': <login> - $SRV: Demo Account - Hedge - Broker Ltd; "
  has "not read-only ($lv): says it stopped" "$OUTPUT" "stopped: the terminal is logged in without Read Only (not the investor password); no other transport is started and nothing is retried"
  same "not read-only ($lv): one terminal started, nats-tcp never" "$(cat "$F/runs")" "run-terminal acctstub-nats-ws-mt5"
  hasnt "not read-only ($lv): no PASS" "$OUTPUT" "PASS"
  hasnt "not read-only ($lv): nats-tcp never mentioned" "$OUTPUT" "nats-tcp"
  hasnt "not read-only ($lv): masking holds in the title message" "$OUTPUT" "$LOGIN"
done
# The title is masked as a whole number only (title_holds, then the output filter): a
# longer number holding the login's digits, here in the company name, stays as it is.
e2e "${ACC[@]}" FAKE_TITLE="$LOGIN - $SRV: Demo Account - Hedge - Broker ${LOGIN}9 Ltd" -- --account --transport nats-ws
same "not read-only, number in the company: exit 31" "$RC" 31
has "not read-only, number in the company: only the login masked" "$OUTPUT" "reason=not_read_only: the window title lacks 'Read Only': <login> - $SRV: Demo Account - Hedge - Broker ${LOGIN}9 Ltd; "
# The words without the phrase are not Read Only (a guard widened to *Read* or *Only*
# would pass these).
# "Read Only" outside the mode segment (the one right after "<type> Account - ")
# is not Read Only either: here it is only in the company name.
for ttl in "$LOGIN - $SRV: Demo Account - Hedge - Ready Only Ltd" "$LOGIN - $SRV: Demo Account - Read-Only - Hedge - Broker Ltd" "$LOGIN - $SRV: Demo Account - Hedge - Read Only Markets Ltd"; do
  e2e "${ACC[@]}" FAKE_TITLE="$ttl" -- --account --transport nats-ws,nats-tcp
  same "not read-only (${ttl#*Account - }): exit 31" "$RC" 31
  has "not read-only (${ttl#*Account - }): reason" "$OUTPUT" "reason=not_read_only: the window title lacks 'Read Only': <login> - $SRV: Demo Account - ${ttl#*Account - }"
  hasnt "not read-only (${ttl#*Account - }): no PASS" "$OUTPUT" "PASS"
done
# The title is read on every poll and once more at PASS: Read Only at the first read
# and not later (a master-password login made meanwhile) is no PASS.
e2e "${ACC[@]}" FAKE_TITLE_LATER="$LOGIN - $SRV: Demo Account - Hedge - Broker Ltd" -- --account --transport nats-ws,nats-tcp
same "read-only, then not: exit 31" "$RC" 31
has "read-only, then not: reason quotes the later title" "$OUTPUT" "[e2e] FAIL nats-ws: reason=not_read_only: the window title lacks 'Read Only': <login> - $SRV: Demo Account - Hedge - Broker Ltd; "
hasnt "read-only, then not: no PASS" "$OUTPUT" "PASS"
same "read-only, then not: nats-tcp never started" "$(cat "$F/runs")" "run-terminal acctstub-nats-ws-mt5"
reads=$(grep -c . "$F/title-reads" 2>/dev/null)
[ "${reads:-0}" -ge 2 ] && ok "read-only, then not: the title was read again ($reads reads)" || bad "read-only, then not: the title was read again" "${reads:-0} reads"
# The read before the PASS (after the evidence, the container still running) is the
# guard's last word: a title that loses Read Only only then is no PASS either.
e2e "${ACC[@]}" FAKE_TITLE_AT_PASS="$LOGIN - $SRV: Demo Account - Hedge - Broker Ltd" -- --account --transport nats-ws,nats-tcp
same "not read-only at PASS: exit 31" "$RC" 31
has "not read-only at PASS: reason" "$OUTPUT" "[e2e] FAIL nats-ws: reason=not_read_only: the window title lacks 'Read Only': <login> - $SRV: Demo Account - Hedge - Broker Ltd; at PASS, "
hasnt "not read-only at PASS: no PASS" "$OUTPUT" "PASS nats"
same "not read-only at PASS: nats-tcp never started" "$(cat "$F/runs")" "run-terminal acctstub-nats-ws-mt5"
e2e "${ACC[@]}" FAKE_TITLE_AT_PASS="MetaTrader 5 - Netting" -- --account --transport nats-ws,nats-tcp
same "title gone at PASS: exit 1" "$RC" 1
has "title gone at PASS: reason" "$OUTPUT" "[e2e] FAIL nats-ws: at PASS the window title no longer names $SRV as an account (L3, read-only guard); title: MetaTrader 5 - Netting"
hasnt "title gone at PASS: no PASS" "$OUTPUT" "PASS nats"
# A title that holds only after a slow read, past the live budget, is too late; a read
# that stalls is cut off (title_holds' timeout) instead of holding the poll.
e2e "${ACC[@]}" FAKE_EXEC_SLEEP=4 -- --account --transport nats-ws,nats-tcp --live-budget 2 --timeout 60
same "slow title read past the budget: exit 1" "$RC" 1
has "slow title read past the budget: reason" "$OUTPUT" "[e2e] FAIL nats-ws: no window title naming $SRV as an account (L3, read-only guard) within the 2s live budget; title: <login> - $SRV: Demo Account - Read Only - Hedge - Broker Ltd"
hasnt "slow title read past the budget: no PASS" "$OUTPUT" "PASS"
t0=$SECONDS
e2e "${ACC[@]}" FAKE_EXEC_SLEEP=30 -- --account --transport nats-ws,nats-tcp --live-budget 2 --timeout 60
same "stalled title read: exit 1" "$RC" 1
has "stalled title read: reason, nothing readable" "$OUTPUT" "[e2e] FAIL nats-ws: no window title naming $SRV as an account (L3, read-only guard) within the 2s live budget; title: nothing readable"
hasnt "stalled title read: no PASS" "$OUTPUT" "PASS"
[ $((SECONDS - t0)) -lt 30 ] && ok "stalled title read: cut off ($((SECONDS - t0))s)" || bad "stalled title read: cut off" "took $((SECONDS - t0))s"
# The title must name the expected server as an account within the live budget, else FAIL
# (never a silent PASS), and the run stops there.
for c in "MetaTrader 5 - Netting|MetaTrader 5 - Netting" "|nothing readable" \
  "$LOGIN - Other-Server: Demo Account - Read Only - Hedge|<login> - Other-Server: Demo Account - Read Only - Hedge"; do
  e2e "${ACC[@]}" FAKE_TITLE="${c%%|*}" -- --account --transport nats-ws,nats-tcp --live-budget 1
  same "no title within budget (${c#*|}): exit 1" "$RC" 1
  has "no title within budget (${c#*|}): FAIL line" "$OUTPUT" "[e2e] FAIL nats-ws: no window title naming $SRV as an account (L3, read-only guard) within the 1s live budget; title: ${c#*|}"
  hasnt "no title within budget (${c#*|}): no PASS" "$OUTPUT" "PASS"
  same "no title within budget (${c#*|}): nats-tcp never started" "$(cat "$F/runs")" "run-terminal acctstub-nats-ws-mt5"
  hasnt "no title within budget (${c#*|}): masked" "$OUTPUT" "$LOGIN"
done

# --- a rejected login stops everything ---------------------------------------------------
JOURNAL=$(printf 'CS\t0\t10:00:03.000\tNetwork\t'"'"'%s'"'"': authorization on %s failed (Invalid account)' "$LOGIN" "$ADDR")
e2e "${ACC[@]}" FAKE_LIVE=hang -- --account --transport nats-ws,nats-tcp
same "rejected: exit 23" "$RC" 23
has "rejected: auth_rejected reason, login masked" "$OUTPUT" "FAIL nats-ws: reason=auth_rejected: $ADDR rejected the login (journal: '<login>': authorization on"
has "rejected: says it stopped" "$OUTPUT" "stopped: the broker rejected the login; no other transport is started"
same "rejected: one terminal started, nats-tcp never" "$(cat "$F/runs")" "run-terminal acctstub-nats-ws-mt5"
hasnt "rejected: no summary of further transports" "$OUTPUT" "nats-tcp"
hasnt "rejected: masked" "$OUTPUT" "$LOGIN"
JOURNAL=$(printf 'CS\t0\t10:00:03.000\tNetwork\t'"'"'%s'"'"': authorization on MetaQuotes-Demo failed (Invalid account)' "$LOGIN")
e2e "${ACC[@]}" FAKE_LIVE=nolive -- --account --transport nats-ws,nats-tcp
same "fallback + failed transport: exit 22" "$RC" 22
has "fallback: reason" "$OUTPUT" "FAIL nats-ws: reason=fallback_server: the terminal fell back to MetaQuotes-Demo"
same "fallback: nats-tcp never started" "$(cat "$F/runs")" "run-terminal acctstub-nats-ws-mt5"
JOURNAL=""

# --- a failure stops the run, even when the journal cannot name the rejection ---------------
# E1: the journal names the expected server, MT5_SERVER is address:port (login_failure's
# address form does not look for it). E2: the journal cannot be read at all.
JOURNAL=$(printf 'CS\t0\t10:00:03.000\tNetwork\t'"'"'%s'"'"': authorization on %s failed (Invalid account)' "$LOGIN" "$SRV")
e2e "${ACC[@]}" FAKE_LIVE=nolive -- --account --transport nats-ws,nats-tcp
[ "$RC" != 0 ] && ok "E1 named server: exit non-zero" || bad "E1 named server: exit non-zero" "rc=$RC"
same "E1 named server: nats-tcp never started" "$(cat "$F/runs")" "run-terminal acctstub-nats-ws-mt5"
same "E1 named server: the rejection is classified (exit 23)" "$RC" 23
has "E1 named server: reason names the expected server" "$OUTPUT" "FAIL nats-ws: reason=auth_rejected: $SRV rejected the login"
JOURNAL=$(printf 'CS\t0\t10:00:03.000\tNetwork\t'"'"'%s'"'"': authorization on %s failed (Invalid account)' "$LOGIN" "$ADDR")
e2e "${ACC[@]}" FAKE_LIVE=nolive FAKE_EXEC_FAIL=1 -- --account --transport nats-ws,nats-tcp
[ "$RC" != 0 ] && ok "E2 unreadable journal: exit non-zero" || bad "E2 unreadable journal: exit non-zero" "rc=$RC"
same "E2 unreadable journal: nats-tcp never started" "$(cat "$F/runs")" "run-terminal acctstub-nats-ws-mt5"
has "E2 unreadable journal: says it stopped" "$OUTPUT" "stopped: --account starts no further transport after a failure"
JOURNAL=""

exit $fail
