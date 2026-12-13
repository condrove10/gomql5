# Testing and verification playbook

How work on gomql5 is checked, and how to investigate when it isn't working.
Every command quoted here was run in sessions 1–2 (2026-11-04) against MT5 build
6295 on Wine 11.21.

## 1. Principles

1. **Each layer gets its own check, and each check is shown able to fail.**
   Inject the bug, watch the check go red, revert, watch it go green. A check
   you haven't seen fail isn't evidence.
2. **The real terminal is the final judge.** Unit tests and the FakeEA prove the
   Go side matches *our* model of MT5. Only the container proves MT5 agrees. Any
   change to the EA, the Docker image, or assumptions about MT5 behaviour ends with
   `scripts/e2e.sh` passing.
3. **Look, don't guess.** The terminal is a GUI with no window manager. When
   something doesn't happen, take a screenshot (`scripts/mt5ctl.sh`) before
   forming a theory. Most session-1/2 bugs were obvious on screen and invisible
   in logs.
4. **Quote evidence; label the rest.** Reports cite actual output (PASS line,
   compile `Result:`, screenshot path). Anything not run here (broker login,
   trading) is written down as *unverified* with the steps that would settle it.
5. **Every fixed bug leaves a regression test** at the cheapest layer that can
   catch it (Go test > shell test > e2e).

## 2. Verification layers

