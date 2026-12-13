#!/bin/bash
# session.sh - run a full verification session and write ONE log file plus an
# evidence bundle you can hand back for review.
#
# Usage: scripts/session.sh [STEP...]        (default: all steps, in order)
#
# Steps:
#   env          versions, git revision, disk, docker, which credentials are SET (never their values)
#   check        go vet + go test -race (unit, FakeEA mock, seed corpora of the fuzz targets)
#   shell        docker/mt5/test/*_test.sh
#   fuzz         every Go fuzz target for $FUZZTIME (default 20s) each
#   image        build gomql5/mt5:local (proxy/CA/mirror settings from the environment)
#   probe-net    host egress: Myfxbook API (unauthenticated), MetaQuotes site, the MT5 server name
#   probe-api    goldrec -source api -once        (needs MYFXBOOK_EMAIL/MYFXBOOK_PASSWORD; else skipped)
#   e2e          scripts/e2e.sh --transport nats-ws,direct (bridge smoke test: NATS, the
#                default and preferred transport, then direct, which stays covered)
#   e2e-goldrec  scripts/goldrec-e2e.sh --transport nats-ws,direct on $BROKER_SYMBOL with a restart
#                (pipeline; works without an account)
#   e2e-live     scripts/goldrec-e2e.sh --require-live --transport nats-ws,direct on
#                $BROKER_SYMBOL with a restart (the recorder live over NATS, then direct;
#                a failure stops the list)
#   e2e-live-nats  scripts/e2e.sh --account --transport nats-ws,nats-tcp on $BROKER_SYMBOL:
#                the EA ends on the login's node and a live tick arrives within
#                LIVE_BUDGET s, per transport
#                The two live steps need MT5_LOGIN/MT5_PASSWORD/MT5_SERVER: SKIP in the
#                default run, FAIL rc 10 when named on the command line.
#
# Credentials come from the environment, or from the file $E2E_ENV (default
# .env, never committed). Use the account's READ-ONLY (investor) password: the
# recorder only needs quotes. Every secret value is replaced by [REDACTED] in
# the log, and the bundle is scanned for leftovers before it is written. The
# login is printed as <login> (the output and the log only).
#
# Output: session-out/<timestamp>/session.log, plus every step's evidence
# directory, and session-out/<timestamp>.tar.gz. Steps keep going after a
# failure; the summary at the end lists PASS/FAIL/SKIP per step.
#
# Settings: MT5_SERVERS_DAT (host path to a servers.dat that knows the broker:
# a desktop MT5's File > Open Data Folder > config/servers.dat; not needed when
# MT5_SERVER is address:port), FUZZTIME, BROKER_SYMBOL (BTCUSD: trades 24/7, so
# the live check never hits a closed market; XAUUSD for gold hours),
# POSITIONING_SOURCE (replay | api), E2E_TIMEOUT (600), LIVE_BUDGET (60: e2e-live
# fails unless the first live tick arrives within this many seconds of the
# terminal container starting, before and after the restart),
# plus e2e.sh's E2E_CA_CERT, HTTPS_PROXY, BASE_IMAGE, GO_IMAGE.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
ROOT=$(pwd)
# The log filter below runs as a pipeline; without it the session dies with rc 141.
if [ ! -r "$ROOT/scripts/session-redact.pl" ]; then
  echo "FAIL reason=redactor_missing: $ROOT/scripts/session-redact.pl is not readable; nothing ran" >&2
  exit 18
fi

E2E_ENV="${E2E_ENV:-.env}"
# C13: lint before sourcing, so no unsafe line in the file ever runs (rc 11)
if ! bash "$ROOT/scripts/envlint.sh" "$E2E_ENV"; then
  echo "FAIL reason=env_unsafe: $E2E_ENV has a line the shell would run (key above); nothing ran" >&2
  exit 11
fi
if [ -f "$E2E_ENV" ]; then
  set -a
  # shellcheck disable=SC1090
  . "$E2E_ENV"
  set +a
fi
FUZZTIME="${FUZZTIME:-20s}"
BROKER_SYMBOL="${BROKER_SYMBOL:-BTCUSD}"
POSITIONING_SOURCE="${POSITIONING_SOURCE:-replay}"
E2E_TIMEOUT="${E2E_TIMEOUT:-600}"
LIVE_BUDGET="${LIVE_BUDGET:-60}"

