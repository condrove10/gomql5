# shellcheck shell=bash
# shellcheck disable=SC2034 # NATS_ERR, NATS_PASSVARS and NATS_TERM_ENV are the sourcing script's
# nats.sh - the NATS host-mode helpers shared by scripts/e2e.sh and
# scripts/goldrec-e2e.sh (sourced from the repository root): the nats server
# container, its users file (tools/natsusers) and the terminal's NATS settings.
#
# Passwords never reach an argv (ps shows argv to every user on the host):
# each one is exported in a subshell and docker takes it by name (-e NAME).
# nats.conf has one user per node (docs/protocol.md, "Auth"), whose password
# is NATS_EA_PASS_<node> ('-' written as '_'); a node can be the login, so the
# node list goes to tools/natsusers by environment and, with a names file, the
# password variables' names go to docker in a file.

NATS_IMAGE=nats:2.15.3
# nats-tcp: the EA's WebSocket port. nats.conf opens 4222 and 8080 only, so the
# connection to 8081 is refused and the EA falls back to 4222.
NATS_CLOSED_WS_PORT=8081
NATS_ERR="" NATS_PASSVARS=() NATS_TERM_ENV=()

# nats_ws_port TRANSPORT: the WebSocket port the EA is given for nats-ws (the
# one nats.conf opens) or nats-tcp (a closed one: the EA must fall back to TCP).
nats_ws_port() {
  case $1 in
    nats-tcp) echo "$NATS_CLOSED_WS_PORT" ;;
    *) echo 8080 ;;
  esac
}

# nats_randhex: a random password (24 hex digits).
nats_randhex() { od -An -N12 -tx1 /dev/urandom | tr -d ' \n'; }

# nats_users_conf NATSUSERS FILE NODES: the users file for NODES (spaces or
# commas), written by the tools/natsusers binary NATSUSERS. The nodes go by
# environment (NATS_EA_NODES): one can be the login, which is in no argv.
nats_users_conf() { NATS_EA_NODES="$3" "$1" -o "$2"; }

# nats_passvars NODES [NAMES_FILE]: sets NATS_PASSVARS, the docker arguments
# that hand the nats server one EA password variable per node, by name. With
# NAMES_FILE the names are written there and passed as --env-file (docker
# takes each value from its environment), so a node that is the login is in
# no argv either.
nats_passvars() {
  local n
  NATS_PASSVARS=()
  if [ -n "${2:-}" ]; then
    for n in $1; do echo "NATS_EA_PASS_${n//-/_}"; done >"$2"
    NATS_PASSVARS=(--env-file "$2")
  else
    for n in $1; do NATS_PASSVARS+=(-e "NATS_EA_PASS_${n//-/_}"); done
  fi
}

# nats_run CONTAINER NETWORK PUBLISH USERS_CONF NODES EA_PASS GO_PASS: starts
# the nats server (docker/nats/nats.conf, USERS_CONF as its users file) on
# NETWORK, port 4222 published as PUBLISH (e.g. 127.0.0.1::4222). Every node's
# EA password is EA_PASS (the EA has one InpNatsPass), the Go user's GO_PASS;
# the names come from NATS_PASSVARS (nats_passvars NODES first).
nats_run() {
  local c=$1 net=$2 pub=$3 users=$4 nodes=$5 eap=$6 gop=$7
  (
    for n in $nodes; do export "NATS_EA_PASS_${n//-/_}=$eap"; done
    export NATS_GO_PASS="$gop"
    docker run -d --name "$c" --network "$net" -p "$pub" \
      "${NATS_PASSVARS[@]}" -e NATS_GO_PASS -v "$(pwd)/docker/nats/nats.conf:/etc/nats/nats.conf:ro" \
      -v "$users:/etc/nats/users.conf:ro" \
      "$NATS_IMAGE" -c /etc/nats/nats.conf >/dev/null
  )
}

nats_running() { [ "$(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = "true" ]; }

# nats_wait_ready CONTAINER SECONDS POLL: 0 once the server logs 'Server is
# ready'; else NATS_ERR says why (exited, or not ready within SECONDS) and 1.
nats_wait_ready() {
  local c=$1 deadline=$((SECONDS + $2))
  NATS_ERR=""
  until docker logs "$c" 2>&1 | grep -q 'Server is ready'; do
    nats_running "$c" || { NATS_ERR="nats server exited: $(docker logs "$c" 2>&1 | tail -1)"; return 1; }
    [ $SECONDS -lt $deadline ] || { NATS_ERR="nats server not ready within ${2}s"; return 1; }
    sleep "$3"
  done
}

# nats_addr CONTAINER: the host address (host:port) port 4222 is published on;
# empty when there is none.
nats_addr() { docker port "$1" 4222/tcp | head -1; }

# nats_terminal_env CONTAINER WS_PORT: sets NATS_TERM_ENV, the terminal's NATS
# settings: the EA reaches the nats server CONTAINER by name on its network,
# WebSocket port WS_PORT. The EA password goes by name: run docker with
# NATS_EA_PASS in its environment.
nats_terminal_env() {
  NATS_TERM_ENV=(-e GOBRIDGE_TRANSPORT=nats -e NATS_HOST="$1" -e NATS_WS_PORT="$2" -e NATS_EA_PASS)
}
