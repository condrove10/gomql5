#!/bin/bash
# Tests that scripts/e2e.sh puts no NATS password, and with --account no
# MT5_PASSWORD or MT5_LOGIN, in the argv of any command
# (ps shows argv to every user on the host); and the same for
# scripts/goldrec-e2e.sh over nats-ws (its default) and direct, with
# MT5_LOGIN/MT5_PASSWORD set (they then reach the terminal, and the login is
# a NATS node). For goldrec-e2e.sh (FAKE_NATS_OK=1) the nats server's run
# succeeds and is ready, so the recorder starts and the terminal's run is the
# one refused. A fake `docker` and a PATH-front
# `env` record the argv of every command they run; a fake `go` builds the app
# stub. The fake `docker run` is refused after its call is recorded, so
# start_host stops right after starting the NATS container (the first
# `docker run` it makes). The passwords are read from docker's environment
# (the -e NAME values), and no argv may contain one of them.
# Run: bash docker/mt5/test/e2e_argv_test.sh
set -u
source "$(dirname "$0")/exectmp.sh"  # noexec /tmp: run stubs from an exec-capable TMPDIR
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/fake"

cat >"$tmp/bin/go" <<'FAKE'
#!/bin/bash
# go build -o OUT PKG -> a stub at OUT
[ "$1" = build ] && [ "$2" = -o ] || exit 1
echo "go $*" >>"$FAKE_DIR/argv"
# The stub records its own argv (the app, e2eprobe, natsusers).
printf '#!/bin/bash\necho "${0##*/} $*" >>"$FAKE_DIR/argv"\nexit 0\n' >"$3"
chmod +x "$3"
FAKE

cat >"$tmp/bin/env" <<'FAKE'
#!/bin/bash
# The real env, after recording its argv.
echo "env $*" >>"$FAKE_DIR/argv"
exec /usr/bin/env "$@"
FAKE

cat >"$tmp/bin/docker" <<'FAKE'
#!/bin/bash
# Records every call. `run` keeps the passwords docker got in its environment
# and is refused, so e2e.sh stops after the NATS container's docker run.
echo "docker $*" >>"$FAKE_DIR/argv"
case $1 in
  run)
    printenv | sed -n -e 's/^NATS_EA_PASS_[A-Za-z0-9_]*=//p' -e 's/^NATS_EA_PASS=//p' -e 's/^NATS_GO_PASS=//p' >>"$FAKE_DIR/secrets"
    printenv | sed -n -e 's/^MT5_PASSWORD=//p' -e 's/^MT5_LOGIN=//p' >>"$FAKE_DIR/secrets"
    if [ -n "${FAKE_NATS_OK:-}" ] && [[ " $* " == *" nats:"* ]]; then echo cid; exit 0; fi
    echo "fake docker: run refused" >&2
    exit 1 ;;
  logs) [ -z "${FAKE_NATS_OK:-}" ] || echo "[1] Server is ready" ;;
  port) [ -z "${FAKE_NATS_OK:-}" ] || echo 127.0.0.1:49222 ;;
  inspect) [ -z "${FAKE_NATS_OK:-}" ] || echo true ;;
  *) exit 0 ;;
esac
FAKE
chmod +x "$tmp/bin/go" "$tmp/bin/env" "$tmp/bin/docker"

fail=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1: $2"; fail=1; }