| layer | command | catches | cost |
|---|---|---|---|
| Go unit + FakeEA | `go vet ./... && go test -race -count=1 ./...` | framing, multiplexing, timeouts, decoding, params; `TestWireContract` pins method + params of every wrapper; runnable `Example*` functions | seconds |
| Go fuzz | `make fuzz` (or `go test -run '^$' -fuzz '^FuzzX$' -fuzztime 60s ./pkg`) | panics/hangs on hostile frames, request flattening, tick/rate decoding, vendor bodies, ledger files | 20 s per target |
| Container shell helpers | `for t in docker/mt5/test/*_test.sh; do bash "$t"; done` | entrypoint/lib logic (`/proc` parsing, name resolution, UI lock) | seconds |
| MQL5 compile | runs inside every container start; `scripts/mt5ctl.sh logs compile` | MQL5 syntax/API errors (e.g. `TERMINAL_TRADEAPI_DISABLED` doesn't exist in MQL5) | in e2e |
| End to end | `scripts/e2e.sh [--build] [--compose] [--transport direct,nats-ws,nats-tcp] [--check large,clients,restart,node,reconnect]` | everything between Go and the real terminal, over each transport; `--check large`: a 5 MB response from the compiled EA (through nats.conf's max_payload for nats-\*); `--check reconnect`: a nats server restart under the real EA (new session, subscriptions renewed); `clients`/`restart`/`node`: a second Go client, a Go restart and a node id change under the real EA | 1–2 min per transport (+~6 min build) |
| EA NATS client vs. a fake server | `make fakenats-ea` (`scripts/fakenats-ea.sh`) | the compiled EA's WebSocket/NATS client under scripted faults: split frames, server PING, auth errors, socket closes, refused upgrade, max_payload, discover, a silent server, bye on deinit and shutdown; with `--ws-port 0`, `--node`: TCP only, node resolution and validation (§3a) | ~8 min |
| NATS Go side and shipped config | `go test -race ./mt5/natsbridge/... ./mt5/mt5test/... ./tools/fakenats/...` | per-node users and subjects, hello/bye/discover, heartbeat timeouts, server shutdown; `docker/nats/nats.conf` is loaded by nats-server in `conf_test.go` and `wire_test.go`, and `TestPermissionsShippedConfig` checks its `max_payload` and the Go user's permissions; `WireEA` (the EA's bytes without nats.go) | seconds |
| Compose files | `bash docker/mt5/test/compose_test.sh` | `docker-compose.yml` (NATS, default) and `docker-compose.direct.yml` (opt-in): the `:?` guards, no token for NATS and no NATS variable for direct, the pinned `nats` image, the mounts, the EA and app settings, one network, both files running `mt5` and `app` the same way; through `docker compose config`, no daemon | seconds |
| Visual walkthrough | `scripts/mt5ctl.sh goto …` / `shot` | UI state, dialogs, EA log lines that never reach disk | seconds per screen |
| Broker / trading | `examples/basic -trade` on a demo account | real trade-server behaviour | **not run yet** |

Proving a check can fail: examples from sessions 1–2, each with a matching test.

| check | how it was made to fail |
|---|---|
| `protocol` tests | perl substitutions disabling the size limit, truncation handling, … |
| `docker/mt5/test/bridge_connected_test.sh` | old awk line that read a missing `/proc/net/tcp6` |
| `docker/mt5/test/resolve_host_test.sh` | dropping `\|\| true` after `getent` |
| `docker/mt5/test/ui_lock_test.sh` | replacing `flock` with `:` (output: `A1 B1 A2 …`) |
| `docker/mt5/test/e2e_argv_test.sh` | the pre-fix `env NATS_EA_PASS_default=… docker run` (passwords as `env` arguments) → `FAIL no password in any argv: a password value is in argv (env NATS_EA_PASS_default=<pw> …)` |
| `scripts/e2e.sh` | `--app-token` mismatch → `FAIL: … bad token`; `UI_OPTIONS_OK="10 10"` → `FAIL: no tick within 180s` (since the ea_timeout reason: `FAIL direct: reason=ea_timeout: the EA never connected within 180s; EA log: … connect 127.0.0.1:7788 not allowed (4014) …`, expected, not yet run); the nats-ws EA's password wrong (`InpNatsPass+"WRONG"` in both `Open` calls, via `E2E_MQL5`) → `FAIL nats-ws: reason=ea_timeout: the EA never connected within 150s; EA log: GoBridge 0.1.0: will connect to NATS at 172.30.0.2 (ws port 8080, tcp port 4222) ... GoBridge: NATS connect to 172.30.0.2 failed: ws: server closed the connection (1008 Authentication Failure); nats server: authentication error - User "ea-default"` (2026-12-12); the direct preset without `InpTransport=direct` (entrypoint.sh, in a separate image tag) → `FAIL direct: reason=ea_timeout: the EA never connected within 150s; EA log: GoBridge 0.1.0: will connect to NATS at 127.0.0.1 (ws port 8080, tcp port 4222) ... GoBridge: NATS connect to 127.0.0.1 failed: tcp: connect 127.0.0.1:4222 failed: 5272` (2026-12-12; the EA's default is NATS, so it loads: the journal says "loaded successfully", no `INIT_PARAMETERS_INCORRECT`) |
| `docker/mt5/test/e2e_transport_test.sh` | nats-tcp's WebSocket port set to the open 8080 → `FAIL direct,nats-ws,nats-tcp` (the fake EA reports nats-ws); the transport comparison removed → `FAIL transport mismatch fails …`; an empty hello transport accepted → `FAIL EA reports 'none' for nats-ws`; each liveness check in `wait_tick`/`start_host` deleted → `FAIL nats server dies` / `Go app exits` / `terminal dies` / `nats server exits before ready`; `until true` for the readiness wait → `FAIL terminal waits for the nats server`; no `cleanup_one` after a failed transport → `containers started [… t4stub-nats-ws-mt5 …] removed [… ]`; compose `CONTAINER` without `-1` → `container.log … No such container`; `APP_IMAGE` dropped from the compose env file → `FAIL compose nats-tcp: env file`; nats.conf's websocket port moved to 8081 → `FAIL NATS_CLOSED_WS_PORT is closed in nats.conf` |
| `scripts/e2e.sh --check` (real terminal, EA faults via `E2E_MQL5`) | `NatsConnect`/`NatsLost` keep `g_subs`/`g_sub_last` → `FAIL nats-ws: … probe: FAIL reconnect: no EURUSD tick within 1m0s of subscribe_ticks`; they keep `g_subs` and zero `g_sub_last` → `FAIL nats-tcp: … reconnect: tick from session … before Go subscribed`; `CJsonWriter.Add` never starts a new chunk (the quadratic builder) → `FAIL direct: … large: copy_rates_from_pos EURUSD M1 count=100000 after 30.06s: … context deadline exceeded`; `MAX_FRAME` 1 MiB → `FAIL direct: … large: … after 30.00s: … context deadline exceeded` (observed before F4, when direct mode dropped an oversized response without an error reply; since F4 the EA answers `mt5 error -1: response too large: <n> bytes` at once, and `E2E_LARGE_REFUSED=1` makes that run pass, while the old `HandleMessage` fails it on the 30 s timeout); nats.conf `max_payload: 1048576` → `FAIL nats-ws: … large: … mt5 error -1: response too large: payload of 5164057 bytes exceeds the server's max_payload 1048576`; the node-change branch of `NatsTimer` disabled → `FAIL nats-tcp: … probe: FAIL node: login 424242: no bye from node default session … within 1m0s`; discover keeps `g_subs` (the EA before fix F3) → expected `FAIL nats-ws: … clients: second client, subscribe_ticks EURUSD after its discover: no tick within 1m0s …` and, with `--check restart` alone, `restart: the restarted process's subscribe_ticks EURUSD: no tick within 1m0s …` (not yet run in a terminal); `unsubscribe_ticks("")` a no-op → `FAIL nats-tcp: … clients: first client, subscribe_ticks EURUSD after the second client's unsubscribe_ticks(all): no tick within 1m0s …` |
| `mt5` and `mt5/mt5test` tests (direct oversize, F4) | FakeEA refusing an envelope of exactly `MaxFrame` (`>=`) → `FAIL TestOversizeResponseIsError` "envelope of exactly MAX_FRAME 4096: … response too large: 4096 bytes"; refusing only above `MaxFrame+1` → "envelope of 4097 bytes … <nil>, want an E_FAIL error"; the message carrying `MaxFrame+1` instead of the envelope size → "message \"response too large: 4097 bytes\", want \"response too large: 8192 bytes\""; `SendFrameN`'s refusal block zeroing `n` or calling `Disconnect` → `FAIL TestFakeEAMatchesMQL5Source` "SendFrameN refusal: 0 matches" |
| `tools/e2eprobe` tests | quiet window skipped → `FAIL TestReconnectFails/EA_keeps_tick_subscriptions`; old terminal not awaited → `…/same_session`; a short result not asked again → `FAIL TestLargeRetriesShortResult`; a timeout or "too large" retried → `TestLargeFails/slow` (`sent 17 times, want 1`) / `…/too_large`; FakeEA dropping a response over `MaxFrame` (the old `HandleMessage`) → `TestLargeDirectTooLarge` and `TestLargeRefused` (`context deadline exceeded`); `-large-refused` without its pass case / accepting a whole result → `TestLargeRefused` / `TestLargeRefusedFails/whole_result`; the ping after the refusal not checked → `TestLargeRefusedFails/ping_swallowed` and `…/closed_after_the_refusal`; the refusal text accepted under a code other than `-1` → `…/refusal_text,_code_-2`; size or bar order unchecked → `…/short` / `…/not_increasing`; `-checks reconnect` allowed without nats → `FAIL TestUsage`; the model EA (`model_test.go`, one `modelFault` per departure): per-client subscriptions, unsubscribe-all keeping the other client's, discover keeping the subscriptions (cached or moving quote) or reconnecting or going unanswered (`mIgnoreDiscover`, with the model heartbeat slower than the discover bound; a second case puts a heartbeat just after Dial so a probe that skips the heartbeat wait fails), node change without bye / unnoticed / keeping subscriptions / over another transport → the matching `TestClientsFails`, `TestRestartFails`, `TestNodeFails` subtest |
| `docker/mt5/test/e2e_transport_test.sh` (`--check`) | nats liveness checked while the probe restarts it → `FAIL --check large,reconnect over direct,nats-ws: exit 1`; nats published on `127.0.0.1::4222` for reconnect → `nats port not fixed`; no `-disrupt` → `nats probe: …`; reconnect asked of direct → `direct probe: …`; the new session's transport not compared → `FAIL EA reconnects over another transport`; `^tick` as the probe's pass line → `FAIL probe check fails`; `E2E_MQL5` not mounted for nats → `E2E_MQL5 mounts`; check lines not printed → `no large line`; `E2E_LARGE_REFUSED` not passed on → `FAIL E2E_LARGE_REFUSED=1 passes -large-refused` |
| `docker/mt5/test/transport_test.sh` | preset writing `InpNatsHost=$NATS_HOST` (the unresolved service name) → `FAIL nats defaults`; the direct preset without `InpTransport=direct` → `FAIL direct opt-in`; the EA's `InpTransport` default back to `"direct"` → `FAIL EA InpTransport default: got [direct] want [nats]`; the entrypoint's default back to direct → `FAIL nats is the default` |
| NATS default, direct opt-in (`examples/basic`, `tools/e2eprobe`, `scripts/e2e.sh`, `scripts/goldrec-e2e.sh`) | `-transport` default back to `"direct"` → `FAIL TestDefaultTransportIsNATS` (both Go packages); `scripts/e2e.sh` without `-e GOBRIDGE_TRANSPORT=direct` or without `-transport direct` for the direct app → `FAIL direct still selectable: exit 1` (`e2e_transport_test.sh`); its default back to `direct` → `FAIL default is nats-ws: PASS line` and `FAIL direct: exit 0` (`e2e_account_test.sh`); `--compose` direct on docker-compose.yml → `FAIL compose direct: compose up`; `scripts/goldrec-e2e.sh --transport direct` without `GOBRIDGE_TRANSPORT=direct` → `FAIL verified PASS: terminal on the direct link` (`goldrec_e2e_state_test.sh`); its default back to `direct` → `FAIL default is nats-ws: PASS line naming nats-ws`, no break after a `--require-live` failure → `FAIL --require-live, rejected login: rc 23, no other transport: direct ran after the rejection`, the users file without the login's node → `FAIL MT5_LOGIN set: users file has default and the login's node`, the nats network left behind → `FAIL default is nats-ws: nats server or network not removed` (`goldrec_e2e_transport_test.sh`); the NATS Go password in the recorder's argv → `FAIL goldrec-e2e.sh nats-ws (default): no NATS/MT5 password or MT5_LOGIN in any argv: a secret is in argv` (`e2e_argv_test.sh`) |
| `docker/mt5/test/compose_test.sh` | `${NATS_EA_PASS:-}` instead of the `:?` guards in docker-compose.yml → `FAIL docker-compose.yml without NATS_EA_PASS fails`; `shm_size: 256m` in docker-compose.direct.yml → `FAIL mt5 and app run the same way in both files`; before the files existed (the old base and overlay) → `FAIL nats needs no GOBRIDGE_TOKEN`, `FAIL direct needs no NATS settings`, `FAIL docker-compose.nats.yml removed` |
| `mt5/natsbridge` tests | `TestNewSessionReplacesOld`, `TestBye`, `TestHeartbeatTimeout`: the old terminal not closed, the bye not closing its terminal, or the heartbeat timer never armed → `terminal still open after …`; `beat()` removed → `terminal closed: mt5: terminal connection closed`; `TestAcceptReturnsWhenConnCloses`: `Accept` not returning once the NATS connection closed for good → `Accept still waiting 5s after the Go connection closed for good` |
| `docker/mt5/test/app_dockerfile_test.sh` | `COPY go.mod ./` without go.sum → `FAIL build stage builds from its COPY lines: … missing go.sum entry … nats.go` |
| `docker/mt5/test/exectmp_test.sh` | `exectmp.sh` no longer exporting `TMPDIR` → `FAIL noexec TMPDIR (/tmp) is replaced` (and, on a noexec `/tmp`, 12 shell tests fail with `Permission denied`/rc 126); a test whose `mktemp` comes before `source "$(dirname "$0")/exectmp.sh"` → `FAIL <test> makes temp dirs … without sourcing exectmp.sh first` |

## 2a. One-command sessions (`make session`)

`scripts/session.sh` (behind every `make` verification target) runs the
layers in order and writes `session-out/<ts>/session.log`: each step's
command, output, duration and PASS/FAIL/SKIP, then a summary. It also writes
`session-out/<ts>.tar.gz` with every step's evidence. Credentials come from
`.env` or the environment, and their values are redacted from the log and
the bundle. Use it on a machine with normal network access and hand back the
bundle.

* **NATS first, direct kept.** NATS is the default and preferred transport:
  `make session` runs `e2e`, `e2e-goldrec` and `e2e-live` with
  `--transport nats-ws,direct` (each transport its own PASS/FAIL line and,
  for goldrec, its own `--out` subdirectory), then `e2e-live-nats`
  (`scripts/e2e.sh --account --transport nats-ws,nats-tcp`).
  `docker/mt5/test/session_steps_test.sh` pins this.
* `make e2e-live` and `make e2e-live-nats` need `MT5_*`: the default run
  skips them without it; named on the command line they never skip and fail
  with `reason=env_missing` (rc 10). A live PASS means rules L1 to L7 below
  all hold, the run prints a `LIVE PASS <transport>:` line per transport, and
  `result.txt` holds `reason=ok rc=0`. With `--require-live` a failed
  transport stops the list: the login is not sent again.
* **1-minute live budget.** The first live tick must be recorded within
  `LIVE_BUDGET` seconds (default 60; `goldrec-e2e.sh --live-budget S`) of
  the terminal container starting, and again after the restart (a fresh
  container, timed from its own start). Otherwise it fails with the elapsed
  seconds and the phase reached: container started → EA connected
  (`terminal_connected`) → trade server connected (latest `terminal_info`)
  → first live tick. Each run prints, and writes to `timings.txt`, e.g.
  `start: ea_connected=11s trade_server=18s first_live_tick=24s (budget
  60s)`. The rest of `--min-ticks` may take longer, up to `--timeout` from
  the container start. `docker/mt5/test/goldrec_e2e_budget_test.sh` tests
  this logic without Docker. A LIVE PASS whose first live tick came after 30 s
  (the target) also prints `[goldrec-e2e] note: first live tick after Ns`; it
  never changes the result.
* The login is config-only. `MT5_SERVER` must be `address:port` or a name
  listed in `config/servers.dat`: set `MT5_SERVERS_DAT` to a desktop MT5's
  copy (*File → Open Data Folder* → `config/servers.dat`). `mt5-state/`
  keeps the terminal's copy between sessions. The live check stops at once
  when the journal shows a fallback to MetaQuotes-Demo or `authorization on
  <MT5_SERVER> failed`.
* **`.env` wins.** A value in `.env` replaces the same name from the shell and
  from `make` (for example `BROKER_SYMBOL`), because `scripts/session.sh`
  sources the file after `make` has exported its defaults. Keep values that
  contain `$` in single quotes.

#### Live PASS rules (L1 to L7)

`scripts/goldrec-e2e.sh --require-live` (and so `make e2e-live`) passes only
when each rule holds for every container, the restarted one included. Each
rule reads only the current `run_id` and the connection under test (`conn`).
`MT5_EXPECT_SERVER` is the server the account must end on. It defaults to
`MT5_SERVER` when that is a name, is required when `MT5_SERVER` is
`address:port`, and may not be a `MetaQuotes-*` server.

| # | rule |
|---|---|
| L1 | `login` equals `MT5_LOGIN` and `server` equals `MT5_EXPECT_SERVER`, taken from the connection's `account` event, not from the hello |
| L2 | `trade_server_connected` is true in the same health poll |
| L3 | the window title holds the expected server and ` Account - `, read with `ui_main_window`; no `Read Only` in the title fails with rc 31 |
| L4 | the connection's first record is dropped, then at least 3 records with strictly rising `provider_time_msc` follow, received after the L1 event |
| L5 | for consecutive accepted records, `abs(Δprovider_time_msc − Δreceived_at)` is at most 30 s |
| L6 | the last accepted `provider_time_msc` is within 300 s of `server_time*1000` from the same poll |
| L7 | the last accepted record arrived at most `--max-lag` seconds (default 60) behind the broker: `received_at − (provider_time_msc − offset)`, where the broker clock's offset to UTC is `server_time*1000 − received_at`, rounded to 15 min. L5 and L6 cannot see a steady lag; fails with rc 32 |

A PASS prints `LIVE PASS: server=… symbol=… fresh=… first_live=… max_lag=…
image=… build=… company=…` and writes `reason=ok rc=0` to `result.txt`. A failure
writes `reason=<r> rc=<n>` to `result.txt`, prints `FAIL reason=<r>: …`, and
exits with `<n>`. rc 77 is never used, because `session.sh` reads it as SKIP.

| rc | reason | meaning |
|---|---|---|
| 1 | `unclassified` | the script exited outside the classifier; see the output above |
| 10 | `env_missing` | `MT5_LOGIN`, `MT5_PASSWORD` or `MT5_SERVER` not set |
| 11 | `env_unsafe` | a line of `.env` would be run by the shell; the key is printed, nothing ran |
| 12 | `expect_server_missing` | `MT5_EXPECT_SERVER` is needed, or it names a `MetaQuotes-*` server |
| 13 | `no_route` | `MT5_SERVER` is a name that no `servers.dat` lists |
| 14 | `route_unverified` | the state `servers.dat` has no `servers.dat.verified` marker for this server and file |
| 15 | `image_stale` | the image is missing, or was not built from the local `mql5/` and `docker/mt5` files |
| 16 | `broker_unreachable` | no TCP connection within 5 s to the `address:port` in `MT5_SERVER` |
| 17 | `terminal_running` | a running container with host networking already has `GOBRIDGE_PORT=<port>`: stop it or use `--port` (a bridged container is not refused) |
| 18 | `redactor_missing` | `scripts/session-redact.pl` is missing or unreadable; nothing ran |
| 20 | `compile_failed` | the EA did not compile; the compile line is printed |
| 21 | `ea_timeout` | the EA did not connect within the budget |
| 22 | `fallback_server` | the account is on another server than `MT5_EXPECT_SERVER` (the MetaQuotes fallback) |
| 23 | `auth_rejected` | the server rejected the login; the journal line is printed |
| 24 | `no_broker_connection` | no trade-server connection |
| 25 | `wrong_account` | the login or the server is not the expected one |
| 26 | `identity_conflict` | the window title disagrees with the account event, or no title could be read |
| 27 | `symbol_missing` | the broker symbol is not offered; the candidates are printed |
| 28 | `no_fresh_ticks` | the identity holds and the quote is fresh, but no rising ticks came |
| 29 | `stale_ticks` | ticks arrive but are old or out of pace (L5, L6) |
| 30 | `recorder_died` | goldrec exited; the end of its log is printed |
| 31 | `not_read_only` | the window title has no `Read Only` |
| 32 | `lagging` | fresh ticks, but the newest arrived more than `--max-lag` seconds (default 60) behind the broker's clock (L7) |
| 75 | `market_closed` | no fresh tick, and the last quote is older than 300 s on the broker clock. Inconclusive, not a PASS |

**Cloud sandbox limit (2026-11-04).** With an FTMO demo account
(`MT5_SERVER=FTMO-Demo`), the terminal never connected. The journal showed
`'<login>': connection to MetaQuotes-Demo lost`, and the status bar stayed at
`0 / 2 Kb`. In *File → Open an Account*, the broker-directory search for
"FTMO" never returned. The sandbox's outbound traffic goes through an HTTPS
proxy, and probing raw-TCP egress further was not permitted. So live broker
data can't be verified from the sandbox. Run `make session-live` elsewhere.

## 3. End-to-end runs (`scripts/e2e.sh`)

```bash
scripts/e2e.sh --build
```

This builds `gomql5/mt5:local`, then runs in host networking: it starts the Go
example on `127.0.0.1:7788` and the terminal container next to it, then waits
for the first tick.

```bash
scripts/e2e.sh --compose
```

This runs the same check through `docker-compose.yml` (the NATS setup, the
default transport `nats-ws`), with the EA reaching the `nats` service by name.
`--transport direct --compose` runs `docker-compose.direct.yml` instead.

```bash
scripts/e2e.sh --keep
```

This leaves the terminal running afterwards, for use with `mt5ctl.sh`.

```bash
scripts/e2e.sh --transport direct,nats-ws,nats-tcp
```

This runs the check once per transport, one after the other
(`docs/protocol.md`, "NATS transport"):

* `direct`: the EA dials the Go app (opt-in: `--transport direct`).
* `nats-ws` (the default when `--transport` is not given): a `nats:2.15.3` server with `docker/nats/nats.conf` sits
  between them. The Go example runs with `-transport nats`, and the EA must
  connect over WebSocket.
* `nats-tcp`: the same, but the EA's WebSocket port is 8081, which is closed
  on the server, so the EA must fall back to TCP 4222.

For `nats-*`, the transport the EA reports in its hello must match, or the
run fails. In host mode the terminal and the server share the network
`<id>-<transport>-net`, and the app reaches the server through a port
published on `127.0.0.1`. With `--compose` a `nats-*` run uses
`docker-compose.yml` and a `direct` run `docker-compose.direct.yml`. The
direct runs set `GOBRIDGE_TRANSPORT=direct` and `-transport direct`: the
image, `examples/basic` and `tools/e2eprobe` default to NATS. The NATS
passwords are random for every run.

`scripts/goldrec-e2e.sh` takes the same `--transport` list, with the same
default (`nats-ws`). Each transport gets its own `--out` subdirectory, and a
failure stops the list. The direct link needs `--transport direct`:

```bash
scripts/goldrec-e2e.sh --transport nats-ws,direct --broker-symbol EURUSD --min-ticks 1 --restart
```

`make session` passes its own list, `SESSION_TRANSPORTS` in
`scripts/session.sh` (`nats-ws,direct`), to `e2e`, `e2e-goldrec` and
`e2e-live`. The account step `e2e-live-nats` runs
`scripts/e2e.sh --account --transport nats-ws,nats-tcp` with its own list.
The script assigns `SESSION_TRANSPORTS` itself and does not read it from the
environment, so changing the list means editing `scripts/session.sh`; the
three steps change together.
The server has one user per node (`docker/nats/users.conf`: node
`default`); `--check node` writes a users file for the nodes it moves the
EA through (`tools/natsusers`), all with the run's EA password.
`--id` sets the prefix of every container, network and compose project
(default `gomql5-e2e-<timestamp>`).

* **Pass/fail:** each transport prints its own line,
  `PASS <transport>: <hello> [node=… session=… transport=…]; tick …` or
  `FAIL <transport>: <reason>`, and a list ends with a summary. The exit
  code is 0 only when every transport passed. The script fails fast on a
  token mismatch, a compile failure, an unresolvable host, a dead container,
  a dead Go app or a dead nats server.
* **Evidence, always collected** into `e2e-out/<timestamp>/<transport>/`
  (plus `nats.log` for `nats-*`):
  * `container.log`, `app.log.final`, `status.txt`
  * `terminal.log` (Journal), `experts.log` (the EA's `Print` output as text,
    MQL5/logs; the on-disk log lags the screen by some seconds), `compile.log`
  * `screen.png` (whole screen), `experts-log.png` (Toolbox › Experts)
* **The EA never connected:** a timeout before the EA's hello reads
  `FAIL <t>: reason=ea_timeout: the EA never connected within <n>s; EA log:
  <where it connects> ... <its last line>; nats server: authentication error -
  User "ea-…"` (the parts the evidence has; exit status 1). Instead of
  `no tick within <n>s`, which now means the EA said hello but no tick came.
* **On failure:** open `screen.png` first. In the injected-coordinate failure
  it showed the Options dialog stuck open with `127.0.0.1` typed but not
  confirmed, so the cause was visible immediately.

```bash
scripts/e2e.sh --transport direct,nats-ws,nats-tcp --check large,clients,restart,node,reconnect
```

`--check` (host mode only) runs `tools/e2eprobe` in place of the Go example.
It prints the same hello and tick lines, then runs each check against the
compiled EA. Every check that passes adds one line under the transport's
`PASS` line. A failing check ends the probe with `probe: FAIL <check>:
<reason>`, and the transport fails with that line.

* **`large`:** `copy_rates_from_pos EURUSD M1 count=100000`. The terminal has
  100000 cached bars, about 5 MB. The check needs:
  * a result over 1 MiB, within 30 s;
  * strictly increasing bar times;
  * a ping afterwards.

  A short result is asked for again while the history loads; a timeout is
  final. This catches a response builder that grows quadratically again (the
  `CJsonWriter` bug: 1.5 MB took 50 s), and a `max_payload` in
  `docker/nats/nats.conf` or a `MAX_FRAME` in the EA below the response.
  With `E2E_LARGE_REFUSED=1` (`e2eprobe -large-refused`) the expectation is
  reversed for a run where one of those is lowered on purpose: the call must
  fail within 30 s with the EA's `response too large: ` error, then a ping
  must work. An EA that drops the oversized response fails on the timeout:

  ```bash
  t=$(mktemp -d) && cp -R mql5 "$t/" &&
    sed -i 's/^#define MAX_FRAME .*/#define MAX_FRAME     1048576/' "$t/mql5/Experts/GoBridge/GoBridge.mq5" &&
    E2E_MQL5="$t/mql5" E2E_LARGE_REFUSED=1 scripts/e2e.sh --transport direct --check large
  ```
* **`reconnect`** (nats-\* only; direct reconnects are covered by
  `goldrec-e2e.sh --restart`):
  1. `docker restart` of the nats server. The run publishes the server on a
     fixed free local port, because a restart renumbers a port published as
     `127.0.0.1::4222`.
  2. The old `Terminal` must close with `ErrClosed`.
  3. The node must come back with a new session.
  4. The EA must send no tick during 3 hellos of the new session (it cleared
     its tick subscriptions, `NatsLost`).
  5. A tick must arrive after `subscribe_ticks` on the new `Terminal`.
  6. The new session's transport must again be the one asked for.

  With the cached quote, an EA that kept its subscriptions sends no tick
  after the renewed `subscribe_ticks`, because the quote's time did not
  change. With a live feed it streams during the quiet window. Either way
  the check fails.
* **`clients`** (nats-\* only): a second Go client (its own connection and
  `natsbridge.Server`) must get the same node and session, from the EA's
  reply to `gomql5.discover`: the probe waits for one heartbeat hello on the
  new connection, then starts the Server (which publishes discover) and
  needs the Terminal within `-discover-within` (1s). The next heartbeat is
  `InpHeartbeatMs` (2000) away, so it cannot stand in for the reply. That
  discover clears the first client's tick subscription (decision 2c, one Go
  process controls them): with the cached quote, the second client's
  `subscribe_ticks` brings a tick at once (the symbol is new to the EA
  again), to both clients. After that the set is the EA's, shared: the first
  client's `subscribe_ticks` brings none, and the second client's
  `unsubscribe_ticks("")` removes it, so the first client's next
  `subscribe_ticks` brings a tick, which reaches both. An EA that keeps the
  subscriptions across discover fails at the second client's
  `subscribe_ticks` (no tick).
* **`restart`** (nats-\* only): the Go side closes its Server and connection
  and starts new ones. `discover` must find the same session (timed as for
  `clients`), and that discover cleared the dead process's subscription
  (decision 2c): no tick during 3 hellos before the new process subscribes
  (an EA that kept it streams here on a live feed), a tick right after its
  `subscribe_ticks` (an EA that kept it sends none on the cached quote), and
  none after a repeated `subscribe_ticks` (otherwise that tick proves
  nothing).
* **`node`** (nats-\* only): the terminal has no account, so the run compiles
  a copy of the EA tree whose `GoBridge.mq5` starts with
  `#define GOBRIDGE_E2E_LOGIN_FILE`. That build reads its login from
  `MQL5\Files\gobridge-e2e-login.txt` (`NodeLogin`); the shipped EA has no
  such define. The probe writes 424242, 777001, then 0 with `docker exec`.
  For each change: `bye` for the old node and session before the new node's
  hello, the old `Terminal` closed with `ErrClosed` within 2 s of it, the new
  node accepted with a new session over the same transport, no tick for 3
  hellos, and a tick after `subscribe_ticks`.

