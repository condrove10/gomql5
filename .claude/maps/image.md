# image

## Purpose
- Builds the MetaTrader 5 container image (Wine staging on Debian trixie, headless Xvfb) with the GoBridge EA sources copied in and compiled at start-up.
- `entrypoint.sh` picks the transport (`GOBRIDGE_TRANSPORT`: `nats`, the default, or `direct`, opt-in), writes the EA preset and start-up config, and keeps `servers.dat` in sync with a state directory.
- `lib.sh` holds UI coordinates, the UI lock, `servers.dat` helpers and the chart timeframe helper. `allow-host.sh` adds the peer host (Go host, or NATS host) to the allowed-URL list.
- `docker/nats/` is the nats-server 2.15.3 config: `nats.conf` (ports, limits, WebSocket) and `users.conf` (one user per node). `docker-compose.yml` is the NATS setup (a `nats` service); `docker-compose.direct.yml` replaces it for the direct link (used alone, not as an overlay).
- No Go source lives here, so gopls has no symbols to report; Go-side users are in the client map.

## Flows

Build flow (Dockerfile stages):

```mermaid
flowchart TD
  A["ARG BASE_IMAGE: FROM ${BASE_IMAGE}"] --> B["apt: ca-certificates, xvfb, xdotool, imagemagick, tini"]
  B --> C["winehq-staging and i386 libs"]
  C --> D["COPY install-mt5.sh and RUN: wineboot, /auto install"]
  D --> E["dedup_dir: symlink builtin DLLs"]
  E --> F["COPY lib.sh to /usr/local/lib/gomql5/"]
  F --> G["COPY entrypoint.sh and allow-host.sh to /usr/local/bin/"]
  G --> H["COPY mql5/ to /opt/gobridge/mql5/"]
  H --> I["ENTRYPOINT tini -- entrypoint.sh"]
```

Transport selection at start-up (`entrypoint.sh`):

```mermaid
flowchart TD
  A["entrypoint.sh: case GOBRIDGE_TRANSPORT"] --> B{"nats?"}
  B -- no --> C["direct: needs GOBRIDGE_TOKEN, PEER_HOST GOBRIDGE_HOST, PEER_PORTS GOBRIDGE_PORT"]
  B -- yes --> D["nats: NATS_HOST nats, NATS_WS_PORT 8080, NATS_PORT 4222"]
  D --> E["NATS_EA_PASS required"]
  C --> F["write_utf16 GoBridge.set preset"]
  E --> F
  F --> G["nats: InpTransport, InpNatsWsPort, InpNatsPort, InpNatsUser, InpNatsPass, InpNode"]
  G --> H["auto_allow: allow-host.sh adds the peer host"]
  H --> I["bridge_connected PORT: ESTABLISHED connection in /proc/net/tcp"]
```

Compose (`docker-compose.yml`, NATS, the default; `docker-compose.direct.yml` is the direct opt-in, used alone):

```mermaid
flowchart LR
  B["docker-compose.yml"]
  B --> C["nats service: nats:2.15.3"]
  B --> D["mt5: GOBRIDGE_TRANSPORT nats, NATS_HOST nats, GOBRIDGE_NODE default"]
  B --> E["app: -transport nats, -nats-url nats://nats:4222"]
  C --> F["nats.conf includes users.conf"]
  F --> G["passwords read from the environment: NATS_EA_PASS_default, NATS_GO_PASS"]
  D --> C
  E --> C
```

Stop lifecycle (SIGTERM):

```mermaid
flowchart TD
  A["docker stop sends SIGTERM to tini"] --> B["tini forwards to entrypoint.sh"]
  B --> C["trap: graceful_stop"]
  C --> D["ui_lock 10"]
  D --> E["ui_close_terminal: Escape, then alt+F4"]
  E --> F["poll pgrep terminal64.exe up to 20 s"]
  F --> G["wineserver -k"]
  G --> H["servers_dat_save to GOMQL5_STATE_DIR"]
  H --> I["exit 0"]
```

servers.dat data flow:

