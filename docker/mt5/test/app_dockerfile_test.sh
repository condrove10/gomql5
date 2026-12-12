#!/bin/bash
# Tests examples/basic/Dockerfile (the compose "app" image, built by
# `docker compose up --build` and scripts/e2e.sh --compose) without Docker:
# the build stage's COPY lines are replayed into an empty directory (the
# context is the repo root, which has no .dockerignore), then its RUN lines run
# there with the host's Go. A build context that lacks a module file fails here
# as it does in the image, e.g. a missing go.sum:
#   "missing go.sum entry for module providing package github.com/nats-io/nats.go"
# GOFLAGS=-mod=readonly and GOWORK=off as in the golang image; the module cache
# (or GOPROXY) is the host's, so nothing is downloaded once `go test` has run.
# Run: bash docker/mt5/test/app_dockerfile_test.sh
set -u
source "$(dirname "$0")/exectmp.sh"  # noexec /tmp: run stubs from an exec-capable TMPDIR
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
df="$root/examples/basic/Dockerfile"
command -v go >/dev/null || { echo "FAIL: go not on PATH (needed to replay the build stage)"; exit 1; }
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GOTMPDIR="${GOTMPDIR:-$(bash "$root/scripts/gotmpdir.sh")}"
fail=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1: $2"; fail=1; }

# The build stage: from the first FROM up to the next one.
stage=$(awk '/^FROM /{n++} n==1' "$df")
[ -n "$stage" ] || { echo "FAIL: no build stage in $df"; exit 1; }
work="$tmp/src" log="$tmp/build.log"
mkdir -p "$work"
replay() { # replays the stage into $work; prints the failing step on error
  local line words src dst i
  while IFS= read -r line; do
    case $line in
      COPY\ --*) echo "unsupported: $line"; return 1 ;;
      COPY\ *)
        read -ra words <<<"${line#COPY }"
        dst=${words[${#words[@]} - 1]}
        for ((i = 0; i < ${#words[@]} - 1; i++)); do
          src=${words[i]}
          [ -e "$root/$src" ] || { echo "$line: $src not in the context"; return 1; }
          if [ -d "$root/$src" ]; then
            mkdir -p "$work/$dst" && cp -R "$root/$src/." "$work/$dst/"
          else
            case $dst in */) mkdir -p "$work/$dst" ;; esac
            cp "$root/$src" "$work/$dst"
          fi || { echo "$line: copy failed"; return 1; }
        done ;;
      RUN\ *)
        # /out is the stage's output dir (copied by the final stage): keep it in $tmp.
        (cd "$work" && GOFLAGS=-mod=readonly GOWORK=off CGO_ENABLED=0 \
          bash -c "${line#RUN }" _ ) >"$log" 2>&1 ||
          { echo "$line: $(grep -m1 -E 'missing|cannot|error' "$log" || tail -1 "$log")"; return 1; } ;;
    esac
  done < <(sed 's#\([ =]\)/out/#\1'"$tmp"'/out/#g' <<<"$stage")
}
name="build stage builds from its COPY lines"
if err=$(replay); then
  if [ -x "$tmp/out/basic" ]; then ok "$name"; else bad "$name" "no $tmp/out/basic after the RUN lines"; fi
else
  bad "$name" "$err"
fi
# A context file the stage does not copy cannot be used by it: the module files
# that exist must be among the COPY sources.
name="module files copied"
missing=""
for f in go.mod go.sum; do
  [ -e "$root/$f" ] || continue
  grep -Eq "^COPY( [^ ]+)* $f( |\$)" <<<"$stage" || missing="$missing $f"
done
if [ -z "$missing" ]; then ok "$name"; else bad "$name" "in the repo but not copied by the build stage:$missing"; fi
exit $fail