`E2E_MQL5=<dir>` mounts that `mql5/` tree over the image's copy, and the
terminal compiles it at start. Use it to try an EA change or inject a fault
without rebuilding the image. The compile log is in the evidence
(`compile.log`).

### With a broker account (`--account`)

```bash
scripts/e2e.sh --account --transport nats-ws,nats-tcp
```

```bash
make e2e-live-nats
```

The first runs the NATS transports against a terminal that logs in to your
account. The second runs the same through `scripts/session.sh` (redacted log
and bundle; `BROKER_SYMBOL`, `LIVE_BUDGET`, `E2E_TIMEOUT`, `MT5_SERVERS_DAT`,
`--state mt5-state/`). Both honour `E2E_ENV`.

* **Credentials:** `MT5_LOGIN`, `MT5_PASSWORD` (the read-only investor
  password) and `MT5_SERVER`, plus `MT5_EXPECT_SERVER` and `MT5_SERVERS_DAT`
  as for `make e2e-live`. Variables already in the environment are used;
  for the missing ones `E2E_ENV` (default `.env`) is linted with
  `scripts/envlint.sh` (exit 11 on an unsafe line, key named), then sourced,
  and the environment keeps what it already set. Missing variables are a
  usage error (exit 2) that names them, never their values.
* **Preflight:** the same as `goldrec-e2e.sh --require-live`, from the shared
  `scripts/lib/live.sh`: the expected server (not `MetaQuotes-*`), the route
  (`--servers-dat`, or a verified `--state` copy; exit 13 or 14), the image
  holds the local EA (15), the address in `MT5_SERVER` answers (16), no other
  host-network terminal on `--port` for `direct` (17).
