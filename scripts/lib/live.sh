#!/bin/bash
# scripts/lib/live.sh - the broker-account checks scripts/goldrec-e2e.sh
# (--require-live) and scripts/e2e.sh (--account) share: the route to a named
# server (servers.dat, --state and its verified marker), the expected server,
# the image's freshness, broker reachability, the journal's signs of a
# rejected login, the window title (L3) and its read-only guard (rc 31), and
# the login's masking. Sourced, never run.
#
# The caller defines:
#   say MSG                 print one line of progress
#   live_fail REASON RC MSG print the failure and exit RC (never returns)
# and sets, where a function says so: MT5_LOGIN MT5_PASSWORD MT5_SERVER
# (MT5_EXPECT_SERVER), SERVERS_DAT, STATE_DIR, OUT, IMAGE, EXPECT_SERVER, NAME.
# Messages name variables, never values.

# How to give the terminal a route to a named server (no_route, login_failure).
SERVERS_DAT_HINT="provide a servers.dat that lists it (MT5_SERVERS_DAT=/path/to/servers.dat, copied from a desktop MT5 that has logged in to the broker once: File > Open Data Folder > config/servers.dat) or set MT5_SERVER=address:port"

# mask_login TEXT: TEXT with MT5_LOGIN replaced by <login> (goldrec-e2e.sh's
# window title, e2e.sh's and goldrec-e2e.sh's output), and a numeric login
# without its leading zeros too (recorder JSON, the EA's node). A numeric login
# matches only as a whole digit run, as in scripts/session-redact.pl: a longer
# run holding it (time_msc, a price, a volume) is another number and stays as
# it is; "login=N", "N - Server:", "node=N" and NATS_EA_PASS_N are masked.
# A non-numeric login is replaced wherever it occurs. Unchanged when MT5_LOGIN
# is empty. Bytewise (LC_ALL=C): a line that is not valid in the caller's
# locale is masked all the same.
mask_login() {
  local s=$1 out="" run bare LC_ALL=C
  if [ -z "${MT5_LOGIN:-}" ]; then printf '%s\n' "$s"; return 0; fi
  if [[ ! "$MT5_LOGIN" =~ ^[0-9]+$ ]]; then printf '%s\n' "${s//"$MT5_LOGIN"/<login>}"; return 0; fi
  bare=${MT5_LOGIN#"${MT5_LOGIN%%[1-9]*}"}
  # Shorter than 3 digits it would match ordinary numbers (session-redact.pl's rule).
  [ ${#bare} -ge 3 ] || bare=$MT5_LOGIN
  # bare is a substring of MT5_LOGIN: a line without it holds neither.
  if [[ "$s" == *"$bare"* ]]; then
    while [[ "$s" =~ ^([^0-9]*)([0-9]+)(.*)$ ]]; do
      run=${BASH_REMATCH[2]}
      out+=${BASH_REMATCH[1]}
      if [ "$run" = "$MT5_LOGIN" ] || [ "$run" = "$bare" ]; then out+='<login>'; else out+=$run; fi
      s=${BASH_REMATCH[3]}
    done
  fi
  printf '%s\n' "$out$s"
}
# mask_login_stream: mask_login on every line of stdin (a last line without
# its newline included), as it comes.
mask_login_stream() {
  local l
  while IFS= read -r l || [ -n "$l" ]; do mask_login "$l"; done
}

# title_holds [CONTAINER]: L3, from the terminal itself and not from the RPC: the
# main window's title names the expected server and says it is an account (shapes:
# docker/mt5/lib.sh). CONTAINER defaults to NAME (goldrec-e2e.sh's terminal).
# Read only: no click, no UI lock. MAIN_TITLE keeps it, without the login, for
# messages (empty when unreadable). The read gives up after TITLE_READ_TIMEOUT
# seconds: a stalled docker exec reads as unreadable, never as a late hold, and
# never holds up the caller's poll. (read -t on a process substitution, not
# timeout(1): the tests stub scripts/mt5ctl.sh as a shell function.)
MAIN_TITLE=""
TITLE_READ_TIMEOUT=10
title_holds() {
  local fd
  exec {fd}< <(scripts/mt5ctl.sh -c "${1:-$NAME}" exec 'w=$(ui_main_window) && xdotool getwindowname "$w"' 2>/dev/null)
  # rc > 128: timed out (a partial read is dropped); else EOF, MAIN_TITLE as read.
  IFS= read -r -t "$TITLE_READ_TIMEOUT" -u "$fd" MAIN_TITLE || { [ $? -le 128 ] || MAIN_TITLE=""; }
  exec {fd}<&-
  MAIN_TITLE=$(mask_login "$MAIN_TITLE")
  [[ "$MAIN_TITLE" == *"$EXPECT_SERVER"* && "$MAIN_TITLE" == *" Account - "* ]]
}
# title_read_only: the read-only guard (decision 2026-11-05: live runs log in with
# the investor password only, never the master password). The title title_holds
# read says Read Only, which the terminal shows under the investor password (E1).
title_read_only() {
  # "<login> - <server>: <type> Account - <mode> - …": the mode segment, the one
  # right after "<type> Account - ", must be exactly "Read Only" (build 6368:
  # "… Demo Account - Read Only - Hedge - <company> …"). The phrase elsewhere,
  # e.g. in the company name, does not count.
  local rest=${MAIN_TITLE#*: } acct mode
  [ "$rest" != "$MAIN_TITLE" ] || return 1
  acct=${rest%% - *}
  case $acct in *' Account') ;; *) return 1 ;; esac
  mode=${rest#"$acct - "}
  mode=${mode%% - *}
  [ "$mode" = 'Read Only' ]
}
# READ_ONLY_LACK: the start of the not_read_only message (both callers).
READ_ONLY_LACK="the window title lacks 'Read Only'"
# read_only_guard EL: live_fail not_read_only 31 unless title_read_only; EL is
# the seconds since the container started.
read_only_guard() {
  title_read_only || live_fail not_read_only 31 "$READ_ONLY_LACK: $MAIN_TITLE; ${1}s since the container started"
}

# image_id: the image's ID, short; fails when there is no such image.
image_id() { docker image inspect -f '{{.Id}}' "$IMAGE" 2>/dev/null | sed 's/^sha256://' | cut -c1-12; }
# sh -c program, on the host and in the image: a hash of the mql5 tree $1 and the
# files $2 and $3. Contents and relative names only: mtimes mean nothing in a zip
# extraction.
CONTENT_HASH='{ (cd "$1" && find . -type f | LC_ALL=C sort | while IFS= read -r f; do sha256sum "$f"; done); sha256sum <"$2"; sha256sum <"$3"; } | sha256sum | cut -d" " -f1'
# state_verified SERVER: the --state servers.dat exists and is the one a PASS verified
# for SERVER: the marker holds exactly that server and that file's sha256.
state_verified() {
  local dat=$STATE_DIR/servers.dat
  [ -n "$STATE_DIR" ] && [ -s "$dat" ] || return 1
  [ "$(cat "$dat.verified" 2>/dev/null)" = "server=$1"$'\n'"sha256=$(sha256sum <"$dat" | cut -d' ' -f1)" ]
}
# check_state_route: a name with no explicit --servers-dat needs the --state copy,
# and that copy counts only when state_verified says so: a failed run never writes
# to --state, but an older file or a hand-made one must not pass as verified.
check_state_route() {
  [ -n "$STATE_DIR" ] && [ -s "$STATE_DIR/servers.dat" ] || live_fail no_route 13 "MT5_SERVER is a name and no servers.dat lists it: $SERVERS_DAT_HINT"
  state_verified "$EXPECT_SERVER" ||
    live_fail route_unverified 14 "the --state servers.dat has no servers.dat.verified marker for this server and this file: pass the file with --servers-dat (MT5_SERVERS_DAT), or get one PASS"
}
# seed_state [RUNDIR]: the run's own copy of the --state servers.dat (RUNDIR, default
# OUT/state, mounted as the terminal's GOMQL5_STATE_DIR) starts as the verified file
# or not at all.
seed_state() {
  local want=${EXPECT_SERVER:-${MT5_SERVER:-}} # EXPECT_SERVER is set by --require-live only
  local run=${1:-$OUT/state}
  mkdir -p "$run"
  if state_verified "$want"; then
    cp "$STATE_DIR/servers.dat" "$run/servers.dat"
    say "state: seeded from the verified $STATE_DIR/servers.dat"
  else
    say "state: no verified servers.dat in $STATE_DIR: the terminal starts without a saved route"
  fi
}
# promote_state [RUNDIR]: after a LIVE PASS and the terminal's stop (its final save is
# in RUNDIR, default OUT/state, by then): the run's servers.dat becomes the --state
# copy, and the marker names EXPECT_SERVER and that file's hash. The marker goes
# first, so a crash leaves the state unverified rather than wrong.
promote_state() {
  local run=${1:-$OUT/state}
  if [ ! -s "$run/servers.dat" ]; then say "state: the terminal saved no servers.dat; $STATE_DIR not changed"; return 0; fi
  # Every step is checked: a failure leaves the marker absent, so the old file is never certified.
  mkdir -p "$STATE_DIR" || { say "state: cannot create $STATE_DIR; not promoted"; return 0; }
  rm -f "$STATE_DIR/servers.dat.verified" || { say "state: cannot clear the marker; $STATE_DIR not promoted"; return 0; }
  cp "$run/servers.dat" "$STATE_DIR/servers.dat.gomql5-tmp" && mv -f "$STATE_DIR/servers.dat.gomql5-tmp" "$STATE_DIR/servers.dat" || {
    rm -f "$STATE_DIR/servers.dat.gomql5-tmp"
    say "state: promotion failed; $STATE_DIR stays unverified"
    return 0
  }
  printf 'server=%s\nsha256=%s\n' "$EXPECT_SERVER" "$(sha256sum <"$STATE_DIR/servers.dat" | cut -d' ' -f1)" >"$STATE_DIR/servers.dat.verified" || {
    rm -f "$STATE_DIR/servers.dat.verified"
    say "state: cannot write the marker; $STATE_DIR stays unverified"
    return 0
  }
  say "state: promoted to $STATE_DIR/servers.dat, verified for $EXPECT_SERVER (sha256 $(sha256sum <"$STATE_DIR/servers.dat" | cut -c1-12))"
}
# live_preflight_env OPTION: the account's variables, the expected server and
# the route to it; OPTION names the caller's flag in the env_missing message.
# Sets EXPECT_SERVER.
live_preflight_env() {
  local v missing=""
  for v in MT5_LOGIN MT5_PASSWORD MT5_SERVER; do [ -n "${!v:-}" ] || missing+=" $v"; done
  [ -z "$missing" ] || live_fail env_missing 10 "$1 needs$missing"
  EXPECT_SERVER=${MT5_EXPECT_SERVER:-}
  if [ -z "$EXPECT_SERVER" ]; then
    case $MT5_SERVER in
      *:*) live_fail expect_server_missing 12 "MT5_SERVER is address:port: set MT5_EXPECT_SERVER to the server on the broker's account email" ;;
      *) EXPECT_SERVER=$MT5_SERVER ;;
    esac
  fi
  case $EXPECT_SERVER in
    MetaQuotes-*) live_fail expect_server_missing 12 "the expected server (MT5_EXPECT_SERVER, default MT5_SERVER) is a MetaQuotes-* server, the terminal's own fallback: a PASS would prove nothing" ;;
  esac
  [ -z "$SERVERS_DAT" ] || [ -s "$SERVERS_DAT" ] || live_fail no_route 13 "the --servers-dat file is missing or empty: $SERVERS_DAT_HINT"
  case $MT5_SERVER in
    *:*) ;; # the address is the route
    *) [ -n "$SERVERS_DAT" ] || check_state_route ;;
  esac
}
# live_preflight_port PORT: another terminal on this port would take the EA's
# connection and supply the ticks. Only host networking reaches 127.0.0.1:PORT,
# so a bridged container is no conflict. The grep's output is discarded: the
# other container's env never reaches the log.
live_preflight_port() {
  local c
  for c in $(docker ps -q --filter label=org.gomql5.role=mt5 2>/dev/null); do
    [ "$(docker inspect -f '{{.HostConfig.NetworkMode}}' "$c" 2>/dev/null)" = host ] || continue
    if docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$c" 2>/dev/null | grep -Fxq "GOBRIDGE_PORT=$1"; then
      live_fail terminal_running 17 "container $c already runs an EA for port $1: stop it or use --port"
    fi
  done
}
# live_preflight_image: IMAGE exists and holds the local mql5/,
# docker/mt5/lib.sh and docker/mt5/entrypoint.sh.
live_preflight_image() {
  local id want got
  id=$(image_id) || live_fail image_stale 15 "$IMAGE missing (scripts/e2e.sh --build)"
  say "preflight: image $IMAGE id=${id:-?}"
  want=$(sh -c "$CONTENT_HASH" sh mql5 docker/mt5/lib.sh docker/mt5/entrypoint.sh)
  got=$(docker run --rm --entrypoint sh "$IMAGE" -c "$CONTENT_HASH" sh /opt/gobridge/mql5 /usr/local/lib/gomql5/lib.sh /usr/local/bin/entrypoint.sh 2>/dev/null) || got=""
  [ -n "$want" ] && [ "$want" = "$got" ] || live_fail image_stale 15 "$IMAGE does not hold the local mql5/, docker/mt5/lib.sh and docker/mt5/entrypoint.sh (scripts/e2e.sh --build)"
}
# live_preflight_broker: an address:port in MT5_SERVER answers a TCP connect.
live_preflight_broker() {
  case $MT5_SERVER in
    *:*) timeout 5 bash -c 'exec 3<>"/dev/tcp/$0/$1"' "${MT5_SERVER%:*}" "${MT5_SERVER##*:}" 2>/dev/null ||
      live_fail broker_unreachable 16 "no TCP connection within 5 s to the address in MT5_SERVER" ;;
  esac
}

