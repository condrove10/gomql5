# tooling

## Purpose
- Verification tooling for gomql5: the Makefile and `scripts/session.sh` run every layer into one secret-redacted log and evidence bundle under `session-out/`.
- `scripts/e2e.sh` runs the real terminal next to `examples/basic` (or `tools/e2eprobe`) over one transport per run: `nats-ws` (the default), `nats-tcp`, or `direct` (opt-in); `--check` adds large, clients, restart, node or reconnect.
- `scripts/goldrec-e2e.sh` (recorder, named stages) takes the same `--transport` list, default `nats-ws`; `scripts/envlint.sh` lints `.env` before it is sourced.
- `tools/e2eprobe` (Go) is the probe app, NATS by default (`-transport direct` opt-in); `tools/fakenats` (Go) is a scripted fake NATS server, run against the real EA by `scripts/fakenats-ea.sh`; `tools/natsusers` writes a per-node users file for nats.conf.
- `make session` passes `SESSION_TRANSPORTS` (`nats-ws,direct`, set in `scripts/session.sh`) to `e2e`, `e2e-goldrec` and `e2e-live`, and runs `e2e-live-nats` with `nats-ws,nats-tcp`. The live steps need `MT5_*`.

## Flows

Call flow: `make session` through `session.sh` steps.

```mermaid
flowchart TD
  Make["make session"] --> SS["scripts/session.sh"]
  SS --> EL["envlint.sh gate, rc 11"]
  EL --> Src[".env sourced if present"]
  Src --> Step["step NAME CMD"]
  Step --> Check["s_check: go vet, go test -race"]
  Step --> Shell["s_shell: docker/mt5/test/*_test.sh"]
  Step --> Image["s_image: e2e.sh --build --image-only"]
  Step --> E2E["s_e2e: e2e.sh --transport SESSION_TRANSPORTS (nats-ws,direct)"]
  Step --> EG["s_e2e_goldrec: goldrec-e2e.sh, EURUSD, restart"]
  Step --> EL2["s_e2e_live: goldrec-e2e.sh --require-live (nats-ws,direct), MT5_* required"]
  Step --> LN["s_e2e_live_nats: e2e.sh --account (nats-ws,nats-tcp), MT5_* required"]
  Step --> Bundle["secret scan, summary, tar.gz"]
```

One transport run of `scripts/e2e.sh --transport LIST`:

```mermaid
flowchart TD
  A["e2e.sh --transport nats-ws,nats-tcp"] --> B["run_one per transport"]
  B --> C{"direct?"}
  C -- yes --> D["start_host: app on 127.0.0.1, terminal on host network"]
  C -- no --> E["start_host: NET, nats container with users.conf"]
  E --> F["wait for Server is ready, docker port"]
  F --> G["app: e2eprobe or examples/basic with -transport nats"]
  G --> H["terminal container: GOBRIDGE_TRANSPORT nats, NATS_EA_PASS"]
  D --> I["wait_tick: first tick in the app log"]
  H --> I
  I --> J["checks: large, clients, restart, node, reconnect"]
  J --> K["PASS or FAIL line, evidence under the run dir"]
```

The probe's checks (`tools/e2eprobe`):

```mermaid
flowchart LR
  A["realMain parses -transport, -checks"] --> B["probe.run connects through natsbridge"]
  B --> C["tickAfterSubscribe"]
  C --> D["large: response near MAX_FRAME or max_payload"]
  C --> E["clients: second Go client, discover"]
  C --> F["restart: -disrupt, then discoverAccept"]
  C --> G["node: -set-login, nodeChange"]
  C --> H["reconnect: EA redials after disruption"]
```

fakenats-ea run (`scripts/fakenats-ea.sh`):

```mermaid
flowchart TD
  A["fakenats-ea.sh: image_current or --build"] --> B["container: compiled EA, GOBRIDGE_TRANSPORT nats"]
  B --> C["fakenats run: natsfake Listen on tcp and ws"]
  C --> D["scenarios play faults and lifecycle"]
  D --> E["fakenats.log and results.json"]
  E --> F["fakenats checklog reads MQL5/Logs"]
  F --> G["ok or FAIL line per check"]
```