* **No secret in any argv:** the terminal gets `-e MT5_LOGIN -e MT5_PASSWORD
  -e MT5_SERVER` (names only), the probe reads the login from its
  environment and never gets the password, `tools/natsusers` gets its nodes
  through `NATS_EA_NODES`, and the nats server its `NATS_EA_PASS_<node>`
  variables through a names-only `--env-file` (one node is the login).
* **NATS users:** with no `GOBRIDGE_NODE` the EA's node follows the login, and
  during the login race it may first announce `default`. The run writes a
  users file (`tools/natsusers`) with both `default` and the login's node,
  sharing the one EA password the EA sends (`InpNatsPass`), so the node
  change does not fail auth. With `GOBRIDGE_NODE` set, that node only.
* **PASS** per transport needs, within `LIVE_BUDGET` seconds (`--live-budget`,
  default 60) of the transport's start (`tools/e2eprobe -live`):
  1. the EA ends on the login's node (or `GOBRIDGE_NODE`); a `default` node
     must say bye first. Any other node fails;
  2. the EA's latest hello names `MT5_LOGIN` on the expected server;
  3. goldrec's live classifier (`record.CheckLive`, the rules L1, L2, L4 to L7
     above) says ok on what the probe recorded in goldrec's format in
     `<transport>/live/`: account_info names the login and the server, the
     trade server is connected, and 3 fresh ticks followed (`-live-fresh 3`,
     goldrec's `--require-live` floor; the cached quote never counts);
  4. L3 and the read-only guard, read from the terminal itself as
     `goldrec-e2e.sh` does (`title_holds`, `title_read_only` in
     `scripts/lib/live.sh`): the main window title names the expected server
     and ` Account - `, and says `Read Only`. A title that never holds within
     `LIVE_BUDGET` fails the transport (exit 1), and so does a title whose
     first holding read returns after it (the clock is read once the read
     returns; a read gives up after 10 s and counts as unreadable); the PASS
     is preceded by
     `<transport>: window title names <server>, Read Only (…)`. The title is
     read on every poll and once more after the evidence, just before the
     PASS: a title that no longer holds then fails the transport (exit 1).

  The line reads `PASS nats-ws (account <login> on <server>): live: ok
  login=<login> server="…" node=<login> transport=nats-ws …`, and the script
  checks those fields again. `--check large,reconnect` add their lines.
  `--check clients` and `restart` need the unchanging quote of a terminal
  without an account, and `node` sets fake logins: they, and `--compose`,
  are refused with `--account` (exit 2). `--symbol` picks the symbol
  (default `BTCUSD`, which trades 24/7; pass a forex symbol when you want one). `--live-budget` must be
  less than `--timeout` (exit 2), and `--account` refuses `bash -x` (exit 2):
  the trace would print `MT5_PASSWORD`.
* **Masking:** every line the script and its children print has the login
  replaced by `<login>`, as a whole number only (with and without leading
  zeros, as `session-redact.pl` does): a timestamp, price or volume holding
  its digits stays as it is. The evidence files (`container.log`,
  `terminal.log`, `live/*.jsonl`) hold it, as `e2e-live`'s do.
* **Rejected login (D3):** each poll reads the journal (`login_failure`).
  When the broker rejects the login, the run stops at once with exit 23
  (`reason=auth_rejected`): no other transport starts and nothing is retried
  with the same credentials. When the terminal fell back to another server
  and the transport failed, it stops with exit 22 (`reason=fallback_server`).
  Any other FAIL also stops the run (exit 1): no further transport starts, and
  the journal is read once more before the evidence is taken, so a rejection
  that shows only then still gives exit 23.
* **Read-only guard (rc 31):** live runs use the investor password only. Each
  poll reads the window title, and so does a last read just before the PASS;
  whenever a holding title lacks `Read Only` (the master password logged in,
  even after an earlier read said Read Only), the run prints `FAIL <transport>:
  reason=not_read_only: the window title lacks 'Read Only': <title>` (login
  masked) and stops at once with exit 31: no other transport starts and
  nothing is retried, as for exit 23.

  | rc | reason | meaning |
  |---|---|---|
  | 22 | `fallback_server` | the journal shows a fallback to another server and the transport failed |
  | 23 | `auth_rejected` | the broker rejected the login (journal) |
  | 31 | `not_read_only` | the window title has no `Read Only`: not the investor password |

## 3a. EA NATS client against a scripted fake server (`make fakenats-ea`)

```bash
scripts/fakenats-ea.sh [--only a,c] [--mql5 DIR] [--gap 30ms] [--keep]   # default: g,c,b,a,e,d,f,h,i,j,k,y,z
make fakenats-ea ONLY=a,c MQL5=DIR E2E_IMAGE=TAG                          # the same, through make
scripts/fakenats-ea.sh --ws-port 0 --node '' --only w,n                   # w and n: named, never in the default run
scripts/fakenats-ea.sh --node 'a.b' --only v                              # v alone; also '*', '>', 'a b', 'hello'
scripts/fakenats-ea.sh --only v --heartbeat-ms 600001                     # or below 100: InpHeartbeatMs refused
```

`w` and `n` are opt-in because they need terminal inputs the default run does
not set: `--ws-port 0` (no WebSocket port at all) and `--node ''` (no node id,
so the EA picks `default`). `make fakenats-ea` passes neither flag, so use the
script for them. `v` expects no connection, so it runs alone (`-only v`). A
`--heartbeat-ms` outside [100, 600000] is also for `v` alone. Verified on a real
terminal (Session 8): `--ws-port 0 --node '' --only w,n` printed
`[fakenats-ea] PASS: 3 server checks and 4 log checks ok`, and
`--node a.b --only v` passed with `PASS: 1 server checks and 2 log checks ok`.
Evidence goes to `e2e-out/fakenats-<time>/` (or `--out DIR`).

`tools/fakenats` is a fake NATS server written for this test. It serves NATS
over TCP and over WebSocket (server side of RFC 6455), and it only does what
its scenario script says. The script puts the fake server and the real
terminal on a private network, `<id>-net` (default id `t3-<time>`). The
terminal compiles the EA from `--mql5` (default: this checkout's `mql5/`),
which is bind-mounted over the image's copy, so a stale image doesn't matter
for EA changes.

The fake server checks what reaches the wire:

| id | fault | the EA must |
|---|---|---|
| a | the 101 head, INFO, PONG and MSG written one byte per write (`a/ws`, then `a/tcp`), and a MSG sent as one WebSocket frame per byte | reassemble across reads and answer |
| b | `b0`: the 101 head and the INFO frame in one write; `b1`: a MSG in 4 continuation fragments with a ping in between; `b2`: two MSGs in 3 fragments across the message boundary | parse the frame that came with the handshake, answer every request once and the ping |
| c | `c/nats`: server `PING` 3 times; `c/ws`: a WebSocket ping | send `PONG` and a pong with the same payload |
| d | `-ERR 'Authorization Violation'` after CONNECT, 3 times | close within 1 s of the -ERR (not at its 5 s step deadline) and wait `InpReconnectMs` (0.75x to +1 s) between attempts |
| e | FIN, close frame 1001, RST, close frame 1001 then FIN at once (nats-server shutdown) | echo the close code, reconnect, and announce a new session; a failed echo must not stop the EA (it did: `array out of range in 'Ws.mqh' (315,91)`, 2026-12-11) |
| f | upgrade answered `400 Bad Request` | fall back to `nats://` within the same attempt (hello `transport=nats-tcp`) |
| g | 3 pipelined requests plus one without a reply subject | send exactly one reply per reply subject, with the same id, and nothing for the 4th |
| h | INFO `max_payload` below the size of a `terminal_info` reply | send an error reply that names `max_payload`, never an oversized `PUB` |
| i | `{}` on `gomql5.discover`, sent right after a heartbeat hello, 3 times; then a tick subscription to `-symbol` (its first tick, and no tick for a repeated `subscribe_ticks`: the cached quote), a 4th discover, and `subscribe_ticks` again; last, in flight, a 5th discover and a `subscribe_ticks` in one write (a Go process subscribing right after `Accept`) | publish its hello (same session) within a quarter of `InpHeartbeatMs`, not at the next heartbeat; clear the tick subscriptions before that hello (decision 2c): no tick between the 4th discover and the next heartbeat, and a tick at once for the renewed `subscribe_ticks`; serve the in-flight pair in wire order: the request's OK reply and a tick (an EA that serves the request before the discover loses it to the clear) |
| j | a tick subscription after an INFO that lowers `max_payload` below the tick event (but above the replies) | drop the event and log it, never publish it, keep the connection (ping answered, heartbeat resumes) |
| k | the server goes silent: it keeps reading but answers nothing, not even PONG, and never closes | send a PING every `NATS_PING_MS` (20 s), drop the connection when the 4th is due with 3 unanswered (`NATS_MAX_PINGS_OUT`), reconnect with a new session |
| y | the script re-initialises the EA (its chart's timeframe, `ui_ea_chart_timeframe`), 3 times | `y1`: `gomql5.bye.<node> {node, session}` on the session's connection, flushed, no second bye; `y2` (the server resets the connection on the bye and never answers the flush): the same bye again on a new connection named `gomql5-ea-<node>-bye`, with no SUB or hello; `y3` (session lost, the reconnect held before PONG): no bye at all |
| z | `docker stop` (the terminal closes) | the bye reaches the server; the terminal invalidates the EA's socket first (5270), so it comes on a new connection |
| w | (`--ws-port 0`) | connect over `nats-tcp` only: the WebSocket port is never dialled |
| n | (`--node ''`, no account) | resolve the node to `default` (SUB `gomql5.default.rpc`) and keep it over heartbeats |
| v | (`--node <invalid>`, run alone) | refuse the input at OnInit: no connection for 3 min, no "will connect" line |

A failure names the step (`a/ws`, `b1`, `c/ws`, ...). Scenarios a and b
control the writes, not the EA's reads: one write per byte (a) or per
fragment (b2), each followed by the trickle gap. Read boundaries are not
observed. The network stack may still coalesce writes, and the EA's parser
accepts any split, so a run whose writes were coalesced passes as well. The
trickle gap (`--gap`, default 30ms) must exceed the EA's 10 ms timer and fit
the trickled INFO in 60% of its 5 s `NATS_TIMEOUT_MS`, so at most 50ms; the
101 head uses a shorter gap where needed to fit 60% of `WS_HANDSHAKE_MS`.
Wherever a scenario waits for quiet heartbeats (setup, g, h, i, j, n), each
hello is decoded and checked: a valid hello of the connection's node and
transport, the handshake's session, `heartbeat_ms` equal to `--heartbeat`
(the EA's `InpHeartbeatMs`; every hello, from the handshake on), and about
`InpHeartbeatMs` after the previous hello (0.75x to 1.25x, plus 20 ms). Setup retries a first
handshake that fails because the connection ended, timed out or a heartbeat
came off schedule (the terminal invalidates sockets while the allow-list is
confirmed), never one where the EA broke the contract.

The scenario code is tested without a terminal as well: `go test
./tools/fakenats/` runs d, i, k and n against `simEA` (`simea_test.go`), an
in-process stand-in for the EA on short clocks, once as the EA behaves and
once per injected fault (socket held after `-ERR`, tight or long backoff, one
PING too many, slow PINGs, a new session per heartbeat, a hello without
`heartbeat_ms` or with another value, a slow or fast heartbeat, discover
ignored, discover keeping or re-sending the old tick subscriptions, every
`subscribe_ticks` sending a tick, a request received right behind a
discover served before it). Each fault must fail with its own message.

Then `fakenats checklog` reads the EA's Experts log (`MQL5/Logs`). Every
session the server accepted must appear there with its transport. No runtime
error and no EA-side protocol complaint is allowed. Scenarios a, c, d, e, f
and h must also leave their own account: no step timeout while bytes were
trickled (a), no disconnect while the server pinged (c), the auth failures
and their spacing (d), exactly one disconnect per server-side end, the two 1001
ones with their code and reason (e), the fallback reason (f), and the
max_payload refusal (h), the dropped event with the announced max_payload and
no disconnect (j), the stale drop (k), the bye lines and their path (y, z), and
for y3 an OnInit line with no bye (proof the re-init happened), no WebSocket
line (w), node 'default' (n), and the refusal naming the value (v).
`go test ./tools/fakenats` pins every EA message and deadline these checks
rely on to `mql5/`.

y and z need the script to act on the terminal: the fake server prints
`fakenats: TRIGGER reinit|stop <n>` and waits for `<out>/trigger-<n>.done`.
The script bind-mounts the checkout's `docker/mt5/lib.sh` (UI coordinates) for
that. The node-from-login path (and the login race that ends on 'default') is
not covered: it needs a broker account.

* **Output:** one `ok`/`FAIL` line per scenario and per log check, then
  `PASS`/`FAIL`.
* **Evidence:** `e2e-out/fakenats-<time>/`:
  * `fakenats.log`, `events.log` (every operation, per connection; the
    CONNECT password is redacted)
  * `results.json`
  * `container.log` (MetaEditor's `Result:` line)
  * `mql5-logs/`, `logcheck.log`

**Proving a scenario can fail:** copy `mql5/`, break the copy, and pass it
with `--mql5 <copy> --only <id>`.

## 4. Visual walkthrough (`scripts/mt5ctl.sh`)

The container runs Xvfb at 1280×1024 with no window manager. The `mt5ctl.sh`
commands below run from the host against the only container labelled
`org.gomql5.role=mt5` (or `-c NAME`). Screenshots land in `./mt5ctl-out`
(`-o DIR`); read them with any image viewer or Claude's Read tool.

| command | shows / does |
|---|---|
| `status` | container health, terminal process, whether the EA holds a connection to the Go port |
| `shot [NAME] [options\|urllist\|toolbox\|WxH+X+Y]` | screenshot, optionally cropped |
| `goto experts-log` | Toolbox › Experts: the EA's `Print` output (connect errors, 4014 vs 5272) |
| `goto journal` | Toolbox › Journal: terminal log (config loaded, EA loaded/removed, LiveUpdate) |
| `goto options` / `goto allowlist` | Tools › Options › Experts: Algo Trading/WebRequest ticks and the allowed-URL list |
| `dismiss`, `click X Y`, `key K`, `type T` | drive the UI by hand |
| `logs terminal\|experts\|metaeditor\|compile [N]` | MT5's UTF-16LE logs, decoded (`experts`: MQL5/logs, the EA's `Print` output) |
| `conn [PORT]` | exit 0 if the EA's TCP connection is ESTABLISHED |
| `exec 'CMD'` | shell in the container with `lib.sh` loaded (`ui_*` functions) |

**What to look for:**

| symptom | where | meaning |
|---|---|---|
| `connect … not allowed (4014)` | experts-log | host not in the allowed-URL list (allowlist screenshot shows the list) |
| `connect … failed: 5272` | experts-log | allowed, but nothing listening (Go app down, wrong port) |
| `disconnected (read failed: 5273)` | experts-log | Go side closed (app exited, bad token) |
| `cannot load config "…""` | journal / `logs terminal` | start config path has spaces |
| `3 inputs read from … GoBridge.set` | journal | EA inputs applied |
| `expert GoBridge … removed` then `loaded` | journal | normal after Options › OK (settings change reloads EAs) |
| "Updates have been downloaded … Restart / Later" | screen | LiveUpdate modal: swallows keys, blocks Alt+F4; `dismiss` |
| "Select a company to open an account" | screen | account wizard (no login configured); harmless, `dismiss` |
| `authorization on MetaQuotes-Demo failed (Invalid account)` with another `MT5_SERVER` | journal | the server name is not in `config/servers.dat`: provide `MT5_SERVERS_DAT` or use `address:port` |

**Rules for driving the UI:**

* All coordinates and actions live in `docker/mt5/lib.sh`. If a build moves
  something, measure on a `shot` and change it there only.
* Use the mouse, not hotkeys. With no window manager, focus is unreliable:
  `Ctrl+O` once went into a chart's quick-navigation box.
* **One UI actor at a time.** `allow-host.sh`, the shutdown handler and
  `mt5ctl` UI commands share a `flock` lock. Without it, a retry and a
  walkthrough interleaved clicks and both derailed (reproduced, then fixed).
* The Experts tab content isn't written to `MQL5/Logs` until the terminal
  flushes it (minutes, or on exit), so the screenshot is the live source.

## 5. Investigating a failure: the loop

1. **Observe:** `e2e.sh --keep`, then `mt5ctl.sh status`, `goto experts-log`, `shot`.
2. **Hypothesise one cause** that explains *all* of the evidence.
3. **Run the smallest experiment** that tells the hypotheses apart (a raw
   socket listener, one UI action, one config line), and look at the result.
4. **Fix**, then **add a regression test** at the cheapest layer.
5. **Rerun e2e** (and the mode you didn't use: host vs compose).

Cases where this loop found the real cause:

| symptom | experiment | cause → fix |
|---|---|---|
| EA loaded, never connected; no EA log on disk | screenshot of Experts tab | 4014: allowed-URL list empty → UI automation (`allow-host.sh`) |
| Go: `handshake rejected: bad token` | raw Python listener printed the hello: `"token":"devtoken\r"` | `.set` writer left a CR on the last line → write CRLF on every line; EA trims |
| config ignored | Journal: `cannot load config "C:\Program Files\…""` | quoting of a spaced path → config moved to `C:\gobridge\` |
| `WebRequestUrl=` ini key had no effect | Options screenshot: box ticked, list empty | list is encrypted in `settings.ini` → not configurable by file |
| `app` never allowed | allowlist screenshot after typing `app`: entry gone | single-label names rejected → resolve to IP |
| setting lost on `docker stop` | screenshot during stop: LiveUpdate modal | modal swallowed Alt+F4 → Escape first |
| retries reported "no connection" forever | `ls /proc/net/tcp6` → missing; awk rc=2 | read only existing tables |
| `wineboot` hung 300 s at build | wineboot without Xvfb worked | Mono/Gecko prompt → `WINEDLLOVERRIDES="mscoree,mshtml="` |
| live FTMO login (user's host, build 6300): `allow-host: terminal window not found`, EA never connects | renamed the window here to `<login> - FTMO-Demo: Demo Account - …` → same message | logged-in title drops "MetaTrader 5" → find the window by class `terminal64` (`ui_main_window`); `windows.txt` in the e2e evidence |
| `MT5_SERVER=FTMO-Demo`: journal `authorization on MetaQuotes-Demo failed (Invalid account)` | user's screenshots: the directory search finds "FTMO Global Markets Ltd" | stock terminal doesn't know the server and falls back to MetaQuotes-Demo → `ui_login_existing` (File › Open an Account › company › Next › existing account › server-list entry N › Finish); `goldrec-e2e.sh --require-live --find-broker FTMO` tries entries until the bridge reports a trade-server connection. **Removed (see the servers.dat row below)** |
| wizard login tried 5 servers, all "Invalid account" (user's run, build 6300) | `login-*-servers.png`: FTMO's list is Server4, Server5, Server, Server3, Server2, **Demo** (not alphabetical); the account's FTMO-Demo was entry 5 | 5 tries ended one short → up to 12 tries, each ends as soon as the journal logs `authorization on <server> failed`; stops with a reason when MT5_SERVER itself rejects the login or the list repeats; a restart starts at the entry that worked (`goldrec_e2e_login_loop_test.sh` simulated this list). **Removed with the wizard** |
| logged in to FTMO-Demo (`authorized`, `synchronized … 166 symbols`, live EURUSD on screen) but 0 XAUUSD ticks in 10 min | timeline: goldrec subscribed 23:43:39, account synchronized 23:43:44; the EA's PollTicks skips a failing `SymbolInfoTick` silently | the sync can drop a symbol selected before it → goldrec re-selects + re-subscribes when the trade server connects and after 10 s of silence (`-resync-quiet`, default 10 s), and records a `symbol_resync` event (selected?, quote and its time, errors). Live ticks on FTMO not yet confirmed |
| positional server picks are slow (~2 min/entry) and FTMO's order changed between runs | `wincombo list` under Wine against the wizard: the server list is a standard Win32 `ComboBox` (entries readable; the A APIs returned only "M", the W APIs the full text); `select` on a 3-entry Options combo moved it to entry 2 on screen | pick `MT5_SERVER` by name with window messages (`ui_login_existing … name`, `docker/mt5/tools/wincombo.c`, built by mingw in the image); a missing server fails at once with the list; positions remain the fallback. **Removed with the wizard** (helper, `wintools` image stage) |
| `MT5_SERVERS_DAT` installed but ignored | listing both folders in a running container: the terminal wrote terminal.ini/common.ini and a fresh 7544-byte servers.dat into `config/` (created by the entrypoint) while `Config/servers.dat` (26492 bytes, the installer's) stayed untouched | Linux keeps `Config` and `config` apart, Wine picks the lowercase one → the entrypoint no longer creates `config/`; `mt5_config_dir` picks the folder the terminal uses (existing `config` first, else `Config`). Verified: one folder, the installed servers.dat sits next to the terminal's own files, and the state copy is saved |
| can the WebRequest allow-list (needed by SocketConnect) be set without UI? | per-variant containers with `GOBRIDGE_AUTO_ALLOW=0`: `[Experts] WebRequestUrl=` (IP, `http://IP`, `IP:port`, several entries), the same keys in `config/common.ini`, and copying the encrypted `settings.ini` (+ common.ini/terminal.ini) saved after a successful allow-host run | **no**: every variant logged `connect … not allowed (4014)`; no `experts.ini` is ever created; the list does not even survive a restart of the same container. `allow-host.sh` (UI) stays, run on every start |
| `goto experts-log` showed the "Company" tab when logged in | user's logged-in screenshot: Trade/Exposure/History/…/Company tabs added | Toolbox layout depends on the login → `ui_account_authorized` (title has " Account - ") picks the tab position |
| page 2 of that wizard ignored typed login/password 6 s after Next | same steps on a page left open for a minute worked | the page settles slowly → wait 20 s, fill twice (Ctrl+A makes it idempotent). **Removed with the wizard** |
| why does a config login to `FTMO-Demo` fall back at all? | MetaQuotes documents `[Common] Server` as "address and port … separated with a colon"; a name resolves only through `config/servers.dat`, which the stock install fills with MetaQuotes servers | the wizard was a workaround for a missing file → **wizard removed** (cursor-driven, slow, coordinates unverified for found companies, positions shifted between runs). Login is config-only: install a `servers.dat` that knows the broker (`MT5_SERVERS_DAT`, from a desktop MT5's data folder) or use `address:port`; the terminal's copy is kept in `GOMQL5_STATE_DIR` (`mt5-state/` in sessions). `goldrec-e2e.sh` fails fast with that advice when the journal shows the fallback or `authorization on <MT5_SERVER> failed` (`goldrec_e2e_login_test.sh`, `servers_dat_test.sh`) |
| walkthrough screenshot showed the wrong tab | ran allow-host and `goto` concurrently | UI race → `flock` |

## 6. Sandbox / CI environment notes

Cloud sessions are containers. Docker is installed, but the daemon may not be
running, and outbound traffic goes through a TLS-intercepting proxy.

```bash
nohup dockerd > /tmp/dockerd.log 2>&1 &
```

```bash
E2E_CA_CERT=/root/.ccr/ca-bundle.crt BASE_IMAGE=mirror.gcr.io/library/debian:trixie-slim GO_IMAGE=mirror.gcr.io/library/golang:1.27-bookworm scripts/e2e.sh --build
```

* `E2E_CA_CERT` passes the proxy CA as a build secret. When `HTTPS_PROXY` is
  set, `e2e.sh` also adds `--network host` and the proxy build args.
* The mirror images avoid Docker Hub's 429 rate limit.
* `E2E_IMAGE=gomql5/mt5:<tag>` builds/runs another tag with `scripts/e2e.sh`
  and `scripts/goldrec-e2e.sh`, so a trial image doesn't replace `:local`.
* A container on a compose bridge network can't reach the proxy, so
  `apt-get` inside it fails. That's why ImageMagick is baked into the image.
* **Disk:** each image is ~4.4 GB (7.3 GB before the cuts in `docs/docker.md` "Image size"), and repeated builds pile up build cache.
  In session 2 the disk filled to 100 %. Check `df -h /` and prune with
  `docker builder prune -af` and `docker image prune -f`.
* **noexec `/tmp`:** Go and the shell tests both run programs from temp dirs.
  `make`/`scripts/session.sh` export `GOTMPDIR` from `scripts/gotmpdir.sh`; each
  `docker/mt5/test/*_test.sh` sources `exectmp.sh`, which moves `TMPDIR` to
  the same exec-capable dir (`<repo>/.gotmp`, git-ignored) when `/tmp` can't
  run programs. A plain `go test` outside make still needs
  `GOTMPDIR=$(scripts/gotmpdir.sh)`.
* There's no broker account in the sandbox: the terminal runs against bundled
  history (`connected=false`, `login=0`).

## 7. Known limits of the current checks

* NATS: the open items, with the report each came from, are in
  `docs/ROADMAP.md` ("NATS transport: open items"). The node-from-login path
  and NATS over a broker account have not run (no account in the sandbox).
* Broker login, `order_send`, positions, history and `copy_ticks_range` have
  only been tested against the FakeEA.
* `allow-host.sh` coordinates are tied to the measured build. When they break,
  `e2e.sh` fails with "no tick", and `screen.png` shows where the sequence
  stopped.
* When the Go app connects only briefly (e.g. `-ticks 1`), the entrypoint's
  connection watcher can miss it and retry allow-host. That's harmless: the
  terminal de-duplicates list entries (verified on screen).
