# Roadmap and session handoff

This project will be built over several sessions. Each session should:

1. Read this file and `CLAUDE.md`.
2. Pick the next open item.
3. Update the **Status** column before finishing, recording what was verified
   and how.

## Status (end of session 1, 2026-11-04)

| area | state | how it was verified |
|---|---|---|
| Wire protocol (`protocol/`) | done | unit tests; injected bugs (size limit, truncation) shown to be caught |
| Go server/terminal (`mt5/server.go`) | done | `go test -race`; injected bugs (token check, ID matching, pending-on-disconnect, tick back-pressure, heartbeat) shown to be caught |
| Typed API (`mt5/api.go`, `types.go`) | done for v1 scope | FakeEA tests for decoding (array rates/ticks, account, order send), wall-clock time encoding |
| Constants (`constants_gen.go`) | generated from MetaTrader5 5.0.6231 | spot-check test against MQL5 enum values |
| GoBridge EA (`mql5/`) | done for v1 scope | **compiled with MetaEditor (build 6295) under Wine: 0 errors, 0 warnings**; ran in the terminal; ping/terminal_info/account_info/symbol_info/copy_rates_from_pos/subscribe_ticks + tick events exercised end to end by `examples/basic` |
| Docker image (`docker/mt5`) | done | built and run in the sandbox: host-network mode (IP and `localhost`) and `docker compose` (service name `app`), fresh and reused volumes; `bridge_connected` helper has a shell test (`docker/mt5/test`) shown to catch the IPv6-less `/proc` bug |
| Broker login, trading | **not verified** | no account was available. `order_check`/`order_send`/`positions_get`/`history_*`/`copy_ticks_range` have only been tested against FakeEA |

Session 2 added the verification tooling:

* `docs/TESTING.md` (playbook)
* `scripts/e2e.sh` (one-command end-to-end with evidence)
* `scripts/mt5ctl.sh` (screenshots, walkthrough, logs)
* `docker/mt5/lib.sh` (single source of UI coordinates, plus a UI lock)
* shell tests under `docker/mt5/test`

Session 3 (2026-11-04) added `apps/goldrec` (see `docs/goldrec.md`):

| area | state | how it was verified |
|---|---|---|
| Myfxbook API adapter (`apps/goldrec/myfxbook`) | done, **not run against an authenticated account** | httptest fake vendor + captured real unauthenticated error bodies; 16 injected bugs caught |
| Recorder (`apps/goldrec/record`, `main.go`) | done for JSONL storage | FakeEA tests; `scripts/goldrec-e2e.sh --broker-symbol EURUSD --min-ticks 1 --restart` PASS against the real terminal |
| Live gold ticks | **not verified** | the terminal has no account: XAUUSD has no quote or history (`CopyRates` 4401). The `e2e.sh` "tick" is the cached EURUSD quote (`time_msc` 2024-08-23), not live data |

Session 4 (2026-11-04):

* **Live gold attempt.** The FTMO demo account (read-only password) couldn't
  connect from the cloud sandbox (see `docs/TESTING.md` §2a).
* **Tests.** Added a wire-contract test for every wrapper, event-path tests,
  runnable examples, and six fuzz targets. The new checks were shown able to
  fail: 7 injected bugs, all caught after strengthening two checks.
* **Tooling.** Added `Makefile` + `scripts/session.sh` (one-log verification
  sessions) and `mt5ctl find-broker` (since removed with the account wizard:
  logins are config-only, see `docs/goldrec.md` §6).

Session 5 (2026-11-05):

* **Live ticks verified against FTMO-Demo** with the read-only password. One
  manual login in the image, then config-only: `make e2e-live` PASS (44 ticks,
  8 positioning observations, 2 connections) from `mt5-state/servers.dat`
  alone, with `MT5_SERVERS_DAT` unset. The command runs
  `scripts/goldrec-e2e.sh --require-live --restart`; see `docs/TESTING.md`
  §2a for the rules and rc table.
* **Broker login, trading:** still **not verified**.

See `docs/ALTERNATIVES.md` for the evaluated headless/config-only options (DLL bridge, file bridge, Wine without X, MCP, `Server=host:port`).

Session 6 (review hardening):

* Event and health-snapshot write failures now propagate; torn JSONL and quota
  ledger tails are preserved and recovered before append. The ledger charges
  ambiguous tails conservatively and rejects corrupted completed entries.
* Streaming tick receipt is timestamped at the Go bridge before queueing;
  already-cancelled calls and calls cancelled waiting for the writer are not
  sent. API envelopes and derived arithmetic have stricter validation.