```mermaid
flowchart LR
  A["MT5_SERVERS_DAT env file"] --> C["servers_dat_install"]
  B["GOMQL5_STATE_DIR/servers.dat"] --> C
  C --> D["SERVERS_DAT in mt5_config_dir: config or Config"]
  D --> E["terminal reads and rewrites servers.dat"]
  E --> F["servers_dat_save every 30 s"]
  E --> G["servers_dat_save at graceful stop"]
  F --> B
  G --> B
```

## Key symbols

| Symbol | Kind | Path | Grep anchor | Role |
|---|---|---|---|---|
| GOBRIDGE_TRANSPORT | env default | docker/mt5/entrypoint.sh | `GOBRIDGE_TRANSPORT must be 'direct' or 'nats'` | Selects nats or direct; anything else exits |
| transport default | shell default | docker/mt5/entrypoint.sh | `GOBRIDGE_TRANSPORT="${GOBRIDGE_TRANSPORT:-nats}"` | The image's default is nats; direct needs GOBRIDGE_TRANSPORT=direct and GOBRIDGE_TOKEN |
| NATS_PORT default | shell statement | docker/mt5/entrypoint.sh | `NATS_PORT="${NATS_PORT:-4222}"` | nats branch: host, WebSocket and TCP ports, required EA password |
| InpTransport preset | config key | docker/mt5/entrypoint.sh | `InpNatsPass=$NATS_EA_PASS` | Writes the NATS inputs into MQL5/Presets/GoBridge.set |
| entrypoint.sh | script | docker/mt5/entrypoint.sh | `wait "$TERM_PID"` | Start-up sequence, EA compile, preset and config writes, terminal launch |
| write_utf16 | shell function | docker/mt5/entrypoint.sh | `# Write $2 to file $1 as UTF-16LE with BOM and CRLF line endings` | Writes UTF-16LE with BOM and CRLF (MT5 ini and set format) |
| auto_allow | shell function | docker/mt5/entrypoint.sh | `auto_allow() {` | Retries allow-host.sh until bridge_connected sees the EA |
| graceful_stop | shell function | docker/mt5/entrypoint.sh | `graceful_stop() {` | SIGTERM handler: close the terminal cleanly, save servers.dat |
| dedup_dir | shell function | docker/mt5/install-mt5.sh | `dedup_dir() {` | Replaces identical Wine builtin DLLs with symlinks at build time |
| HOST usage guard | shell statement | docker/mt5/allow-host.sh | `HOST="${1:?usage: allow-host.sh <host>}"` | Requires the host argument for allow-host.sh |
| ui_lock | shell function | docker/mt5/lib.sh | `ui_lock() {` | Takes the shared UI lock (fd 9, flock) |
| ui_ea_chart_timeframe | shell function | docker/mt5/lib.sh | `ui_ea_chart_timeframe() {` | Activates the EA chart and switches it to M1 or M5 (EA re-inits in place) |
| UI_EA_CHART | coordinate constant | docker/mt5/lib.sh | `UI_EA_CHART="1000 600"` | Click point inside the EA's chart window |
| bridge_connected | shell function | docker/mt5/lib.sh | `awk -v p=":$hex"` | True when an ESTABLISHED TCP connection to the peer port exists |
| servers_dat_install | shell function | docker/mt5/lib.sh | `cp "$src" "$tmp" && mv -f "$tmp" "$dest"` | Atomically installs a servers.dat |
| servers_dat_save | shell function | docker/mt5/lib.sh | `mv -f "$tmp" "$dir/servers.dat"` | Copies the terminal's servers.dat to the state dir when it changed |
| nats.conf port | config key | docker/nats/nats.conf | `port: 4222` | Plain NATS client port: nats.go and the EA's fallback |
| nats.conf websocket | config block | docker/nats/nats.conf | `no_tls: true` | RFC 6455 listener on 8080, no TLS, no compression |
| nats.conf max_payload | config key | docker/nats/nats.conf | `max_payload: 33554432` | 32 MiB, matching MAX_FRAME and protocol.DefaultMaxFrame |
| nats.conf users | config block | docker/nats/nats.conf | `include "users.conf"` | Includes the per-node users inside the authorization block |
| users.conf go user | config entry | docker/nats/users.conf | `{user: go, password: $NATS_GO_PASS` | Go side: publish rpc and discover, subscribe hello, bye, evt and _INBOX |
| users.conf EA user | config entry | docker/nats/users.conf | `{user: ea-default, password: $NATS_EA_PASS_default` | Node `default`'s EA: own hello, bye, evt; rpc and discover in; allow_responses |
| nats service | compose service | docker-compose.yml | `image: nats:2.15.3` | nats-server with the two config files mounted read-only |
| mt5 NATS env | compose key | docker-compose.yml | `GOBRIDGE_NODE: default` | Pins the EA node to the one users.conf names |
| app NATS user | compose key | docker-compose.yml | `NATS_GO_USER: go` | The app's NATS login (`go`) and its password from NATS_GO_PASS (required with `:?`) |
| app command | compose key | docker-compose.yml | `command: ["-transport", "nats"` | The app runs `-transport nats -nats-url nats://nats:4222`; direct.yml runs `-transport direct -listen :7788` |
| direct compose | compose file | docker-compose.direct.yml | `GOBRIDGE_TRANSPORT: direct # the image's default is nats` | Direct link, opt-in: GOBRIDGE_TOKEN guard, app `-transport direct -listen :7788` |
| BASE_IMAGE | build arg | docker/mt5/Dockerfile | `FROM ${BASE_IMAGE}` | Base image selection (overridable for Docker Hub rate limits) |

