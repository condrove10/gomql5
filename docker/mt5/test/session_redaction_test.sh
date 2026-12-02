#!/bin/bash
# Session evidence must not disclose credentials carried by proxy URLs. Runs a
# copied session.sh with fake tools and a clean environment: no network/Docker.
# An optional script argument permits mutation checks against a scratch copy.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root="$here/../../.."
script=${1:-$root/scripts/session.sh}
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
tree="$T/tree"
mkdir -p "$tree/scripts" "$T/bin" "$T/home"
cp "$script" "$tree/scripts/session.sh"
cp "$root/scripts/envlint.sh" "$root/scripts/gotmpdir.sh" "$root/scripts/session-redact.pl" "$tree/scripts/"
cat >"$T/bin/go" <<'EOF'
#!/bin/bash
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
done
EOF
printf '#!/bin/sh\necho fake-docker\nexit 0\n' >"$T/bin/docker"
chmod +x "$T/bin/go" "$T/bin/docker"
env -i PATH="$T/bin:$PATH" HOME="$T/home" SYSTEMROOT="${SYSTEMROOT:-}" \
  E2E_ENV="$T/no-env" \
  HTTP_PROXY='http://user%3Ahttp-upper:pass%2Fhttp-upper%3F@proxy.invalid:80' \
  HTTPS_PROXY='https://user%3Ahttps-upper:pass%2Fhttps-upper%3F@proxy.invalid:443' \
  ALL_PROXY='socks5://user%3Aall-upper:pass%2Fall-upper%3F@proxy.invalid:1080' \
  http_proxy='http://user%3Ahttp-lower:pass%2Fhttp-lower%3F@proxy.invalid:80' \
  https_proxy='https://user%3Ahttps-lower:pass%2Fhttps-lower%3F@proxy.invalid:443' \
  all_proxy='socks5://user%3Aall-lower:pass%2Fall-lower%3F@proxy.invalid:1080' \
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
if grep -q 'found and redacted' "$T/session-output.txt" && grep -q 'HTTPS_PROXY=\[REDACTED\]' "$T/bundled.txt"; then
  echo 'ok   artifact scan and streaming filter both exercised'
else echo 'FAIL both redaction paths were not demonstrated'; fail=1; fi
# Binary evidence that matches a secret cannot be safely rewritten as text.
mkdir "$T/binary"
printf '\000synthetic-binary-secret\000' >"$T/binary/evidence.bin"
if SECRET_VAR_LIST=MT5_PASSWORD MT5_PASSWORD=synthetic-binary-secret perl "$root/scripts/session-redact.pl" --scan "$T/binary" >"$T/binary-log" 2>&1; then
  echo 'FAIL binary secret was accepted'; fail=1
elif cmp -s "$T/binary/evidence.bin" <(printf '\000synthetic-binary-secret\000'); then
  echo 'ok   matching binary evidence is rejected without corruption'
else echo 'FAIL matching binary evidence was modified'; fail=1; fi
exit "$fail"