* One-shot probes fail without a valid observation; the live verdict rechecks
  elapsed time and session evidence redacts proxy credentials. Synthetic
  regression tests cover these cases. Live-check subprocesses are not yet
  individually bounded; a stuck external command can delay the final verdict.
* Verified here with `go vet ./...`, `go test -count=1 -timeout 120s ./...`
  on Windows/Go 1.27.3 and focused synthetic shell tests. Race tests need cgo
  and were unavailable; Docker/MetaEditor and authenticated sources were not
  run. No live broker or Myfxbook claim follows from these tests.

Session 7 (ledger repair, R6):

* The ledger no longer rejects corrupted completed entries (Session 6). A
  damaged completed line, including a merged line left by a pre-Session-6
  binary, is charged conservatively (at least once and never earlier than it
  was sent), the file as found is archived to `ledger.log.corrupt-*`, the
  ledger is rewritten atomically and a WARN is logged once. Torn tails are
  still archived (`.torn-*`) and are now logged too. Read errors still stop
  startup. Details: `docs/goldrec.md` §3 (Budget).
* Verified with `go vet ./...`, `go test -race -count=1 ./apps/goldrec/...`
  and a 30 s `FuzzLedgerFile` run on Linux/Go 1.26.5. No Docker or e2e run
  (Go-only change).

Session 7 (ledger write failures, R5):

* A failed ledger write or fsync at runtime used to latch for the life of the
  process and was recorded as `budget_exhausted`, so positioning stopped
  silently until a manual restart. It is now attempt status `ledger_error`
  (`myfxbook.ErrLedger`). The next reservation reopens the ledger and runs the
  startup repair (torn tail archived and charged, R6 damage handling), never
  appending before the repair succeeds. `ledger_error`/`ledger_recovered`
  events and `status.json` `ledger_error` show it. The recorder stops (exit 1)
  after 3 consecutive refused polls or 5 minutes, whichever comes first. A
  refused login no longer starts the re-login wait. Details: `docs/goldrec.md`
  §3 (Budget).
* Verified with `go vet ./...`, `go test -race -count=1 ./...` (including real
  torn writes through `RLIMIT_FSIZE` on Linux) on Linux/Go 1.26.5. No Docker
  or e2e run (Go-only change). Not reproduced: `ENOSPC` and an `fsync` `EIO`
  (no root); after a failed fsync the reload reads the page cache, which can
  only drop a phantom charge, never a sent request.

Session 8 (NATS transport, branch `feat/nats-bridge`, local only, 2026-12-11):

| area | state | how it was verified |
|---|---|---|
| NATS transport (`mt5/natsbridge`, GoBridge `InpTransport=nats`, `docker/nats`, `docker-compose.yml` (NATS, the default), `tools/natsusers`, `tools/fakenats`) | **done** for the scope below | `scripts/e2e.sh --transport direct,nats-ws,nats-tcp --check large,reconnect`: `[e2e] summary: passed: direct nats-ws nats-tcp; failed: none`. `scripts/fakenats-ea.sh` PASS for the default scenarios (`14 server checks and 15 log checks ok`), for `--ws-port 0 --node '' --only w,n` (`3 server checks and 4 log checks ok`) and for `--node a.b --only v`. `docker/mt5/test/compose_test.sh` ok (it was `compose_nats_test.sh` when this ran; that file is gone). `make check` PASS |

What "done" covers: per-node NATS users generated by `tools/natsusers`
(`docker/nats/users.conf` is its output for node `default`); node-scoped
hello, bye and events, with `gomql5.discover` for every node; the hello
carries `heartbeat_ms`, and Go times out from it; `Accept` is a `*mt5.Terminal`
per `(node, session)`; `discover` clears the EA's tick subscriptions; an
oversized direct response gets an error reply; `Server` returns an error
matching `mt5.ErrServerClosed` when the NATS connection closes; heartbeat and
ping closes wrap `mt5.ErrClosed`. The migration from the pre-per-node EA is in
`README.md`, "NATS transport".

Not part of "done": the open items below. The NATS checks above ran with a
terminal and no broker account; the live NATS run in the next table is the
first one over an account.

Session 9 (NATS default, goldrec over NATS, live check, 2026-12-11/12):

