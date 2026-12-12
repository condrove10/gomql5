#!/bin/bash
# Slow verdict and title reads must count toward the live/overall deadlines.
# Uses the actual ensure_live/live_check functions and a shared synthetic clock;
# no Docker, credentials, Go build, real waiting, or network is involved.
# An optional script argument permits mutation checks against a scratch copy.
set -uo pipefail
source "$(dirname "$0")/exectmp.sh"  # noexec /tmp: run stubs from an exec-capable TMPDIR
here=$(cd "$(dirname "$0")" && pwd)
script=${1:-$here/../../../scripts/goldrec-e2e.sh}
lib="$(dirname "$script")/lib/live.sh" # sourced by the script: SERVERS_DAT_HINT, login_failure
defs=$(cat "$lib"; sed -n '/^# Live-login phase timings/,/^# collect:/p; /^# wait_until DEADLINE/,/^wait_for()/p; /^# run_events:/,/^say "goldrec on/p' "$script" | grep -v '^say "goldrec on')
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
fail=0
run() {
  local mode=$1 o="$T/$1"
  mkdir -p "$o/data"
  (
    set -euo pipefail
    OUT="$o" DATA="$o/data" CLOCKFILE="$o/clock" CALLFILE="$o/calls"
    echo 0 >"$CLOCKFILE"; echo 0 >"$CALLFILE"
    now() { cat "$CLOCKFILE"; }
    eval "$defs"
    LIVE_BUDGET=60 TIMEOUT=300 POLL=3 NAME=fake SYM=XAUUSD MAX_LAG=60
    MT5_LOGIN=12345678 MT5_PASSWORD=fake MT5_SERVER=FTMO-Demo EXPECT_SERVER=FTMO-Demo
    [ "$mode" != overall ] || TIMEOUT=10
    say() { echo "$*"; }
    show_network() { :; }
    latest_conn() { echo 1; }
    terminal_fatal() { return 1; }
    conn_events() { :; }
    sleep() { echo "$(($(now) + $1))" >"$CLOCKFILE"; }
    scripts/mt5ctl.sh() {
      if [ "$3" = exec ]; then
        [ "$mode" != title ] || echo 61 >"$CLOCKFILE"
        echo '12345678 - FTMO-Demo: Demo Account - Read Only - Hedge'
      fi
    }
    goldrec_check() {
      local calls; calls=$(cat "$CALLFILE"); echo "$((calls+1))" >"$CALLFILE"
      case "$mode" in
        verdict) echo 61 >"$CLOCKFILE" ;;
        boundary) echo 60 >"$CLOCKFILE" ;;
        overall)
          if [ "$calls" = 0 ]; then
            echo 'reason=pending conn=1 records=2 fresh=1/3 waiting=ticks'; return 64
          fi
          echo 11 >"$CLOCKFILE" ;;
      esac
      echo 'reason=ok conn=1 records=4 fresh=3/3 last_tick_age_ms=0 max_lag_ms=0'
    }
    mark_started
    ensure_live 1 3
    echo "ENSURED elapsed=$(now)s first_live_tick=${T_TICK}s"
  ) >"$o/output.txt" 2>&1
  return $?
}
for mode in verdict title overall boundary; do
  run "$mode"; rc=$?
  if [ "$mode" = boundary ]; then
    if [ "$rc" = 0 ] && grep -q 'ENSURED elapsed=60s first_live_tick=60s' "$T/$mode/output.txt"; then
      echo 'ok   an observation verified at the inclusive budget boundary passes'
    else echo "FAIL boundary rc=$rc"; cat "$T/$mode/output.txt"; fail=1; fi
  elif [ "$rc" = 28 ] && grep -q 'FAIL reason=no_fresh_ticks:' "$T/$mode/output.txt" && ! grep -q ENSURED "$T/$mode/output.txt"; then
    echo "ok   slow $mode cannot pass after its deadline"
  else echo "FAIL $mode accepted after deadline rc=$rc"; cat "$T/$mode/output.txt"; fail=1; fi
done
exit "$fail"
