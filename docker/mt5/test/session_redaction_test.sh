#!/bin/bash
# Session evidence must not disclose credentials carried by proxy URLs. Runs a
# copied session.sh with fake tools and a clean environment: no network/Docker.
# An optional script argument permits mutation checks against a scratch copy.
set -uo pipefail
source "$(dirname "$0")/exectmp.sh"  # noexec /tmp: run stubs from an exec-capable TMPDIR
here=$(cd "$(dirname "$0")" && pwd)
root="$here/../../.."
script=${1:-$root/scripts/session.sh}
# The fakes must be executable, so the temp tree needs an exec-capable
# filesystem: GOTMPDIR, else TMPDIR, else /tmp (a noexec /tmp makes gotmpdir.sh
# print the repo's .gotmp instead).
base=$(bash "$root/scripts/gotmpdir.sh")
base=${base:-${TMPDIR:-/tmp}}
# An empty T would point every path below at /, so stop before using it.
T=$(mktemp -d "$base/redact.XXXXXX") && [ -n "$T" ] && [ -d "$T" ] ||
  { echo "FAIL cannot create temp dir under $base"; exit 1; }
trap 'rm -rf "$T"' EXIT
tree="$T/tree"
mkdir -p "$tree/scripts" "$T/bin" "$T/home"
cp "$script" "$tree/scripts/session.sh"
cp "$root/scripts/envlint.sh" "$root/scripts/gotmpdir.sh" "$root/scripts/session-redact.pl" "$tree/scripts/"
cat >"$T/bin/go" <<'EOF'
#!/bin/bash
# A recorder line with the broker login, as goldrec-e2e.sh's first-tick dump
# and session.sh's live price sample print it (stdout only: the log filter
# masks the login; evidence files keep recorder data as written).
echo "first tick: {\"broker_server\":\"Broker-Demo\",\"login\":$((10#$MT5_LOGIN)),\"bid\":1}"
# Exercise both the live output filter and an artifact written outside it.
for d in session-out/*; do
  [ -d "$d" ] || continue
  for v in HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; do
    printf '%s=%s\n' "$v" "${!v}" | tee -a "$d/proxy-evidence.txt"
    # A diagnostic may print only userinfo, decoded credentials, or lowercase
    # percent escapes. Cover each form outside the original URL as well.
    PROXY_VALUE="${!v}" perl -e '
      $ENV{PROXY_VALUE} =~ m{://([^/]+)\@} or die "bad synthetic proxy";
      for $part (split /:/, $1) {
        print "$part\n";
        $part =~ s/%([0-9a-f]{2})/chr(hex($1))/egi;
        print "$part\n";
        $part =~ s/([^A-Za-z0-9_.~-])/sprintf("%%%02x",ord($1))/eg;
        print "$part\n";
      }' | tee -a "$d/proxy-evidence.txt"
  done
  # NATS passwords, as the environment carries them: the fixed names and a
  # per-node EA password (NATS_EA_PASS_<node>) must not reach output or bundle.
  for v in NATS_GO_PASS NATS_EA_PASS NATS_EA_PASS_default NATS_EA_PASS_t4node; do
    printf '%s=%s\n' "$v" "${!v}" | tee -a "$d/nats-evidence.txt"
  done
  # Build outputs and terminal state that the bundle excludes may contain any
  # byte sequence; they must not block the scan.
  mkdir -p "$d/e2e-goldrec/state"
  printf '\000%s\000' "$HTTPS_PROXY" >"$d/e2e-goldrec/goldrec"
  printf '\000%s\000' "$HTTPS_PROXY" >"$d/e2e-goldrec/state/servers.dat"
  # Evidence the scan cannot read: the session must refuse to bundle.
  if [ -n "${UNREADABLE_EVIDENCE:-}" ]; then
    echo unreadable >"$d/unreadable.txt" && chmod 000 "$d/unreadable.txt"
  fi
done
EOF
printf '#!/bin/sh\necho fake-docker\nexit 0\n' >"$T/bin/docker"
chmod +x "$T/bin/go" "$T/bin/docker"
# Refuse to run session.sh unless the fakes are what PATH resolves and they run.
for tool in go docker; do
  if [ "$(PATH="$T/bin:$PATH" command -v "$tool")" != "$T/bin/$tool" ] ||
    ! (cd "$T" && "$T/bin/$tool" </dev/null >/dev/null 2>&1); then
    echo "FAIL fake $tool is not the resolved, executable fake (temp dir $T; is it noexec?)"
    exit 1
  fi
done
env -i PATH="$T/bin:$PATH" HOME="$T/home" SYSTEMROOT="${SYSTEMROOT:-}" \
  E2E_ENV="$T/no-env" MT5_LOGIN=0051501230 \
  HTTP_PROXY='http://user%3Ahttp-upper:pass%2Fhttp-upper%3F@proxy.invalid:80' \
  HTTPS_PROXY='https://user%3Ahttps-upper:pass%2Fhttps-upper%3F@proxy.invalid:443' \
  ALL_PROXY='socks5://user%3Aall-upper:pass%2Fall-upper%3F@proxy.invalid:1080' \
  http_proxy='http://user%3Ahttp-lower:pass%2Fhttp-lower%3F@proxy.invalid:80' \
  https_proxy='https://user%3Ahttps-lower:pass%2Fhttps-lower%3F@proxy.invalid:443' \
  all_proxy='socks5://user%3Aall-lower:pass%2Fall-lower%3F@proxy.invalid:1080' \
  NATS_GO_PASS=synthetic-nats-go-pass NATS_EA_PASS=synthetic-nats-ea-pass \
  NATS_EA_PASS_default=synthetic-nats-ea-default-pass NATS_EA_PASS_t4node=synthetic-nats-ea-t4node-pass \
  bash "$tree/scripts/session.sh" env >"$T/session-output.txt" 2>&1
rc=$?
fail=0
if [ "$rc" = 0 ]; then echo 'ok   synthetic session completes'; else echo "FAIL session rc=$rc"; cat "$T/session-output.txt"; fail=1; fi
archive=$(find "$tree/session-out" -maxdepth 1 -name '*.tar.gz' -print | head -1)
if [ -n "$archive" ] && tar -xOf "$archive" >"$T/bundled.txt"; then echo 'ok   evidence archive exists'; else echo 'FAIL evidence archive missing'; fail=1; fi
for suffix in http-upper https-upper all-upper http-lower https-lower all-lower; do
  leaked=0
  for value in "user%3A$suffix" "user%3a$suffix" "user:$suffix" \
    "pass%2F$suffix%3F" "pass%2f$suffix%3f" "pass/$suffix?"; do
    if grep -aFq "$value" "$T/session-output.txt" "$T/bundled.txt"; then leaked=1; fi
  done
  if [ "$leaked" = 1 ]; then echo "FAIL proxy credential leaked: $suffix"; fail=1
  else echo "ok   full URL and partial/decoded/escaped userinfo redacted: $suffix"; fi
done
# NATS passwords: the output and the bundle carry none of them.
for value in synthetic-nats-go-pass synthetic-nats-ea-pass synthetic-nats-ea-default-pass synthetic-nats-ea-t4node-pass; do
  if grep -aFq "$value" "$T/session-output.txt" "$T/bundled.txt"; then echo "FAIL NATS password leaked: $value"; fail=1
  else echo "ok   NATS password redacted"; fi
done
if grep -q 'found and redacted' "$T/session-output.txt" && grep -q 'HTTPS_PROXY=\[REDACTED\]' "$T/bundled.txt"; then
  echo 'ok   artifact scan and streaming filter both exercised'
else echo 'FAIL both redaction paths were not demonstrated'; fail=1; fi
# The broker login is masked as <login> in the session's output and log
# (with and without leading zeros), as scripts/lib/live.sh mask_login does.
if grep -qF 'first tick: {"broker_server":"Broker-Demo","login":<login>,"bid":1}' "$T/session-output.txt" &&
  ! grep -aq 51501230 "$T/session-output.txt" "$T/bundled.txt"; then
  echo 'ok   the login is <login> in the session output and the bundled log'
else echo "FAIL the login is not masked: $(grep -a 'first tick' "$T/session-output.txt" "$T/bundled.txt" | sed 's/51501230/L/g')"; fail=1; fi
# Only the whole number: a longer digit run holding it is another number.
text='login=51501230 vol=1515012301 id=951501230 t=51501230.5 ea-51501230 0051501230'
out=$(echo "$text" | LOGIN_VAR_LIST=MT5_LOGIN MT5_LOGIN=0051501230 perl "$root/scripts/session-redact.pl")
if [ "$out" = 'login=<login> vol=1515012301 id=951501230 t=<login>.5 ea-<login> <login>' ]; then
  echo 'ok   the login matches only as a whole number'
else echo "FAIL login masking: $out"; fail=1; fi
# The same rule on the bash side: scripts/lib/live.sh mask_login, which
# e2e.sh --account and goldrec-e2e.sh run over all their output. Only a whole
# digit run is the login: timestamps, prices and volumes holding its digits stay.
# blm LOGIN TEXT: TEXT through mask_login_stream with MT5_LOGIN=LOGIN, under a
# UTF-8 locale (the masking must not depend on the caller's).
blm() { (source "$root/scripts/lib/live.sh"; export LC_ALL=C.UTF-8 MT5_LOGIN=$1; printf '%s' "$2" | mask_login_stream); }
bash_mask_case() { # NAME LOGIN IN WANT
  local out
  out=$(blm "$2" "$3")
  if [ "$out" = "$4" ]; then echo "ok   mask_login (bash): $1"
  else echo "FAIL mask_login (bash): $1: got '$out', want '$4'"; fail=1; fi
}
bash_mask_case 'numbers holding the login stay intact' 12345678 \
  'time_msc=1712345678901 bid=2312345678.5 ask=0.123456789 vol=123456789 id=912345678' \
  'time_msc=1712345678901 bid=2312345678.5 ask=0.123456789 vol=123456789 id=912345678'
bash_mask_case 'the login on its own is masked' 12345678 \
  '12345678 login=12345678 node=12345678 /run/secrets/NATS_EA_PASS_12345678 ea-12345678' \
  '<login> login=<login> node=<login> /run/secrets/NATS_EA_PASS_<login> ea-<login>'
bash_mask_case 'window title' 12345678 \
  '12345678 - Broker-Demo: Demo Account - Read Only - Hedge - Broker 2012345678 Ltd' \
  '<login> - Broker-Demo: Demo Account - Read Only - Hedge - Broker 2012345678 Ltd'
bash_mask_case 'leading zeros: with and without, longer runs stay' 0051501230 \
  'login=51501230 raw=0051501230 t=1751501230123 x=00051501230 id=951501230 v=515012301' \
  'login=<login> raw=<login> t=1751501230123 x=00051501230 id=951501230 v=515012301'
bash_mask_case 'leading zeros: a bare form under 3 digits is not used' 0012 \
  '12 0012 112 00120' '12 <login> 112 00120'
bash_mask_case 'several lines, the last without its newline' 12345678 \
  $'a 12345678 b\nts=1712345678901\n12345678' $'a <login> b\nts=1712345678901\n<login>'
bash_mask_case 'a line that is not valid UTF-8' 12345678 \
  $'\xff\xfe login=12345678 ts=1712345678901' $'\xff\xfe login=<login> ts=1712345678901'
# Binary evidence that matches a secret cannot be safely rewritten as text.
mkdir "$T/binary"
printf '\000synthetic-binary-secret\000' >"$T/binary/evidence.bin"
if SECRET_VAR_LIST=MT5_PASSWORD MT5_PASSWORD=synthetic-binary-secret perl "$root/scripts/session-redact.pl" --scan "$T/binary" >"$T/binary-log" 2>&1; then
  echo 'FAIL binary secret was accepted'; fail=1
elif cmp -s "$T/binary/evidence.bin" <(printf '\000synthetic-binary-secret\000'); then
  echo 'ok   matching binary evidence is rejected without corruption'
else echo 'FAIL matching binary evidence was modified'; fail=1; fi
# Excluded paths are skipped, while a matching binary that is bundled still
# blocks the scan.
mkdir -p "$T/excluded/e2e-goldrec"
printf '\000synthetic-binary-secret\000' >"$T/excluded/e2e-goldrec/goldrec"
if SECRET_VAR_LIST=MT5_PASSWORD MT5_PASSWORD=synthetic-binary-secret perl "$root/scripts/session-redact.pl" --scan "$T/excluded" --exclude '*/goldrec' >"$T/excluded-log" 2>&1; then
  echo 'ok   excluded binary evidence does not block the scan'
