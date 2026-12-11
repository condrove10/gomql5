#!/bin/bash
# Tests docker/mt5/test/exectmp.sh, which keeps the shell tests working on a
# host whose /tmp is mounted noexec (the gate host, 2026-12-11: stubs in
# mktemp dirs failed with "Permission denied" and ~10 tests reported FAIL).
# Run: bash docker/mt5/test/exectmp_test.sh
set -u
here=$(cd "$(dirname "$0")" && pwd)
fail=0
check() { # name, expected, actual
  if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: want '$2', got '$3'"; fail=1; fi
}
# runs_in DIR: "yes" when a script written to DIR can be executed.
runs_in() {
  local p; p=$(mktemp "$1/exectmp-probe.XXXXXX" 2>/dev/null) || { echo "no-dir"; return; }
  printf '#!/bin/sh\nexit 0\n' >"$p"; chmod +x "$p"
  if "$p" 2>/dev/null; then echo yes; else echo no; fi
  rm -f "$p"
}
# TMPDIR after sourcing the helper with the given TMPDIR.
# shellcheck disable=SC2016  # $0/$TMPDIR expand in the child shell
after() { env -u GOTMPDIR TMPDIR="$1" bash -c 'source "$0"; echo "$TMPDIR"' "$here/exectmp.sh"; }

# 1. Every test that makes a temp dir sources the helper before its first mktemp.
for t in "$here"/*_test.sh; do
  first_mk=$(grep -n 'mktemp' "$t" | grep -v '^[0-9]*:[[:space:]]*#' | head -1 | cut -d: -f1)
  [ -n "$first_mk" ] || continue
  [ "$(basename "$t")" = exectmp_test.sh ] && continue
  # shellcheck disable=SC2016  # literal source line
  src=$(grep -n '^source "$(dirname "$0")/exectmp.sh"' "$t" | head -1 | cut -d: -f1)
  if [ -n "$src" ] && [ "$src" -lt "$first_mk" ]; then
    echo "ok   $(basename "$t") sources exectmp.sh before mktemp"
  else
    echo "FAIL $(basename "$t") makes temp dirs (line $first_mk) without sourcing exectmp.sh first"
    fail=1
  fi
done

# 2. A noexec TMPDIR is replaced by one that runs programs. Uses any noexec
# mount the host already has (/tmp here, /dev/shm on many hosts); no root.
nx=""
for d in "${TMPDIR:-}" /tmp /dev/shm /run/user/"$(id -u)"; do
  [ -n "$d" ] && [ -d "$d" ] && [ -w "$d" ] && [ "$(runs_in "$d")" = no ] && { nx=$d; break; }
done
if [ -n "$nx" ]; then
  got=$(after "$nx")
  check "noexec TMPDIR ($nx) is replaced" "yes" "$([ "$got" != "$nx" ] && echo yes || echo "no: $got")"
  check "replacement runs programs" "yes" "$(runs_in "$got")"
else
  echo "skip noexec TMPDIR (no writable noexec mount on this host)"
fi

# 3. An exec-capable TMPDIR is left alone; a missing one is replaced.
ok=$(env -u GOTMPDIR bash "$here/../../../scripts/gotmpdir.sh")
ok=${ok:-${TMPDIR:-/tmp}}
check "exec-capable TMPDIR kept" "$ok" "$(after "$ok")"
miss=$(after "$ok/exectmp-missing-$$")
check "missing TMPDIR replaced by a dir that runs programs" "yes" "$(runs_in "$miss")"
exit $fail