| area | state | how it was verified |
|---|---|---|
| NATS is the default everywhere | done | the image (`GOBRIDGE_TRANSPORT`, default `nats`; `direct` is opt-in), the EA (`InpTransport`), `examples/basic`, `tools/e2eprobe` and `apps/goldrec` (`-transport`, default `nats`), `scripts/e2e.sh` and `scripts/goldrec-e2e.sh` (`--transport`, default `nats-ws`), `docker-compose.yml` (NATS) with `docker-compose.direct.yml` as the opt-in; `docker/mt5/test/transport_test.sh`, `compose_test.sh`, `e2e_transport_test.sh` and `goldrec_e2e_transport_test.sh` pin the defaults |
| goldrec over NATS | done | `apps/goldrec` `-transport nats` (default) with `-nats-url`, `NATS_GO_USER`/`NATS_GO_PASS`; direct is `-transport direct -listen` with `GOBRIDGE_TOKEN`; `go test -race ./apps/goldrec/...`; `scripts/session.sh` runs `scripts/goldrec-e2e.sh --transport nats-ws,direct` (NATS first) |
| `e2e.sh --account`: live NATS PASS on FTMO-Demo | done | `scripts/e2e.sh --account --transport nats-ws,nats-tcp` with the read-only password: `PASS nats-ws` and `PASS nats-tcp`, both `server="FTMO-Demo"`, `node=<login>`, a live tick at 40.6 s and 41.5 s (budget 60 s). Evidence: `.claude/outputs/nats/live-nats.log` |
| read-only guard | done | the window title must read `Read Only` (`scripts/lib/live.sh`, `title_read_only`); a login without it stops the run with exit 31 and no other transport starts (`docs/TESTING.md` §2a, §3) |
| Myfxbook authenticated probe | done (positioning only; sentiment still open) | `make probe-api` PASS, 2026-12-11: login and one outlook request ok, one XAUUSD observation, `quarantined=0`, quality `[]`, `budget_used=2` (`docs/goldrec.md` §4). The 15 s source is not run |
| `GOBRIDGE_TOKEN` guard with the NATS setup | closed | `docker-compose.yml` reads no `GOBRIDGE_TOKEN`; the token is required only by `docker-compose.direct.yml` and `GOBRIDGE_TRANSPORT=direct` |

## Open items, in priority order

0. **goldrec go-live.** The live-tick part is **done** (FTMO-Demo,
   2026-11-05, Session 5). Account setup: `docs/goldrec.md` §6. The
   Myfxbook authenticated probe is **done** (2026-12-11, Session 9).
   Still open: the 60 s paid pilot run (`docs/goldrec.md` §1), `goldrec-e2e.sh
   --source api --restart` with a demo account, and the 15 s positioning source
   (`docs/goldrec.md` §5, unresolved: the 2,880 a day allowance is below 5,760).

1. **Demo account end to end.** Set `MT5_LOGIN`/`MT5_PASSWORD`/`MT5_SERVER`
   (demo), run `docker compose up`, then run `examples/basic -trade`. Check
   and record:
   * the login appears in the hello
   * the `copy_ticks_range` and history row counts match the terminal
   * `order_send` open/close retcodes
2. **Allow-list robustness.** (Tooling to investigate it is in place:
   `scripts/mt5ctl.sh goto allowlist`, and `docs/TESTING.md`.)
   * `allow-host.sh` drives the UI by screen coordinates. If MetaQuotes moves
     the dialog it breaks; the entrypoint then logs "giving up" after 10
     attempts.
   * Ideas: find why the list doesn't persist across restarts (it is
     written encrypted to `config/settings.ini` on a clean exit, yet came back
     empty), or test whether the built-in MCP server (below) avoids the need
     for sockets.
3. **TLS.**
   * Go: `mt5.NewServer(tls.NewListener(ln, cfg), …)` already works.
   * EA: add `InpTLS`. After `SocketConnect`, call
     `SocketTlsHandshake(sock, host)` and switch to
     `SocketTlsSend`/`SocketTlsRead(Available)`.
   * Add a cert-pinning or CA option.
   * Docker: mount the certificates.
   * Test: a Go-only TLS test with FakeEA (FakeEA needs a TLS dial option).
4. **Reconnect helper in Go.** Today a reconnecting EA is a *new* `Terminal`
   from `Accept`. Add an optional `Session` wrapper that keys on login,
   re-subscribes ticks and lets callers wait for reconnection.
5. **Remaining Python API:**
   * `copy_rates_from`, `copy_ticks_from`
   * `order_calc_margin`, `order_calc_profit`
   * `orders_total`, `positions_total`, `history_*_total`
   * `market_book_add/get/release` (needs `OnBookEvent`, sent as events)
   * `history_*_get(position=)`
6. **Trade events.** Push `OnTradeTransaction` as `event:"trade"` so Go
   doesn't have to poll positions.
7. **Performance.**
   * Measure `copy_ticks_range` with 200k rows (JSON building in MQL5).
   * Consider a binary row format for bars and ticks if it's too slow.
8. **Image hardening.**
   * Pin the Wine version.
   * Run as non-root (currently root inside the container).
   * Optionally install WebView2.
   * Push to GHCR from CI. Building it needs ~7.3 GB and network access to
     MetaQuotes.