## Contract

| Endpoint or message | Server | Client | Payload |
|---|---|---|---|
| NATS user `go` | nats-server, users.conf (`NATS_GO_PASS`) | mt5/natsbridge `Server` (nats.go) | publish `gomql5.*.rpc`, `gomql5.discover`; subscribe `gomql5.hello.*`, `gomql5.bye.*`, `gomql5.*.evt.>`, `_INBOX.>` |
| NATS user `ea-<node>` | nats-server, users.conf (`NATS_EA_PASS_<node>`) | GoBridge via InpNatsUser or `ea-<node>` | publish `gomql5.hello.<node>`, `gomql5.bye.<node>`, `gomql5.<node>.evt.>`; subscribe `gomql5.<node>.rpc`, `gomql5.discover`; one reply each (`allow_responses`) |
| WebSocket and TCP listeners | nats.conf `websocket` on 8080, `port` 4222 | Ws.mqh and Nats.mqh (WebSocket first, TCP fallback) | RFC 6455 upgrade, then NATS protocol; `max_payload` 32 MiB |
| EA start-up preset | entrypoint.sh writes MQL5/Presets/GoBridge.set | GoBridge.mq5 inputs | `InpTransport`, `InpNatsHost`, `InpNatsWsPort`, `InpNatsPort`, `InpNatsUser`, `InpNatsPass`, `InpNode` |

## Dependencies

| Direction | Area | Through |
|---|---|---|
| image -> ea | ea | Dockerfile `COPY mql5/` to /opt/gobridge/mql5; entrypoint compiles GoBridge.mq5 under Wine |
| ea -> image | ea | EA dials GOBRIDGE_HOST:GOBRIDGE_PORT (direct) or NATS_HOST at NATS_WS_PORT and NATS_PORT (nats); `bridge_connected` in lib.sh detects it |
| image -> protocol | protocol | entrypoint writes the direct inputs or the `InpNats*` and `InpNode` inputs into GoBridge.set |
| image -> client | client | GOBRIDGE_TOKEN equals mt5.Config.Token (direct); NATS_EA_PASS and NATS_GO_PASS are the passwords mt5/natsbridge's users log in with |
| image -> nats | nats (docker/nats) | docker-compose.yml `nats` service and its config; the users and subjects are in the Contract table |
| image -> apps | apps | docker-compose.yml `app` built from examples/basic/Dockerfile, run with `-transport nats` (docker-compose.direct.yml: `-transport direct`) |
| tooling -> image | tooling | scripts/e2e.sh builds the image and runs `nats:2.15.3` with docker/nats/nats.conf; scripts/fakenats-ea.sh bind-mounts mql5; scripts/mt5ctl.sh sources lib.sh |
| tests -> image | tooling | docker/mt5/test/compose_test.sh runs `docker compose config` on both files; transport_test.sh runs the entrypoint's transport switch |
