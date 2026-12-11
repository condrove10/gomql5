#!/bin/bash
# Tests that scripts/fakenats-ea.sh rejects bad usage with exit 2 before any
# docker call: no network, no terminal container, no fake server. A fake
# `docker` on PATH records every call; the script's own `go build` of
# tools/fakenats runs for real (its `run -check` validates --only and --gap).
# Regression: --gap 5ms and --only zz created the network, started the
# terminal container and the fake server, then exited 1 (2026-12-11).
# Run: bash docker/mt5/test/fakenats_ea_args_test.sh
set -u
source "$(dirname "$0")/exectmp.sh"  # noexec /tmp: run stubs from an exec-capable TMPDIR
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
command -v go >/dev/null || { echo "skip fakenats-ea usage checks (no go on PATH)"; exit 0; }
# The script runs the binary it builds from --out: keep that off a noexec /tmp.
mkdir -p "$root/e2e-out"
tmp=$(mktemp -d "$root/e2e-out/fakenats-args-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"
cat >"$tmp/bin/docker" <<'FAKE'
#!/bin/bash
echo "$*" >>"$DOCKER_LOG"
[ "$1" = inspect ] && { echo false; exit 0; }
exit 0
FAKE
chmod +x "$tmp/bin/docker"
fail=0
check() { # name, args...
  local name=$1 rc; shift
  : >"$tmp/docker.log"
  (cd "$root" && PATH="$tmp/bin:$PATH" DOCKER_LOG="$tmp/docker.log" \
    timeout 300 bash scripts/fakenats-ea.sh --id t3args --out "$tmp/out" "$@" >"$tmp/stdout" 2>&1)
  rc=$?
  if [ $rc != 2 ]; then echo "FAIL $name: exit $rc, want 2; output: $(tail -2 "$tmp/stdout" | tr '\n' ' ')"; fail=1; return; fi
  if [ -s "$tmp/docker.log" ]; then echo "FAIL $name: $(wc -l <"$tmp/docker.log") docker call(s), first: $(head -1 "$tmp/docker.log")"; fail=1; return; fi
  echo "ok   $name (exit 2, no docker call)"
}
check "gap below the EA's poll period" --gap 5ms
check "gap not a duration" --gap fast
check "unknown scenario" --only zz
check "v mixed with a connecting scenario" --only v,a
check "timeout not a number" --timeout 10m
check "ws port not a number" --ws-port x
check "heartbeat-ms not a number" --heartbeat-ms x
check "heartbeat-ms in range for v" --only v --heartbeat-ms 2000
check "heartbeat-ms out of range with a connecting scenario" --only a --heartbeat-ms 600001
exit $fail