9. **Explore the terminal's built-in MCP server.** Builds from 2026 start an
   MCP endpoint (`http://127.0.0.1:22346/mcp`, API key in
   `config/assistant.ini`). Document what tools it exposes. It might replace
   or complement the EA for some calls.
10. **Multi-account.** One container per account works now. Document a
   compose example with N terminals and one Go server (`Hello().Login`
   identifies each).

## NATS transport: open items

Still open at the end of Session 8. Source: the reports under
`.claude/outputs/nats/` (named in brackets), checked against the code.

A. **Design decisions**
   * **Discover clears every node.** One `gomql5.discover` subject serves all
     nodes, so a second Go process resets every node's tick subscriptions, and
     the first process is not told. Documented and pinned by tests. Decide
     between a per-node discover subject with a broadcast to find nodes, or
     keeping the global reset; a notification needs a protocol addition
     [fix-f3c, fix-f3, chal-f3].
   * **Node `rpc` is allowed.** `ReservedNodes` is `hello` and `bye` only. Node
     `hello`'s request subject, `gomql5.hello.rpc`, is also node `rpc`'s hello
     subject. Go's request to node `hello` is caught by its own hello
     subscription and dropped with a log line. Reserving `rpc` also needs an EA
     `ValidNode` change [fix-f12, fix-f12-f1].
   * **Test hook in `GoBridge.mq5`.** `#define GOBRIDGE_E2E_LOGIN_FILE` is
     inert unless `--check node` adds it. The reviewer decides whether a test
     hook in the EA is acceptable, or whether a wrapper `.mq5` and an entrypoint
     switch are preferred [t4-gap2].
   * **Login-following nodes share one password.** The EA sends one
     `InpNatsPass`, so every node it may take needs a user with that password
     [fix-f12-f1].

B. **Not yet run on a real terminal**
   * A non-default `GOBRIDGE_HEARTBEAT_MS` (for example 7000, which makes Go wait
     21 s). Go-side coverage is `TestEAHeartbeatAboveDefaultTimeout` [f2].
   * A response above `max_payload` over NATS. The `--check large` run is 5 MB,
     under the 32 MiB limit [ea-report].
   * The login race that ends on `default` [t3-report, t3-fix]. The live NATS
     run (Session 9) logged in and showed `node=<login>` on both transports, but
     no run in the evidence forces the race.
   * A `bye` when the terminal closes is best effort: the terminal invalidates
     the EA's sockets during shutdown. Go's heartbeat timeout is the backstop
     [ea-report].
   * Whether the terminal re-initialises the EA on the Options dialog's OK, or
     only invalidates its sockets (fakenats scenario d's side observation). The
     trickle gap in scenario a cannot show read boundaries [t3-report].

C. **Go side and tooling**
   * **Revival after a heartbeat timeout.** A late hello from the session whose
     terminal timed out makes a new Terminal for the same `(node, session)`.
     The contract does not say, and no test covers it [t1-report].
   * **goldrec.** `priceLoop` now returns `mt5: server closed` when the Go NATS
     connection closes, where it used to wait for the context. Whoever owns
     goldrec's reconnect handling should check it [F5-report].
   * **Test helper fragility.** `closedListeners` reads an unexported nats.go
     field. It fails loudly after a nats.go upgrade rather than passing silently
     [fix-f56-challenge].
   * **Misleading failure text.** `TestRestartFails/every_subscribe_sends_a_tick`
     reports "no longer keeps the dead process's subscriptions" for a different
     cause, because restart has no control step [t4-gap2].
   * **`make fakenats-ea` runs the default scenarios only.** The Makefile passes
     neither `--ws-port` nor `--node`, so `w`, `n` and `v` need
     `scripts/fakenats-ea.sh` [this session].
   * **`scripts/mt5ctl.sh goto experts-log` opens Code Base**, because a badge
     shifts the tab row (UI coordinates in `docker/mt5/lib.sh`). The
     `experts-log` screenshot is then the wrong screen [ea-report, t4].
   * **Large responses are slow.** The `CJsonWriter` took seconds to minutes
     for responses over a few hundred KB. This predates NATS and affects direct
     mode too. Only rates were measured [ea-report]. See item 7.

## Decisions already made (don't revisit without cause)

* Our own EA plus TCP, not a reverse-engineered pipe and not a Python sidecar.
* Go is the TCP server; the EA dials out (forced by MQL5).
* Plain TCP now; TLS is designed in (`NewServer` takes any `net.Listener`).
* Requests are flat JSON, so the MQL5 parser stays small. Responses can nest.
* Licence: MIT.
