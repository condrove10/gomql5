# shellcheck shell=bash
# exectmp.sh - sourced by docker/mt5/test/*_test.sh before their first mktemp.
#
# The tests write stub executables (fake docker, go, xdotool, a copied
# scripts/ tree) into `mktemp -d` dirs and run them. On a host that mounts
# /tmp noexec those stubs fail with "Permission denied" (rc 126) and most
# tests report false FAILs. scripts/gotmpdir.sh already probes TMPDIR for Go;
# reuse its probe and, when TMPDIR (or /tmp) cannot run programs, point
# TMPDIR at the exec-capable dir it picks (<repo>/.gotmp, git-ignored).
# GOTMPDIR is ignored here so the probe always looks at TMPDIR itself.
__exectmp_dir=$(env -u GOTMPDIR bash "$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)/scripts/gotmpdir.sh")
if [ -n "$__exectmp_dir" ]; then export TMPDIR="$__exectmp_dir"; fi
unset __exectmp_dir