# login_failure SERVER [EXPECT] (stdin = terminal journal): print why a config login to
# SERVER cannot succeed and return 0, or return 1 when the journal shows no such
# sign (yet). EXPECT (the expected server name, when SERVER is address:port) is also
# matched for a rejection. Two shapes, both from real runs (testdata/journal-ftmo-wizard.txt):
#   * a server name the terminal doesn't know (not in config/servers.dat) falls
#     back to MetaQuotes-Demo: "authorization on MetaQuotes-Demo failed (Invalid account)";
#   * the server itself rejects the account: "authorization on SERVER failed (...)".
login_failure() {
  local srv=$1 expect=${2:-} net line
  net=$(grep -E $'\tNetwork\t' || true) # (`|| true`: no match is normal under set -euo pipefail)
  # address:port (MT5_SERVER given as an address) is not a name in servers.dat, so servers.dat is no fix for it
  if [[ "$srv" =~ ^[^:]+:[0-9]+$ ]]; then
    if line=$(printf '%s\n' "$net" | grep -F "authorization on $srv failed" | tail -1) && [ -n "$line" ]; then
      echo "$srv rejected the login (journal: ${line##*$'\t'}): check MT5_LOGIN/MT5_PASSWORD and the address:port in MT5_SERVER"
      return 0
    fi
    if [ -n "$expect" ] && line=$(printf '%s\n' "$net" | grep -F "authorization on $expect failed" | tail -1) && [ -n "$line" ]; then
      echo "$expect rejected the login (MT5_SERVER=$srv, journal: ${line##*$'\t'}): check MT5_LOGIN/MT5_PASSWORD and the address:port in MT5_SERVER"
      return 0
    fi
  fi
  if [ "$srv" != MetaQuotes-Demo ] && line=$(printf '%s\n' "$net" | grep -E "(authorization on|authorized on) MetaQuotes-Demo( |$)" | tail -1) && [ -n "$line" ]; then
    if [[ "$srv" =~ ^[^:]+:[0-9]+$ ]]; then
      echo "the terminal fell back to MetaQuotes-Demo for MT5_SERVER=$srv (journal: ${line##*$'\t'}): check the address:port in MT5_SERVER"
    else
      echo "the terminal does not know MT5_SERVER=$srv and fell back to MetaQuotes-Demo (journal: ${line##*$'\t'}): $SERVERS_DAT_HINT"
    fi
    return 0
  fi
  if [ -n "$srv" ] && line=$(printf '%s\n' "$net" | grep -F "authorization on $srv failed" | tail -1) && [ -n "$line" ]; then
    echo "$srv rejected the login (journal: ${line##*$'\t'}): check MT5_LOGIN/MT5_PASSWORD; if they are right, the servers.dat entry for $srv may be stale: $SERVERS_DAT_HINT"
    return 0
  fi
  return 1
}