else echo 'FAIL excluded binary evidence blocked the scan'; cat "$T/excluded-log"; fail=1; fi
cp "$T/excluded/e2e-goldrec/goldrec" "$T/excluded/e2e-goldrec/bundled.bin"
if SECRET_VAR_LIST=MT5_PASSWORD MT5_PASSWORD=synthetic-binary-secret perl "$root/scripts/session-redact.pl" --scan "$T/excluded" --exclude '*/goldrec' >"$T/excluded-log" 2>&1; then
  echo 'FAIL bundled binary secret was accepted next to an excluded one'; fail=1
else echo 'ok   bundled binary evidence is still rejected'; fi
# One- and two-character proxy credentials would match ordinary text; they are
# not redacted on their own, and the redactor says so without printing them.
text=$(printf 'go: go version go1.24 linux/amd64\nupload complete\n')
out=$(printf '%s\n' "$text" | SECRET_VAR_LIST=HTTPS_PROXY HTTPS_PROXY='http://u:pw@corp.invalid:3128' perl "$root/scripts/session-redact.pl" 2>"$T/short-err")
if [ "$out" = "$text" ]; then echo 'ok   short proxy credential parts leave ordinary text intact'
else echo 'FAIL short proxy credential parts destroyed ordinary text:'; printf '%s\n' "$out"; fail=1; fi
if grep -q 'HTTPS_PROXY' "$T/short-err"; then echo 'ok   short proxy credential parts are reported'
else echo 'FAIL short proxy credential parts were not reported'; fail=1; fi
out=$(echo 'proxy http://u:pw@corp.invalid:3128 user u:pw' | SECRET_VAR_LIST=HTTPS_PROXY HTTPS_PROXY='http://u:pw@corp.invalid:3128' perl "$root/scripts/session-redact.pl" 2>/dev/null)
if [ "$out" = 'proxy [REDACTED] user [REDACTED]' ]; then echo 'ok   full URL and userinfo with short parts are still redacted'
else echo "FAIL full URL or userinfo with short parts not redacted: $out"; fail=1; fi
mkdir "$T/short"
printf '\211PNG\000up\000' >"$T/short/shot.png"
if SECRET_VAR_LIST=HTTPS_PROXY HTTPS_PROXY='http://u:pw@corp.invalid:3128' perl "$root/scripts/session-redact.pl" --scan "$T/short" >"$T/short-log" 2>&1; then
  echo 'ok   short proxy credential parts do not block binary evidence'