# A noexec /tmp breaks `go test`; see scripts/gotmpdir.sh.
GOTMPDIR="$(bash scripts/gotmpdir.sh)"
if [ -n "$GOTMPDIR" ]; then export GOTMPDIR; else unset GOTMPDIR; fi

TS=$(date -u +%Y%m%dT%H%M%SZ)
OUT="$ROOT/session-out/$TS"
mkdir -p "$OUT"
LOG="$OUT/session.log"

# --- redaction: every line of output goes through this filter ----------------
# Proxy URLs can embed credentials. The shared redactor also protects their
# username/password components when a tool prints only decoded/escaped userinfo.
SECRET_VARS=(MT5_PASSWORD MYFXBOOK_PASSWORD MYFXBOOK_EMAIL GOBRIDGE_TOKEN VNC_PASSWORD
  NATS_GO_PASS NATS_EA_PASS
  HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy)
# One NATS password per node (docker/nats/users.conf: NATS_EA_PASS_<node>),
# from $E2E_ENV or the environment: every such name present after sourcing.
while IFS= read -r v; do SECRET_VARS+=("$v"); done < <(compgen -v | grep -E '^NATS_EA_PASS_')
redact() {
  perl "$ROOT/scripts/session-redact.pl"
}
export SECRET_VAR_LIST="${SECRET_VARS[*]}"
for v in "${SECRET_VARS[@]}"; do export "${v}=${!v:-}"; done
# The broker login is not redacted but masked as <login> in the output and log
# (recorder JSON and journals print it); evidence files keep it.
export LOGIN_VAR_LIST=MT5_LOGIN MT5_LOGIN="${MT5_LOGIN:-}"
exec > >(redact | while IFS= read -r line; do printf '%s %s\n' "$(date -u +%H:%M:%S)" "$line"; done | tee -a "$LOG") 2>&1
LOGGER_PID=$!

declare -A RESULT
ORDER=()
step() { # NAME CMD...
  local name=$1; shift
  ORDER+=("$name")
  echo
  echo "=================== STEP $name ==================="
  echo "\$ $*"
  local t0=$SECONDS rc
  "$@"
  rc=$?
  case $rc in
    0) RESULT[$name]="PASS" ;;
    77) RESULT[$name]="SKIP" ;;
    *) RESULT[$name]="FAIL (exit $rc)" ;;
  esac
  echo "=================== END $name: ${RESULT[$name]} in $((SECONDS - t0))s ==================="
}
skip() { echo "SKIP: $*"; return 77; }
have() { [ -n "${!1:-}" ]; }
# servers_state_status DIR: describes DIR/servers.dat. It is verified only when
# DIR/servers.dat.verified (written on PASS, C11) holds a sha256= that matches
# the file, so a file a failed run left behind is never called verified.
servers_state_status() {
  local f="$1/servers.dat" m="$1/servers.dat.verified" got
  local exp=${MT5_EXPECT_SERVER:-${MT5_SERVER:-}}
  if [ ! -s "$f" ]; then echo "is empty"; return; fi
  got=$(sha256sum "$f" 2>/dev/null | cut -d' ' -f1)
  if [ "$(cat "$m" 2>/dev/null)" = "server=$exp"$'\n'"sha256=$got" ]; then echo "has a saved servers.dat, verified"
  else echo "has a saved servers.dat, unverified"; fi
}