Per-node users file (`tools/natsusers`):

```mermaid
flowchart LR
  A["NATS_EA_NODES"] --> B["ParseNodes"]
  B --> C["UsersConf: refuses reserved or invalid nodes"]
  C --> D["users.conf written with -o"]
  D --> E["mounted as /etc/nats/users.conf"]
```

## Key symbols

| Symbol | Kind | Path | Grep anchor | Role |
|---|---|---|---|---|
| step | shell function | scripts/session.sh | `step() { # NAME CMD` | Runs one named step and records PASS, FAIL or SKIP (rc 77 is SKIP) |
| SESSION_TRANSPORTS | shell variable | scripts/session.sh | `SESSION_TRANSPORTS=nats-ws,direct` | Transport list of the session's e2e, e2e-goldrec and e2e-live steps; NATS first, direct kept |
| s_e2e | shell function | scripts/session.sh | `s_e2e() { scripts/e2e.sh` | The session's e2e step: `--transport "$SESSION_TRANSPORTS"` |
| s_e2e_live | shell function | scripts/session.sh | `s_e2e_live() {` | Live-account step (goldrec-e2e, `--require-live`, SESSION_TRANSPORTS); refuses with rc 10 when named and MT5_* is missing |
| s_e2e_live_nats | shell function | scripts/session.sh | `s_e2e_live_nats() {` | Live NATS step: `e2e.sh --account --transport nats-ws,nats-tcp`; same MT5_* rule |
| envlint | shell script | scripts/envlint.sh | `envlint: unsafe line` | Rejects any .env line the shell would run; prints the key, never the value |
| --transport option | case arm | scripts/e2e.sh | `--transport) val "$1" "${2:-}"; TRANSPORTS=$2; shift ;;` | Sets the transport list (nats-ws default, nats-tcp, direct opt-in) |
| goldrec-e2e --transport option | case arm | scripts/goldrec-e2e.sh | `usage_err "--transport needs a value"; TRANSPORTS=$2` | Sets the recorder's transport list; default `TRANSPORTS=nats-ws` |
| --check option | case arm | scripts/e2e.sh | `--check) val "$1" "${2:-}"; CHECKS=$2; shift ;;` | Sets the checks (tick, large, clients, restart, node, reconnect) |
| app_cmd | shell function | scripts/e2e.sh | `app_cmd() {` | Chooses examples/basic or e2eprobe and its checks |
| start_host | shell function | scripts/e2e.sh | `start_host() {` | Starts the app and terminal (direct) or the nats container, network and terminal (nats-*) |
| start_compose | shell function | scripts/e2e.sh | `start_compose() {` | The same run through docker-compose (--compose) |
| NATS server run | shell function | scripts/lib/nats.sh | `nats_run() {` | Starts nats:2.15.3 (`docker run -d`) with docker/nats/nats.conf and users.conf read-only; e2e.sh and goldrec-e2e.sh both call it |
| wait_tick | shell function | scripts/e2e.sh | `wait_tick() {` | Waits for the first tick (and the probe's checks) |
| run_one | shell function | scripts/e2e.sh | `run_one() {` | One transport end to end; prints its PASS or FAIL line |
| PASS line | output | scripts/e2e.sh | `say "PASS $t: $conn` | Result line naming the transport, connection and tick |
| e2eprobe flags | flag set | tools/e2eprobe/main.go | `checks := fs.String("checks"` | `-transport`, `-nats-url`, `-checks`, `-disrupt`, `-set-login`, `-node-logins` |
| realMain | function | tools/e2eprobe/main.go | `func realMain(args []string, stdout, stderr io.Writer) int {` | Parses flags, builds the probe, runs the checks |
| probe.run | method | tools/e2eprobe/probe.go | `func (p *probe) run(` | Connects, waits for a tick, then runs each requested check |
| probe.clients | method | tools/e2eprobe/probe.go | `func (p *probe) clients(` | Two Go clients on one node: the subscription set is the EA's, shared, and discover resets it |
| probe.restart | method | tools/e2eprobe/probe.go | `func (p *probe) restart(` | Replaces the Terminal after a Go restart; a new subscribe_ticks brings a tick at once |
| probe.nodeChange | method | tools/e2eprobe/probe.go | `func (p *probe) nodeChange(` | Sets the next login with -set-login and returns the Terminal for the new node |
| fakenats flags | flag set | tools/fakenats/main.go | `fs.StringVar(&cfg.tcp, "tcp", ":4222"` | Listen addresses, node id and the user the EA must send |
| fakenats run | function | tools/fakenats/main.go | `func run(args []string, stdout io.Writer) int {` | Starts natsfake and the chosen scenarios |
| scenarioI | function | tools/fakenats/lifecycle.go | `func scenarioI(` | Discover scenario: the EA answers at once and clears its tick subscriptions first |
| WSMode | type | tools/fakenats/natsfake/server.go | `type WSMode int32` | WebSocket upgrade answer: 101 accept or 400 refuse |
| natsfake Handshake | function | tools/fakenats/natsfake/session.go | `func Handshake(ctx context.Context, c *Conn, o Opts)` | Fake server side of the hello exchange |
| scenarioY | function | tools/fakenats/lifecycle.go | `func scenarioY(` | Shutdown cases: bye on the session, bye on a fresh connection, no bye for an unannounced session |
| checklog | function | tools/fakenats/checklog.go | `func checklog(args []string, stdout io.Writer) int {` | Checks the EA's Experts log against the scenario results |
| fakenats-ea run | shell statement | scripts/fakenats-ea.sh | `E2E_IMAGE=$IMAGE scripts/e2e.sh --build --image-only` | Builds the image when it is not current |
| fakenats-ea target | Makefile target | Makefile | `fakenats-ea: ## the compiled EA` | `make fakenats-ea`: scenarios against the compiled EA |
| UsersConf call | statement | tools/natsusers/main.go | `conf, err := natsbridge.UsersConf(natsbridge.ParseNodes(*nodes))` | Renders the users file from the node list |
| GOTMPDIR | Makefile variable | Makefile | `GOTMPDIR := $(shell bash scripts/gotmpdir.sh)` | Picks a Go work dir that is not a noexec /tmp |

## Contract

| Endpoint or message | Server | Client | Payload |
|---|---|---|---|
| NATS subjects under test | `tools/fakenats` natsfake (scripted server) | the real EA (GoBridge.mq5, `nats` transport) | the subjects in protocol.md: `gomql5.hello.<node>`, `gomql5.discover`, `gomql5.<node>.rpc`, `gomql5.<node>.evt.<kind>`, `gomql5.bye.<node>` |
| probe checks | `examples/basic` or the app built from it (mt5.Terminal over natsbridge) | `tools/e2eprobe` | each check prints `<check>: ok` on success; e2e.sh copies those lines into the PASS report |
| e2e transport result | the terminal and app containers | `scripts/e2e.sh` | the app log line ` NATS node=... transport=<nats-ws or nats-tcp>` and `reconnect: ok ... transport=`, matched per transport |

## Dependencies

| Direction | Area | Through |
|---|---|---|
| tooling to image | image | `scripts/e2e.sh` builds docker/mt5 and runs `nats:2.15.3` with docker/nats/nats.conf and users.conf; the compose tests run `docker compose config` on both files |
| tooling to ea | ea | `scripts/fakenats-ea.sh` bind-mounts mql5/ and compiles it in the container; `scripts/e2e.sh --check node` compiles a copy with a login-file define |
| tooling to client | client | `tools/e2eprobe` imports mt5, mt5/natsbridge and mt5/mt5test; `tools/natsusers` calls natsbridge.UsersConf; `examples/basic` is built and run |
| tooling to protocol | protocol | e2eprobe pins the hello and discover rules; fakenats checks frames and subjects the EA sends |
| tooling to apps | apps | `goldrec-e2e.sh` runs `goldrec -check-live` and `goldrec -source api -once`; `examples/basic` is shared with e2e.sh |
| image to tooling | image | `docker/mt5/test/*_test.sh` exercise `docker/mt5/lib.sh`, `entrypoint.sh` and the compose overlay; `scripts/mt5ctl.sh` sources the container's `lib.sh` |