else echo 'FAIL short proxy credential parts blocked binary evidence'; cat "$T/short-log"; fail=1; fi
# A scan failure must exit 2 whatever errno is. die exits with $!, so an EPERM
# (1) failure would read as "found and redacted" and the bundle would be made.
mkdir "$T/unreadable"
echo synthetic-unreadable-secret >"$T/unreadable/evidence.txt"
chmod 000 "$T/unreadable/evidence.txt"
if [ -r "$T/unreadable/evidence.txt" ]; then echo 'skip unreadable evidence (running as root)'
else
  SECRET_VAR_LIST=MT5_PASSWORD MT5_PASSWORD=synthetic-unreadable-secret perl "$root/scripts/session-redact.pl" --scan "$T/unreadable" >"$T/unreadable-log" 2>&1
  rc=$?
  if [ "$rc" = 2 ]; then echo 'ok   unreadable evidence fails the scan with exit 2'
  else echo "FAIL unreadable evidence scan rc=$rc, want 2"; cat "$T/unreadable-log"; fail=1; fi
  cp -r "$tree" "$T/tree2" && rm -rf "$T/tree2/session-out"
  env -i PATH="$T/bin:$PATH" HOME="$T/home" SYSTEMROOT="${SYSTEMROOT:-}" \
    E2E_ENV="$T/no-env" UNREADABLE_EVIDENCE=1 \
    bash "$T/tree2/scripts/session.sh" env >"$T/session2-output.txt" 2>&1
  rc=$?
  if [ "$rc" != 0 ] && grep -q 'redaction failed; bundle will not be created' "$T/session2-output.txt" &&
    [ -z "$(find "$T/tree2/session-out" -maxdepth 1 -name '*.tar.gz' -print)" ]; then
    echo 'ok   session reports the scan failure and writes no bundle'
  else echo "FAIL session did not refuse the bundle (rc=$rc)"; cat "$T/session2-output.txt"; fail=1; fi
