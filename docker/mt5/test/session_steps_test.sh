#!/bin/bash
# Tests what the default session (`scripts/session.sh` with no step, i.e.
# `make session`) runs end to end: NATS is the default and preferred transport,
# direct stays covered, and the live NATS steps are in the default run.
#   e2e            scripts/e2e.sh --transport nats-ws,direct
#   e2e-goldrec    scripts/goldrec-e2e.sh --transport nats-ws,direct (no account)
#   e2e-live       scripts/goldrec-e2e.sh --require-live --transport nats-ws,direct,
#                  with evidence printed per transport
#   e2e-live-nats  scripts/e2e.sh --account --transport nats-ws,nats-tcp
# in that order; without MT5_* both live steps SKIP in the default run (and
# refuse when named: session_live_refusal_test.sh). Runs a copied session.sh
# with stub e2e.sh/goldrec-e2e.sh that record their argv, and stub go, docker
# and curl: no network, no container, no real credentials.
# Run: bash docker/mt5/test/session_steps_test.sh [SESSION_SH]
set -u
source "$(dirname "$0")/exectmp.sh"  # noexec /tmp: run stubs from an exec-capable TMPDIR
here=$(cd "$(dirname "$0")" && pwd)
root="$here/../../.."
fail=0
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/tree/scripts" "$T/bin" "$T/home"
cp "${1:-$root/scripts/session.sh}" "$T/tree/scripts/session.sh"
cp "$root/scripts/gotmpdir.sh" "$root/scripts/envlint.sh" "$root/scripts/session-redact.pl" "$T/tree/scripts/"
# The stub e2e scripts: one line of argv each; goldrec-e2e.sh --require-live
# leaves a per-transport evidence directory, as the real one does.
for s in e2e.sh goldrec-e2e.sh; do
  cat >"$T/tree/scripts/$s" <<'EOF'
#!/bin/bash
echo "${0##*/} $*" >>"$STUB_CALLS"
if [ "${0##*/}" = goldrec-e2e.sh ] && [[ " $* " == *" --require-live "* ]]; then
  out=""; set -- "$@"; while [ $# -gt 0 ]; do [ "$1" != --out ] || out=$2; shift; done
  for t in nats-ws direct; do
    mkdir -p "$out/$t"; echo reason=ok >"$out/$t/result.txt"; echo "start: stub timings $t" >"$out/$t/timings.txt"
  done
fi
exit 0
EOF
  chmod +x "$T/tree/scripts/$s"
done
for b in go docker curl; do printf '#!/bin/sh\nexit 0\n' >"$T/bin/$b"; chmod +x "$T/bin/$b"; done
printf 'MT5_LOGIN=5150123\nMT5_PASSWORD=Pw-Stub-1\nMT5_SERVER=Broker-Demo\n' >"$T/acct.env"

# session ENV_FILE: the default all-steps session; its argv records in CALLS,
# its output in LOG.
session() {
  rm -rf "$T/tree/session-out"
  : >"$T/calls"
  (cd "$T/tree" && env -i PATH="$T/bin:$PATH" HOME="$T/home" TMPDIR="${TMPDIR:-/tmp}" STUB_CALLS="$T/calls" E2E_ENV="$1" \
    bash scripts/session.sh >/dev/null 2>&1)
  CALLS=$(cat "$T/calls")
  LOG=$(cat "$T"/tree/session-out/*/session.log 2>/dev/null)
}
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1: $2"; fail=1; }
call() { grep -E -- "$1" <<<"$CALLS"; } # the recorded calls matching ERE $1

session "$T/acct.env"
e2e=$(call '^e2e\.sh .*--out [^ ]*/e2e$')
gold=$(call '^goldrec-e2e\.sh .*--out [^ ]*/e2e-goldrec$')
live=$(call '^goldrec-e2e\.sh .*--out [^ ]*/e2e-live ')
lnats=$(call '^e2e\.sh .*--out [^ ]*/e2e-live-nats ')
if [[ " $e2e " == *" --transport nats-ws,direct "* ]]; then ok "e2e: session passes --transport nats-ws,direct explicitly (e2e.sh's own default: e2e_transport_test.sh)"; else bad "e2e: explicit --transport nats-ws,direct" "${e2e:-not run}"; fi
if [[ " $gold " == *" --transport nats-ws,direct "* && " $gold " == *" --broker-symbol EURUSD "* ]]; then ok "e2e-goldrec: nats-ws, then direct"
else bad "e2e-goldrec: nats-ws then direct" "${gold:-not run}"; fi
if [[ " $live " == *" --require-live "* && " $live " == *" --transport nats-ws,direct "* ]]; then ok "e2e-live: the recorder live over nats-ws, then direct"
else bad "e2e-live: live over nats-ws then direct" "${live:-not run}"; fi
if [[ " $lnats " == *" --account "* && " $lnats " == *" --transport nats-ws,nats-tcp "* ]]; then ok "e2e-live-nats: in the default run, e2e.sh --account"
else bad "e2e-live-nats: in the default run" "${lnats:-not run}"; fi
order=$(grep -oE '^ +(e2e|e2e-goldrec|e2e-live|e2e-live-nats) +[A-Z]+' <<<"${LOG//[0-9][0-9]:[0-9][0-9]:[0-9][0-9] /}" | awk '{print $1 "=" $2}' | tr '\n' ' ')
if [ "$order" = "e2e=PASS e2e-goldrec=PASS e2e-live=PASS e2e-live-nats=PASS " ]; then ok "summary: the four steps, in order, PASS"
else bad "summary: the four steps in order" "[$order]"; fi
if grep -q '== nats-ws: reason=ok' <<<"$LOG" && grep -q 'start: stub timings nats-ws' <<<"$LOG" &&
  grep -q '== direct: reason=ok' <<<"$LOG" && grep -q 'start: stub timings direct' <<<"$LOG"; then ok "e2e-live: evidence per transport"
else bad "e2e-live: evidence per transport" "$(grep -E '== |stub timings' <<<"$LOG")"; fi
if grep -q 'Pw-Stub-1' "$T"/tree/session-out/*/session.log; then bad "session.log" "the password is in it"; else ok "session.log: no password"; fi

# No account: both live steps SKIP in the default run, nothing live starts.
session "$T/no-such.env"
order=$(grep -oE '^ +(e2e-live|e2e-live-nats) +[A-Z]+' <<<"${LOG//[0-9][0-9]:[0-9][0-9]:[0-9][0-9] /}" | awk '{print $1 "=" $2}' | tr '\n' ' ')
if [ "$order" = "e2e-live=SKIP e2e-live-nats=SKIP " ] && ! call '--require-live|--account' >/dev/null; then ok "no account: both live steps SKIP"
else bad "no account: both live steps SKIP" "[$order] $(call '--require-live|--account')"; fi
if [[ " $(call '^e2e\.sh .*/e2e$') " == *" --transport nats-ws,direct "* ]]; then ok "no account: e2e still nats-ws, then direct"; else bad "no account: e2e" "$CALLS"; fi

exit $fail
