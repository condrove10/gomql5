#!/bin/bash
# Tests docker-compose.yml (the NATS setup, the default) and
# docker-compose.direct.yml (the direct link, opt-in) through
# `docker compose config` (interpolation and merge only: nothing is started, no
# daemon is needed):
#   * docker-compose.yml refuses to start without NATS_EA_PASS or NATS_GO_PASS
#     and needs no GOBRIDGE_TOKEN (nothing in it reads one)
#   * it runs nats:2.15.3 with docker/nats/nats.conf and its users.conf (one
#     user per node: node "default"), points the EA at it
#     (GOBRIDGE_TRANSPORT=nats, NATS_HOST=nats, node default, password, WS
#     port; no NATS_EA_USER, so the EA logs in as ea-default) and runs the app
#     with -transport nats
#   * nats, mt5 and app share one network (the EA and the app reach "nats")
#   * the EA's default WebSocket port is the one docker/nats/nats.conf opens
#   * docker-compose.direct.yml is used on its own (an overlay on
#     docker-compose.yml would inherit its :? guards: compose interpolates
#     every file it loads before merging): it needs GOBRIDGE_TOKEN and no
#     NATS_* variable, sets GOBRIDGE_TRANSPORT=direct (the image's default is
#     nats) and runs the app with -transport direct -listen :7788
#   * both files build and run the same mt5 and app images the same way (only
#     the transport settings differ), so the two cannot drift apart
#   * MT5_IMAGE / APP_IMAGE pick the images (scripts/e2e.sh --compose uses them)
#   * docker-compose.nats.yml, the former overlay, is gone
# --env-file /dev/null: compose would otherwise read $root/.env, so the result
# would depend on the developer's settings (and the passwords a filled-in .env
# holds would hide a :? guard).
# Run: bash docker/mt5/test/compose_test.sh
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
guard() { # name, missing variable, compose file, env assignments...: compose must refuse with the .env hint
  local name=$1 missing=$2 file=$3 out
  shift 3
  if out=$(cfg "$@" -- "$file" 2>&1); then
    check "$name" "exit 0" "an error"
  else
    check "$name" "$(grep -c "required variable $missing is missing a value: set $missing in .env" <<<"$out" | sed 's/^[1-9][0-9]*$/found/')" found
  fi
}

# --- docker-compose.yml: NATS --------------------------------------------------
for missing in NATS_EA_PASS NATS_GO_PASS; do
  envs=(NATS_EA_PASS=e NATS_GO_PASS=g)
  envs=("${envs[@]/#$missing=*/$missing=}")
  guard "docker-compose.yml without $missing fails" "$missing" docker-compose.yml "${envs[@]}"
done

out=$(cfg NATS_EA_PASS=e NATS_GO_PASS=g -- docker-compose.yml 2>&1)
n='c["services"]["nats"]'
m='c["services"]["mt5"]["environment"]'
a='c["services"]["app"]'
check "nats needs no GOBRIDGE_TOKEN" "$(query 'sorted(c["services"])' <<<"$out" 2>&1)" "['app', 'mt5', 'nats']"
check "no token anywhere" "$(query "[s for s in c['services'] if 'GOBRIDGE_TOKEN' in (c['services'][s].get('environment') or {})]" <<<"$out" 2>&1)" "[]"
check "default images" "$(query 'c["services"]["mt5"]["image"]+" "+c["services"]["app"]["image"]' <<<"$out" 2>&1)" \
  "gomql5/mt5:local gomql5/basic:local"
check "nats service" "$(query "${n}[\"image\"]+' '+' '.join(${n}[\"command\"])" <<<"$out" 2>&1)" "nats:2.15.3 -c /etc/nats/nats.conf"
check "nats.conf and users.conf mounted read-only" "$(query "[(v['source'][len('$root'):], v['target'], v.get('read_only')) for v in ${n}['volumes']]" <<<"$out" 2>&1)" \
  "[('/docker/nats/nats.conf', '/etc/nats/nats.conf', True), ('/docker/nats/users.conf', '/etc/nats/users.conf', True)]"
check "nats passwords (users.conf variables)" "$(query "' '.join(k+'='+v for k, v in sorted(${n}['environment'].items()))" <<<"$out" 2>&1)" \
  "NATS_EA_PASS_default=e NATS_GO_PASS=g"