fi
# The same with errno EPERM, injected by making close() fail with $! = 1.
mkdir "$T/eperm" "$T/lib"
echo synthetic-eperm-secret >"$T/eperm/evidence.txt"
echo 'package Eperm; BEGIN { *CORE::GLOBAL::close = sub (;*) { CORE::close($_[0]); $! = 1; return 0 } } 1;' >"$T/lib/Eperm.pm"
SECRET_VAR_LIST=MT5_PASSWORD MT5_PASSWORD=synthetic-eperm-secret perl -I"$T/lib" -MEperm "$root/scripts/session-redact.pl" --scan "$T/eperm" >"$T/eperm-log" 2>&1
rc=$?
if [ "$rc" = 2 ]; then echo 'ok   EPERM scan failure exits 2, not the "redacted" code 3'
else echo "FAIL EPERM scan failure rc=$rc, want 2"; cat "$T/eperm-log"; fail=1; fi
# "Found and redacted" has its own code, 3, which perl never uses for its own
# failures (out of memory and other internal errors exit 1 or 255).
mkdir "$T/found"
echo 'token synthetic-found-secret here' >"$T/found/evidence.txt"
SECRET_VAR_LIST=MT5_PASSWORD MT5_PASSWORD=synthetic-found-secret perl "$root/scripts/session-redact.pl" --scan "$T/found" >"$T/found-log" 2>&1
rc=$?
if [ "$rc" = 3 ] && ! grep -q synthetic-found-secret "$T/found/evidence.txt"; then echo 'ok   redacted evidence exits 3'
else echo "FAIL redacted evidence scan rc=$rc, want 3 and the value gone"; cat "$T/found-log"; fail=1; fi
exit "$fail"