s_env() {
  echo "date (UTC): $(date -u)"
  echo "host: $(uname -a)"
  if git rev-parse --git-dir >/dev/null 2>&1; then
    echo "git: $(git rev-parse --abbrev-ref HEAD) $(git rev-parse --short HEAD) $(git status --porcelain | wc -l) uncommitted file(s)"
  else
    echo "git: not a git checkout (e.g. a zip download)"
  fi
  echo "go: $(go version 2>&1)"
  echo "docker: $(docker version --format '{{.Server.Version}}' 2>&1)"
  local img
  img=$(docker image inspect -f '{{.Id}} created {{.Created}}' gomql5/mt5:local 2>/dev/null) || img="gomql5/mt5:local not built yet"
  echo "image: $img"
  echo "temp dir: ${TMPDIR:-/tmp} ($(findmnt -no OPTIONS --target "${TMPDIR:-/tmp}" 2>/dev/null || echo 'mount options unknown'))"
  echo "go work dir (GOTMPDIR): ${GOTMPDIR:-Go default}"
  echo "disk: $(df -h . | tail -1)"
  echo "env file: $E2E_ENV $([ -f "$E2E_ENV" ] && echo present || echo absent)"
  for v in MT5_LOGIN MT5_SERVER MT5_SERVERS_DAT BROKER_SYMBOL POSITIONING_SOURCE FUZZTIME BASE_IMAGE GO_IMAGE E2E_CA_CERT; do
    echo "  $v=${!v:-<unset>}"
  done
  for v in MT5_PASSWORD MYFXBOOK_EMAIL MYFXBOOK_PASSWORD HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; do
    echo "  $v: $(have "$v" && echo set || echo unset)"
  done
  return 0
}
s_check() { go vet ./... && go test -race -count=1 ./...; }
s_shell() { local rc=0 t; for t in docker/mt5/test/*_test.sh; do echo "-- $t"; bash "$t" || rc=1; done; return $rc; }
s_fuzz() {
  local rc=0 pkg fn
  while read -r pkg fn; do
    echo "-- $pkg $fn ($FUZZTIME)"
    go test -run '^$' -fuzz "^${fn}\$" -fuzztime "$FUZZTIME" "./$pkg" >"$OUT/fuzz.tmp" 2>&1 || rc=1
    # keep the last progress line (execs, coverage) and anything that is not progress
    grep -vE '^fuzz: elapsed: ' "$OUT/fuzz.tmp"; grep -E '^fuzz: elapsed: ' "$OUT/fuzz.tmp" | tail -1
    rm -f "$OUT/fuzz.tmp"
    # A failing input is saved under <pkg>/testdata/fuzz/<fn>/ : copy it into the bundle.
    [ -d "$pkg/testdata/fuzz/$fn" ] && cp -r "$pkg/testdata/fuzz/$fn" "$OUT/fuzz-crashers-$fn"
  # Tracked files only: a plain grep -r also walks into git-ignored nested
  # worktrees (.claude/worktrees/*), whose packages are other modules.
  done < <(git grep -l '^func Fuzz' -- '*_test.go' | while read -r f; do
    grep -o '^func Fuzz[A-Za-z0-9_]*' "$f" | sed 's/^func //' | while read -r fn; do echo "$(dirname "${f#./}") $fn"; done
  done)
  return $rc
}
s_image() { scripts/e2e.sh --build --image-only --out "$OUT/image"; }
s_probe_net() {
  local u
  for u in "https://www.myfxbook.com/api/get-community-outlook.json?session=" "https://www.metatrader5.com/" "https://www.mql5.com/"; do
    echo "-- GET ${u%%\?*}"
    curl -sS -m 20 -o "$OUT/probe-body.txt" -w "   http=%{http_code} type=%{content_type} bytes=%{size_download} time=%{time_total}s\n" "$u" || echo "   transport error"
    head -c 200 "$OUT/probe-body.txt" | tr -d '\r' | sed 's/^/   body: /'; echo
  done
  if have MT5_SERVER; then
    echo "-- MT5 server '$MT5_SERVER': an address:port is used as is; a name must be listed in the"
    echo "   terminal's config/servers.dat (MT5_SERVERS_DAT, or mt5-state/servers.dat from an earlier run)."
    echo "   Watch the e2e-live step's 'journal: ... Network' lines for the outcome."
  fi
  rm -f "$OUT/probe-body.txt"
  return 0
}
s_probe_api() {
  have MYFXBOOK_EMAIL && have MYFXBOOK_PASSWORD || { skip "MYFXBOOK_EMAIL/MYFXBOOK_PASSWORD not set"; return; }
  go run ./apps/goldrec -source api -once -out "$OUT/probe-api"
  local rc=$?
  echo "-- attempts:"; cat "$OUT/probe-api/attempts.jsonl" 2>/dev/null
  echo "-- XAUUSD observation:"; cat "$OUT/probe-api/sentiment.jsonl" "$OUT/probe-api/quarantine.jsonl" 2>/dev/null
  return $rc
}
# NATS is the default and preferred transport; direct, an explicit opt-in, stays covered.
SESSION_TRANSPORTS=nats-ws,direct
s_e2e() { scripts/e2e.sh --transport "$SESSION_TRANSPORTS" --timeout "$E2E_TIMEOUT" --out "$OUT/e2e"; }
s_e2e_goldrec() {
  # Runs with no account on purpose (the pipeline check works on cached quotes).
  # The symbol is the unlogged terminal's EURUSD, not BROKER_SYMBOL: the
  # fallback server has no crypto pair, and a cached forex quote is the point.
  env -u MT5_LOGIN -u MT5_PASSWORD -u MT5_SERVER \
    scripts/goldrec-e2e.sh --transport "$SESSION_TRANSPORTS" --broker-symbol EURUSD --min-ticks 1 --restart \
    --timeout "$E2E_TIMEOUT" --out "$OUT/e2e-goldrec"
}
# need_account STEP: 0 when MT5_LOGIN/MT5_PASSWORD/MT5_SERVER are set. Else a
# step named on the command line refuses (rc 10, reason=env_missing in
# OUT/STEP/result.txt), never skips; only the default all-steps run skips (77).
need_account() {
  have MT5_LOGIN && have MT5_PASSWORD && have MT5_SERVER && return 0
  if [ "$EXPLICIT" = 1 ]; then
    mkdir -p "$OUT/$1"
    printf 'reason=env_missing\nrc=10\nstage=preflight\nelapsed=0\n' >"$OUT/$1/result.txt"
    echo "FAIL reason=env_missing: MT5_LOGIN/MT5_PASSWORD/MT5_SERVER not set (in $E2E_ENV or the environment)"
    return 10
  fi
  skip "MT5_LOGIN/MT5_PASSWORD/MT5_SERVER not set"
}
s_e2e_live() {
  need_account e2e-live || return
  # mt5-state/ keeps the terminal's servers.dat across sessions: after one
  # successful login (or with MT5_SERVERS_DAT = a desktop MT5's
  # <data folder>/config/servers.dat) the config login reaches the broker
  # without any UI step.
  local args=(--require-live --transport "$SESSION_TRANSPORTS" --broker-symbol "$BROKER_SYMBOL" --min-ticks 5 --restart
    --timeout "$E2E_TIMEOUT" --live-budget "${LIVE_BUDGET:-60}" --source "$POSITIONING_SOURCE" --out "$OUT/e2e-live"
    --state "$ROOT/mt5-state")
  [ -n "${MT5_SERVERS_DAT:-}" ] && args+=(--servers-dat "$MT5_SERVERS_DAT")
  echo "-- servers.dat: ${MT5_SERVERS_DAT:-not given}; state dir mt5-state/ $(servers_state_status "$ROOT/mt5-state")"
  scripts/goldrec-e2e.sh "${args[@]}"
  local rc=$? t d
  # One evidence directory per transport (a failure stops the list: later ones are absent).
  for t in ${SESSION_TRANSPORTS//,/ }; do
    d=$OUT/e2e-live/$t
    [ -d "$d" ] || { echo "== $t: not run"; continue; }
    echo "== $t: $(head -1 "$d/result.txt" 2>/dev/null || echo 'no result.txt')"
    echo "-- live-login timings (seconds since the container started; budget ${LIVE_BUDGET:-60}s to the first live tick):"
    cat "$d/timings.txt" 2>/dev/null
    echo "-- live price sample:"; grep '"trade_server_connected":true' "$d/data/prices.jsonl" 2>/dev/null | head -3
    echo "-- symbol re-subscriptions (selected? quote time = market open? errors = symbol missing?):"
    grep '"kind":"symbol_resync"' "$d/data/events.jsonl" 2>/dev/null | tail -5
    echo "-- servers.dat handling:"; grep 'servers.dat\|MT5_SERVER' "$d/container.log" 2>/dev/null | tail -6
    echo "-- visible terminal windows (id title):"; cat "$d/windows.txt" 2>/dev/null
    echo "-- container log:"; grep '\[gomql5-mt5\]' "$d/container.log" 2>/dev/null | tail -15
    echo "-- terminal journal, last 40 lines (the on-disk journal lags; screenshots are live):"
    tail -40 "$d/terminal.log" 2>/dev/null
    echo "-- screenshots:"; ls "$d/"*.png 2>/dev/null
  done
  return $rc
}

# e2e-live-nats: the EA's NATS transports with the account (a second live login per session).
s_e2e_live_nats() {
  need_account e2e-live-nats || return
  local args=(--account --transport "nats-ws,nats-tcp" --symbol "$BROKER_SYMBOL" --live-budget "${LIVE_BUDGET:-60}"
    --timeout "$E2E_TIMEOUT" --out "$OUT/e2e-live-nats" --state "$ROOT/mt5-state")
  [ -n "${MT5_SERVERS_DAT:-}" ] && args+=(--servers-dat "$MT5_SERVERS_DAT")
  echo "-- servers.dat: ${MT5_SERVERS_DAT:-not given}; state dir mt5-state/ $(servers_state_status "$ROOT/mt5-state")"
  scripts/e2e.sh "${args[@]}"
}

ALL=(env check shell fuzz image probe-net probe-api e2e e2e-goldrec e2e-live e2e-live-nats)
EXPLICIT=0; [ $# -gt 0 ] && EXPLICIT=1 # steps named on the command line never skip for missing credentials
STEPS=("$@")
[ ${#STEPS[@]} -gt 0 ] || STEPS=("${ALL[@]}")
echo "gomql5 verification session $TS -> $OUT"
echo "steps: ${STEPS[*]}"
for s in "${STEPS[@]}"; do
  case $s in
    env) step env s_env ;;
    check) step check s_check ;;
    shell) step shell s_shell ;;
    fuzz) step fuzz s_fuzz ;;
    image) step image s_image ;;
    probe-net) step probe-net s_probe_net ;;
    probe-api) step probe-api s_probe_api ;;
    e2e) step e2e s_e2e ;;
    e2e-goldrec) step e2e-goldrec s_e2e_goldrec ;;
    e2e-live) step e2e-live s_e2e_live ;;
    e2e-live-nats) step e2e-live-nats s_e2e_live_nats ;;
    *) echo "unknown step '$s' (have: ${ALL[*]})"; RESULT[$s]="FAIL (unknown step)"; ORDER+=("$s") ;;
  esac
done

# --- bundle --------------------------------------------------------------------
leak=0; redaction_failed=0
# Build outputs and terminal state stay out of the bundle. The scan skips the
# same paths, so a binary that is never bundled cannot block it.
BUNDLE_EXCLUDES=('*/goldrec' '*/basic' '*/state')
scan_excludes=(); tar_excludes=()
for p in "${BUNDLE_EXCLUDES[@]}"; do
  scan_excludes+=(--exclude "$p"); tar_excludes+=(--exclude="$TS/$p")
done
perl "$ROOT/scripts/session-redact.pl" --scan "$OUT" "${scan_excludes[@]}"
scan_rc=$?
case $scan_rc in
  0) ;;
  3) leak=1 ;;
  *) leak=1; redaction_failed=1; echo 'FAIL: evidence redaction could not complete' ;;
esac
echo
echo "=================== SUMMARY $TS ==================="
fails=0
for s in "${ORDER[@]}"; do
  printf '  %-12s %s\n' "$s" "${RESULT[$s]}"
  case ${RESULT[$s]} in FAIL*) fails=$((fails + 1)) ;; esac
done
if [ "$redaction_failed" = 1 ]; then
  echo '  secrets in bundle: redaction failed; bundle will not be created'
else
  echo "  secrets in bundle: $([ $leak = 0 ] && echo none found || echo 'found and redacted (see warnings)')"
fi
echo "  log:    $LOG"
echo "  bundle: $OUT.tar.gz"
rc=0; [ $fails = 0 ] && [ $redaction_failed = 0 ] || rc=1
# Close our end of the logging pipeline and wait for it to drain, so the
# archive holds the whole log.
exec 1>&- 2>&-
wait "$LOGGER_PID" 2>/dev/null || true # bash >= 5.1 waits for the process substitution
if [ "$redaction_failed" = 0 ]; then
  tar -C "$ROOT/session-out" "${tar_excludes[@]}" -czf "$OUT.tar.gz" "$TS" 2>/dev/null || rc=1
fi
exit $rc