check "nats publishes no port" "$(query "${n}.get('ports', [])" <<<"$out" 2>&1)" "[]"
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
check "mt5 and app depend on nats" "$(query "sorted(c['services']['mt5']['depends_on'])+sorted(${a}['depends_on'])" <<<"$out" 2>&1)" "['nats', 'nats']"
nats_cfg=$out
out=$(cfg NATS_EA_PASS=e NATS_GO_PASS=g NATS_WS_PORT=8081 -- docker-compose.yml 2>&1)
check "NATS_WS_PORT override" "$(query "${m}['NATS_WS_PORT']" <<<"$out" 2>&1)" "8081"
out=$(cfg NATS_EA_PASS=e NATS_GO_PASS=g MT5_IMAGE=x/mt5:1 APP_IMAGE=x/app:1 -- docker-compose.yml 2>&1)
check "MT5_IMAGE/APP_IMAGE" "$(query 'c["services"]["mt5"]["image"]+" "+c["services"]["app"]["image"]' <<<"$out" 2>&1)" "x/mt5:1 x/app:1"

# --- docker-compose.direct.yml: the direct link, on its own -------------------
guard "docker-compose.direct.yml without GOBRIDGE_TOKEN fails" GOBRIDGE_TOKEN docker-compose.direct.yml
out=$(cfg GOBRIDGE_TOKEN=t -- docker-compose.direct.yml 2>&1)
check "direct needs no NATS settings" "$(query 'sorted(c["services"])' <<<"$out" 2>&1)" "['app', 'mt5']"
check "no NATS variable anywhere" "$(query "[s+'.'+k for s in c['services'] for k in (c['services'][s].get('environment') or {}) if k.startswith('NATS_')]" <<<"$out" 2>&1)" "[]"
check "EA on direct" "$(query "' '.join(k+'='+${m}[k] for k in ['GOBRIDGE_TRANSPORT','GOBRIDGE_HOST','GOBRIDGE_PORT','GOBRIDGE_TOKEN'])" <<<"$out" 2>&1)" \
  "GOBRIDGE_TRANSPORT=direct GOBRIDGE_HOST=app GOBRIDGE_PORT=7788 GOBRIDGE_TOKEN=t"
check "app on direct" "$(query "' '.join(${a}['command'])+' '+${a}['environment']['GOBRIDGE_TOKEN']" <<<"$out" 2>&1)" \
  "-transport direct -listen :7788 -symbol EURUSD -ticks 0 t"
check "mt5 depends on app" "$(query "sorted(c['services']['mt5']['depends_on'])" <<<"$out" 2>&1)" "['app']"
direct_cfg=$out
out=$(cfg GOBRIDGE_TOKEN=t MT5_IMAGE=x/mt5:1 APP_IMAGE=x/app:1 -- docker-compose.direct.yml 2>&1)
check "direct MT5_IMAGE/APP_IMAGE" "$(query 'c["services"]["mt5"]["image"]+" "+c["services"]["app"]["image"]' <<<"$out" 2>&1)" "x/mt5:1 x/app:1"

# --- both: the same images, run the same way ----------------------------------
# Everything but the transport: the service keys other than environment,
# command and depends_on, the MT5_*/VNC_* variables, the top-level volumes
# and networks.
# shellcheck disable=SC2016 # Python, not shell
same='json.dumps({s: {k: (v if k != "environment" else {e: x for e, x in v.items() if e.startswith(("MT5_", "VNC_"))})
  for k, v in c["services"][s].items() if k not in ("command", "depends_on")} for s in ("mt5", "app")}
  | {"volumes": c.get("volumes"), "networks": c.get("networks")}, sort_keys=True)'
same=${same//$'\n'/}
nats_same=$(query "$same" <<<"$nats_cfg" 2>&1)
direct_same=$(query "$same" <<<"$direct_cfg" 2>&1)
check "mt5 and app run the same way in both files" "$direct_same" "$nats_same"
check "the comparison read both configs" "${nats_same:0:1}${direct_same:0:1}" "{{"
check "mt5 keeps its account and VNC settings" "$(query "sorted(k for k in ${m} if k.startswith(('MT5_', 'VNC_')))" <<<"$nats_cfg" 2>&1)" \
  "['MT5_LOGIN', 'MT5_PASSWORD', 'MT5_SERVER', 'MT5_SYMBOL', 'VNC_PASSWORD']"

check "docker-compose.nats.yml removed" "$([ -e "$root/docker-compose.nats.yml" ] && echo present || echo absent)" absent
exit $fail