# check NAME WANT_LINE [VAR=VALUE... --] ARGS...: run e2e.sh (SCRIPT: another
# one, with SCRIPT_ARGS) with ARGS (and the variables), expect WANT_LINE in its
# output (it reached that docker run; WANT_ARGV: and that line in the argv),
# and no recorded argv may hold a value docker got by name, nor a value of
# MT5_PASSWORD or MT5_LOGIN.
SCRIPT=scripts/e2e.sh SCRIPT_ARGS=(--id argvstub) WANT_ARGV=""
check() {
  local name=$1 want=$2 envs=(); shift 2
  if [[ " $* " == *" -- "* ]]; then
    while [ "$1" != -- ]; do envs+=("$1"); shift; done
    shift
  fi
  : >"$tmp/fake/argv"
  : >"$tmp/fake/secrets"
  OUTPUT=$(cd "$root" && env -i PATH="$tmp/bin:$PATH" HOME="$HOME" TMPDIR="${TMPDIR:-/tmp}" \
    FAKE_DIR="$tmp/fake" E2E_POLL=0.1 E2E_IMAGE=fake/mt5:t E2E_ENV="$tmp/none.env" ${envs[@]+"${envs[@]}"} \
    timeout 60 bash "$SCRIPT" --out "$tmp/out" "${SCRIPT_ARGS[@]}" "$@" 2>&1)
  RC=$?
  local v
  for v in ${envs[@]+"${envs[@]}"}; do
    case $v in MT5_PASSWORD=* | MT5_LOGIN=*) printf '%s\n' "${v#*=}" >>"$tmp/fake/secrets" ;; esac
  done
  if ! grep -qF "$want" <<<"$OUTPUT"; then
    bad "$name" "e2e.sh did not reach '$want' (rc $RC): $(tail -2 <<<"$OUTPUT" | tr '\n' ' ')"
  elif ! grep -q '^docker run ' "$tmp/fake/argv"; then
    bad "$name" "no docker run recorded: $(cat "$tmp/fake/argv")"
  elif [ -n "$WANT_ARGV" ] && ! grep -qE -- "$WANT_ARGV" "$tmp/fake/argv"; then
    bad "$name" "no /$WANT_ARGV/ in the argv: $(cat "$tmp/fake/argv")"
  elif [ "$(grep -c . "$tmp/fake/secrets")" -lt 2 ]; then
    bad "$name" "fewer than 2 secrets to look for"
  else
    leaked=""
    while IFS= read -r s; do
      [ -n "$s" ] || continue
      if grep -qF -- "$s" "$tmp/fake/argv"; then leaked="$leaked $(grep -cF -- "$s" "$tmp/fake/argv")x"; fi
    done <"$tmp/fake/secrets"
    if [ -n "$leaked" ]; then
      bad "$name" "a secret is in argv ($leaked)"
    else
      ok "$name ($(wc -l <"$tmp/fake/argv") commands recorded, $(grep -c . "$tmp/fake/secrets") secrets checked)"
    fi
  fi
}

check "no password in any argv" 'docker run argvstub-nats-ws-nats failed' --transport nats-ws
# --account: MT5_LOGIN and MT5_PASSWORD reach the containers by name only (the
# nats server's EA password variables are named after the login's node). A
# servers.dat file is the route; E2E_MQL5 skips the image hash (a docker run).
printf 'servers' >"$tmp/servers.dat"
ACCT=(MT5_LOGIN=5150123 MT5_PASSWORD=Pw-Secret-77 MT5_SERVER=Broker-Demo E2E_MQL5="$root/mql5" --)
check "--account nats-ws: no MT5_PASSWORD/MT5_LOGIN in any argv" 'docker run argvstub-nats-ws-nats failed' \
  "${ACCT[@]}" --transport nats-ws --account --servers-dat "$tmp/servers.dat"
check "--account direct: no MT5_PASSWORD/MT5_LOGIN in any argv (terminal run)" 'docker run argvstub-direct-mt5 failed' \
  "${ACCT[@]}" --transport direct --account --servers-dat "$tmp/servers.dat"

# goldrec-e2e.sh: the nats server, the recorder (NATS_GO_PASS) and the terminal's
# run (NATS_EA_PASS, MT5_*), whose refusal ends the run.
SCRIPT=scripts/goldrec-e2e.sh SCRIPT_ARGS=()
GACCT=(FAKE_NATS_OK=1 MT5_LOGIN=5150123 MT5_PASSWORD=Pw-Secret-77 MT5_SERVER=Broker-Demo --)
WANT_ARGV='^docker run -d --rm --name gomql5-goldrec-[0-9-]*-nats-ws --network gomql5-goldrec-[0-9-]*-nats-ws-net '
check "goldrec-e2e.sh nats-ws (default): no NATS/MT5 password or MT5_LOGIN in any argv" 'FAIL reason=unclassified' "${GACCT[@]}"
grep -q '^goldrec -out .* -transport nats -nats-url nats://127.0.0.1:49222 ' "$tmp/fake/argv" &&
  grep -q '^natsusers -o ' "$tmp/fake/argv" && ok "goldrec-e2e.sh nats-ws: the recorder and natsusers ran" ||
  bad "goldrec-e2e.sh nats-ws: the recorder and natsusers ran" "$(grep -e '^goldrec' -e '^natsusers' "$tmp/fake/argv")"
WANT_ARGV='^docker run -d --rm --name gomql5-goldrec-[0-9-]*-direct --network host '
check "goldrec-e2e.sh direct: no MT5_PASSWORD/MT5_LOGIN in any argv (terminal run)" 'FAIL reason=unclassified' "${GACCT[@]}" --transport direct

exit $fail
