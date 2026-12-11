#!/bin/bash
# Tests docker-compose.yml and the docker-compose.nats.yml overlay through
# `docker compose config` (interpolation and merge only: nothing is started, no
# daemon is needed):
#   * the base file (direct transport) needs no NATS_* variable
#   * the overlay refuses to start without NATS_EA_PASS or NATS_GO_PASS
#   * the merged config runs nats:2.15.3 with docker/nats/nats.conf and its
#     users.conf (one user per node: node "default"), points the EA at it
#     (GOBRIDGE_TRANSPORT=nats, NATS_HOST=nats, node default, password, WS
#     port; no NATS_EA_USER, so the EA logs in as ea-default) and runs the app
#     with -transport nats
#   * nats, mt5 and app share one network (the EA and the app reach "nats")
#   * the EA's default WebSocket port is the one docker/nats/nats.conf opens
#   * MT5_IMAGE / APP_IMAGE pick the images (scripts/e2e.sh --compose uses them)
# --env-file /dev/null: compose would otherwise read $root/.env, so the result
# would depend on the developer's settings (and the passwords a filled-in .env
# holds would hide a :? guard that the direct setup trips over).
# Run: bash docker/mt5/test/compose_nats_test.sh
set -u
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
docker compose version >/dev/null 2>&1 || { echo "FAIL: docker compose not available"; exit 1; }
fail=0
cfg() { # env assignments... -- compose files... -> config as JSON on stdout, errors on stderr
  local envs=()
  while [ "$1" != -- ]; do envs+=("$1"); shift; done
  shift
  local f=()
  for x in "$@"; do f+=(-f "$root/$x"); done
  env -i PATH="$PATH" HOME="$HOME" "${envs[@]}" \
    docker compose --project-directory "$root" --env-file /dev/null -p cfgtest "${f[@]}" config --format json
}
# query JSON EXPR: print the value of a Python expression over the config `c`
# (or, when compose printed an error instead of JSON, that error's last line).
query() {
  python3 -I -c '
import json, sys
s = sys.stdin.read()
try:
    c = json.loads(s)
except ValueError:
    sys.exit("not JSON: " + (s.strip().splitlines() or [""])[-1])
print(eval(sys.argv[1]))' "$1"
}
check() { # name, got, want
  if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: got [$2] want [$3]"; fail=1; fi
}

out=$(cfg GOBRIDGE_TOKEN=t -- docker-compose.yml 2>&1)
check "base needs no NATS settings" "$(query 'sorted(c["services"])' <<<"$out" 2>&1)" "['app', 'mt5']"
check "base default images" "$(query 'c["services"]["mt5"]["image"]+" "+c["services"]["app"]["image"]' <<<"$out" 2>&1)" \
  "gomql5/mt5:local gomql5/basic:local"
out=$(cfg GOBRIDGE_TOKEN=t MT5_IMAGE=x/mt5:1 APP_IMAGE=x/app:1 -- docker-compose.yml 2>&1)
check "MT5_IMAGE/APP_IMAGE" "$(query 'c["services"]["mt5"]["image"]+" "+c["services"]["app"]["image"]' <<<"$out" 2>&1)" "x/mt5:1 x/app:1"

for missing in NATS_EA_PASS NATS_GO_PASS; do
  envs=(GOBRIDGE_TOKEN=t NATS_EA_PASS=e NATS_GO_PASS=g)
  envs=("${envs[@]/#$missing=*/$missing=}")
  if out=$(cfg "${envs[@]}" -- docker-compose.yml docker-compose.nats.yml 2>&1); then
    check "overlay without $missing fails" "exit 0" "an error"
  else
    check "overlay without $missing fails" "$(grep -c "required variable $missing is missing a value: set $missing in .env" <<<"$out" | sed 's/^[1-9][0-9]*$/found/')" found
  fi
done

out=$(cfg GOBRIDGE_TOKEN=t NATS_EA_PASS=e NATS_GO_PASS=g -- docker-compose.yml docker-compose.nats.yml 2>&1)
n='c["services"]["nats"]'
m='c["services"]["mt5"]["environment"]'
a='c["services"]["app"]'
check "nats service" "$(query "${n}[\"image\"]+' '+' '.join(${n}[\"command\"])" <<<"$out" 2>&1)" "nats:2.15.3 -c /etc/nats/nats.conf"
check "nats.conf and users.conf mounted read-only" "$(query "[(v['source'][len('$root'):], v['target'], v.get('read_only')) for v in ${n}['volumes']]" <<<"$out" 2>&1)" \
  "[('/docker/nats/nats.conf', '/etc/nats/nats.conf', True), ('/docker/nats/users.conf', '/etc/nats/users.conf', True)]"
check "nats passwords (users.conf variables)" "$(query "' '.join(k+'='+v for k, v in sorted(${n}['environment'].items()))" <<<"$out" 2>&1)" \
  "NATS_EA_PASS_default=e NATS_GO_PASS=g"
# The node the shipped users.conf has a user for, and the password variable it reads.
# shellcheck disable=SC2016 # the $ is the literal of users.conf
usersnode=$(sed -n 's/^  {user: ea-\([^,]*\), password: \$NATS_EA_PASS_\([^,]*\),.*/\1 \2/p' "$root/docker/nats/users.conf")
check "users.conf has one EA user, node default" "$usersnode" "default default"
check "EA on nats" "$(query "' '.join(k+'='+${m}[k] for k in ['GOBRIDGE_TRANSPORT','NATS_HOST','NATS_WS_PORT','NATS_PORT','GOBRIDGE_NODE','NATS_EA_PASS'])" <<<"$out" 2>&1)" \
  "GOBRIDGE_TRANSPORT=nats NATS_HOST=nats NATS_WS_PORT=8080 NATS_PORT=4222 GOBRIDGE_NODE=default NATS_EA_PASS=e"
check "EA user not set (the EA logs in as ea-<node>)" "$(query "'NATS_EA_USER' in ${m}" <<<"$out" 2>&1)" "False"
check "app on nats" "$(query "' '.join(${a}['command'])+' '+${a}['environment']['NATS_GO_USER']+' '+${a}['environment']['NATS_GO_PASS']" <<<"$out" 2>&1)" \
  "-transport nats -nats-url nats://nats:4222 -symbol EURUSD -ticks 0 go g"
check "one network for nats, mt5 and app" "$(query "[sorted(c['services'][s]['networks']) for s in ['nats','mt5','app']]" <<<"$out" 2>&1)" \
  "[['bridge'], ['bridge'], ['bridge']]"
# The port nats.conf's websocket block opens (the EA's first choice).
wsport=$(sed -n '/^websocket {/,/^}/s/^ *port: *//p' "$root/docker/nats/nats.conf")
check "nats.conf has a websocket port" "$(grep -cx '[0-9][0-9]*' <<<"$wsport")" 1
check "EA WebSocket port defaults to nats.conf's" "$(query "${m}['NATS_WS_PORT']" <<<"$out" 2>&1)" "$wsport"
check "depends on nats" "$(query "sorted(c['services']['mt5']['depends_on'])+sorted(${a}['depends_on'])" <<<"$out" 2>&1)" "['app', 'nats', 'nats']"
out=$(cfg GOBRIDGE_TOKEN=t NATS_EA_PASS=e NATS_GO_PASS=g NATS_WS_PORT=8081 -- docker-compose.yml docker-compose.nats.yml 2>&1)
check "NATS_WS_PORT override" "$(query "${m}['NATS_WS_PORT']" <<<"$out" 2>&1)" "8081"
exit $fail
