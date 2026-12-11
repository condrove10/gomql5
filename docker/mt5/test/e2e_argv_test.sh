#!/bin/bash
# Tests that scripts/e2e.sh puts no NATS password in the argv of any command
# (ps shows argv to every user on the host). A fake `docker` and a PATH-front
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
# go build -o OUT ./examples/basic -> an app stub at OUT
[ "$1" = build ] && [ "$2" = -o ] || exit 1
echo "go $*" >>"$FAKE_DIR/argv"
printf '#!/bin/bash\nexit 0\n' >"$3"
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
    printenv | sed -n -e 's/^NATS_EA_PASS_[A-Za-z0-9_]*=//p' -e 's/^NATS_GO_PASS=//p' >>"$FAKE_DIR/secrets"
    echo "fake docker: run refused" >&2
    exit 1 ;;
  *) exit 0 ;;
esac
FAKE
chmod +x "$tmp/bin/go" "$tmp/bin/env" "$tmp/bin/docker"

fail=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1: $2"; fail=1; }

name="no password in any argv"
: >"$tmp/fake/argv"
: >"$tmp/fake/secrets"
OUTPUT=$(cd "$root" && env -i PATH="$tmp/bin:$PATH" HOME="$HOME" TMPDIR="${TMPDIR:-/tmp}" \
  FAKE_DIR="$tmp/fake" E2E_POLL=0.1 E2E_IMAGE=fake/mt5:t \
  timeout 60 bash scripts/e2e.sh --out "$tmp/out" --transport nats-ws --id argvstub 2>&1)
RC=$?

if ! grep -qF 'docker run argvstub-nats-ws-nats failed' <<<"$OUTPUT"; then
  bad "$name" "start_host did not reach the NATS docker run (rc $RC): $(tail -2 <<<"$OUTPUT" | tr '\n' ' ')"
elif ! grep -q '^docker run ' "$tmp/fake/argv"; then
  bad "$name" "no docker run recorded: $(cat "$tmp/fake/argv")"
elif [ "$(grep -c . "$tmp/fake/secrets")" -lt 2 ]; then
  bad "$name" "docker run got fewer than 2 passwords in its environment"
else
  leaked=""
  while IFS= read -r s; do
    [ -n "$s" ] || continue
    if grep -qF -- "$s" "$tmp/fake/argv"; then leaked="$leaked $(grep -cF -- "$s" "$tmp/fake/argv")x"; fi
  done <"$tmp/fake/secrets"
  if [ -n "$leaked" ]; then
    bad "$name" "a password value is in argv ($(grep -F -e 'NATS_' "$tmp/fake/argv" | sed 's/[0-9a-f]\{24\}/<pw>/g' | head -3 | tr '\n' ' '))"
  else
    ok "$name ($(wc -l <"$tmp/fake/argv") commands recorded, $(grep -c . "$tmp/fake/secrets") passwords checked)"
  fi
fi

exit $fail
