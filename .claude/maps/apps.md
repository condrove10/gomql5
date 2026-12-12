# apps

## Purpose

The Go recorder in `apps/goldrec` polls Myfxbook XAUUSD positioning and records broker ticks from a GoBridge EA side by side, as append-only JSON Lines, with no order code path. The EA reaches it over NATS by default (`-transport nats`, `-nats-url`, user `NATS_GO_USER` default `go`, password `NATS_GO_PASS`); `-transport direct` is the opt-in, where the EA dials `-listen` with `GOBRIDGE_TOKEN`.
Health poll, symbol retry and resync live in `apps/goldrec/record/recorder.go`; `-check-live` verdicts live in `apps/goldrec/record/livecheck.go`.
The Myfxbook adapter (`apps/goldrec/myfxbook/`) spends a 24h request budget through `ledger.go` before each vendor send.
`examples/basic` is a separate demo that uses the `mt5` package directly.

## Flows

Call flow: startup and mode dispatch

```mermaid
flowchart TD
  A["main: parse flags"] --> B{"-check-live"}
  B -- yes --> C["record.CheckLive, print reason, exit RC"]
  B -- no --> D["record.Open -out store"]
  D --> E{"-source"}
  E -- api --> F["myfxbook.OpenLedger and Client"]
  E -- replay --> G["record.Replay files"]
  E -- none --> H["no positioning source"]
  F --> I["record.New validates and sets defaults"]
  G --> I
  H --> I
  I --> J["openPrices: natsbridge.NewServer (nats, default) or mt5.Listen (direct); no listener when the address is empty or -once"]
  J --> K{"-once"}
  K -- yes --> L["Recorder.PollOnce, print probe line"]
  K -- no --> M["Recorder.Run until signal or -duration"]
```

Request lifecycle: one positioning poll

```mermaid
flowchart TD
  A["positioningLoop every Interval"] --> B["Recorder.PollOnce"]
  B --> C["Source.Fetch: myfxbook.Client.Fetch"]
  C --> D{"session held"}
  D -- no --> E["loginOnce: login.json"]
  D -- yes --> F["get: get-community-outlook.json"]
  E --> G["get: Ledger.Reserve before send"]
  F --> G
  G --> G2{"ledger writable (reopen + repair after a failed write)"}
  G2 -- no --> I2["attempt status ledger_error, no request; recorder stops after 3 polls or 5 min"]
  G2 -- yes --> H{"budget left"}
  H -- no --> I["attempt status budget_exhausted, no request"]
  H -- yes --> J["HTTP GET to vendor"]
  J --> K{"invalid session"}
  K -- yes, once per call --> D
  K -- no --> L["Parse, then Normalize per symbol"]
  L --> M["Store.Append attempts and observations"]
  I --> M
  I2 --> M
```

Data flow: terminal connection and ticks

```mermaid
flowchart TD
  A["priceLoop: Server.Accept"] --> B["serveTerminal: Hello, conn counter +1"]
  B --> C["pollHealth: AccountInfo, TerminalInfo, Ping"]
  C --> D["healthLoop goroutine every HealthEvery"]
  C --> E["selectSymbol: SymbolSelect retried every SelectRetry"]
  E --> F["SubscribeTicks"]
  F --> G["Ticks channel"]
  G --> H["Store.Append prices, Status ticks"]
  D --> I{"trade server connected changed"}
  I -- yes --> J["resync reason trade_server_connected"]
  G --> K{"no ticks for ResyncQuiet"}
  K -- yes --> L["resync reason no_ticks"]
  J --> E
  L --> E
```

Call flow: -check-live judgement

```mermaid
flowchart TD
  A["goldrec -check-live with -out, -expect-login, -expect-server, -conn"] --> B["CheckLive(LiveCheck)"]
  B --> C["readLiveEvents: events.jsonl for the connection"]
  C --> D["readLivePrices: prices.jsonl"]
  D --> E{"L1 account identity"}
  E -- "login 0 or not yet seen" --> P1["pending account"]
  E -- "login differs" --> W["wrong_account, rc 25"]
  E -- "server differs past fallback hold" --> FB["fallback_server, rc 22"]
  E -- match --> F{"L2 trade server connected"}
  F -- no --> P2["pending connected"]
  F -- yes --> G{"L5 pace and restart checks"}
  G -- bad --> ST["stale_ticks, rc 29"]
  G -- ok --> H{"L4 fresh ticks at least MinFresh"}
  H -- no --> P3["pending ticks"]
  H -- yes --> I{"L6 last tick age within limit"}
  I -- no --> ST
  I -- yes --> OK["ok, rc 0"]
```

Module dependencies

```mermaid
flowchart LR
  M["apps/goldrec main"] --> R["record package"]
  M --> Y["myfxbook package"]
  M --> T["mt5 package"]
  R --> Y
  R --> T
  X["examples/basic"] --> T
  EA["GoBridge EA over the wire"] -.-> T
  S["scripts: goldrec-e2e.sh, session.sh, Makefile"] --> M
```

## Key symbols

| Symbol | Kind | Path | Grep anchor | Role |
|---|---|---|---|---|
| main flags | Function | apps/goldrec/main.go | `flag.Bool("check-live"` | Flag parsing, -check-live exit path, source dispatch |
| record.New | Function | apps/goldrec/record/recorder.go | `func New(cfg Config)` | Validates Config and applies defaults |
| Config.SelectRetry | Field | apps/goldrec/record/recorder.go | `SelectRetry time.Duration` | Retry period while the terminal refuses the broker symbol |
| Recorder | Struct | apps/goldrec/record/recorder.go | `type Recorder struct {` | Run state, per-connection terminal state, status snapshot |
| Recorder.Run | Method | apps/goldrec/record/recorder.go | `func (r *Recorder) Run(ctx` | Starts positioning, price and housekeeping goroutines; stops on store failure |
| Recorder.PollOnce | Method | apps/goldrec/record/recorder.go | `func (r *Recorder) PollOnce(ctx` | One vendor round: attempts, observations, quarantine |
| Recorder.priceLoop | Method | apps/goldrec/record/recorder.go | `func (r *Recorder) priceLoop(ctx` | Accepts EA connections and serves each one in turn |
| Recorder.serveTerminal | Method | apps/goldrec/record/recorder.go | `func (r *Recorder) serveTerminal(` | Per-connection flow: Hello, first poll, health loop, symbol select, tick append |
| Recorder.healthLoop | Method | apps/goldrec/record/recorder.go | `func (r *Recorder) healthLoop(` | Ticker that calls pollHealth every HealthEvery until disconnect |
| Recorder.pollHealth | Method | apps/goldrec/record/recorder.go | `func (r *Recorder) pollHealth(` | AccountInfo, TerminalInfo and Ping; writes events on change only |
| Recorder.selectSymbol | Method | apps/goldrec/record/recorder.go | `func (r *Recorder) selectSymbol(` | Retries SymbolSelect for the connection's life, logs changed candidates |
| Recorder.resync | Method | apps/goldrec/record/recorder.go | `func (r *Recorder) resync(` | Re-selects and re-subscribes, records select error and candidates |
| CheckLive | Function | apps/goldrec/record/livecheck.go | `func CheckLive(c LiveCheck)` | Read-only verdict for one connection: reason, RC, Waiting |
| LiveCheck | Struct | apps/goldrec/record/livecheck.go | `type LiveCheck struct {` | Inputs: Dir, ExpectLogin, ExpectServer, MinFresh, Conn |
| Client.Fetch | Method | apps/goldrec/myfxbook/client.go | `func (c *Client) Fetch(ctx` | Login if needed, outlook fetch, one re-login per call on invalid session |
| Ledger.Reserve | Method | apps/goldrec/myfxbook/ledger.go | `func (l *Ledger) Reserve(` | Records a request before send, or returns ErrBudget |
| Normalize | Function | apps/goldrec/myfxbook/parse.go | `func Normalize(` | Derives values per symbol; sets Quarantined when a needed field is unreadable |
| main transport flag | Flag | apps/goldrec/main.go | `transport := flag.String("transport", "nats"` | `nats` (default, both connect to -nats-url) or `direct` (opt-in); `-listen` with nats is a usage error |
| openPrices | Function | apps/goldrec/main.go | `func openPrices(transport, addr string` | Builds the EA side for the chosen transport: NATS connection plus natsbridge.NewServer, or mt5.Listen for direct; an empty address returns no Acceptor |
| record.Acceptor | Interface | apps/goldrec/record/recorder.go | `type Acceptor interface {` | `Accept(ctx) (*mt5.Terminal, error)`; satisfied by *natsbridge.Server (NATS) and *mt5.Server (direct) |
| Listen | Function | mt5/server.go | `func Listen(addr string, cfg Config)` | Direct transport: opens the listener the GoBridge EA dials into (opt-in) |
| ErrLedger | Variable | apps/goldrec/myfxbook/ledger.go | `var ErrLedger = ` | Sentinel for an unusable request ledger; a reservation that fails with it sends nothing |
| ledgerFault | Struct | apps/goldrec/myfxbook/ledger.go | `type ledgerFault struct` | Keeps the cause's text; Unwrap matches both ErrLedger and the cause |
| Ledger.reopen | Method | apps/goldrec/myfxbook/ledger.go | `func (l *Ledger) reopen(` | Reloads the ledger file after a failed write; never creates a missing file |
| Repair | Struct | apps/goldrec/myfxbook/ledger.go | `type Repair struct` | One repaired ledger line: Kind, Line, Bytes, Charged, Archive |
| RepairTornTail | Constant | apps/goldrec/myfxbook/ledger.go | `RepairTornTail    = "torn_tail"` | Repair kind for an unterminated last line that is not a record |
| Ledger.Repairs | Method | apps/goldrec/myfxbook/ledger.go | `func (l *Ledger) Repairs(` | Repairs from OpenLedger and later in-process reopens, for the caller to log |
| repairLedgerTail | Function | apps/goldrec/myfxbook/ledger.go | `func repairLedgerTail(` | Writes and syncs the replacement before truncating; returns the backup path |
| rewriteLedger | Function | apps/goldrec/myfxbook/ledger.go | `func rewriteLedger(` | Rewrites damaged lines; any failure before the rename leaves the ledger as found |
| chargeDamaged | Function | apps/goldrec/myfxbook/ledger.go | `func chargeDamaged(` | Charges damaged lines conservatively, with times bounded by neighbouring valid records |
| StatusLedger | Constant | apps/goldrec/myfxbook/client.go | `StatusLedger         = "ledger_error"` | Attempt status when the ledger refused the reservation; no request was sent |
| Recorder.trackLedger | Method | apps/goldrec/record/recorder.go | `func (r *Recorder) trackLedger(` | Counts consecutive ledger-refused polls; decides when to give up |
| maxLedgerFailedPolls | Constant | apps/goldrec/record/recorder.go | `maxLedgerFailedPolls = 3` | Ledger escalation: recorder stops after this many refused polls |
| maxLedgerOutage | Constant | apps/goldrec/record/recorder.go | `maxLedgerOutage      = 5 * time.Minute` | Ledger escalation: recorder stops after this long since the first refusal |
| Status.LedgerError | Field | apps/goldrec/record/recorder.go | `LedgerError string` | Status snapshot field carrying the last ledger error text |

## Contract

| Endpoint or message | Server | Client | Payload |
|---|---|---|---|
| Myfxbook login.json | Myfxbook vendor API | myfxbook.Client.loginOnce | Query: email, password (from MYFXBOOK_EMAIL, MYFXBOOK_PASSWORD; never recorded) |
| Myfxbook get-community-outlook.json | Myfxbook vendor API | myfxbook.Client.Fetch via get | Query: session |
| Myfxbook logout.json | Myfxbook vendor API | myfxbook.Client.Logout via get | Query: session |
| EA Hello (sent on connect) | apps/goldrec (openPrices: natsbridge.Server over NATS, default; mt5.Server for direct) | GoBridge EA | protocol.Hello: Login, Server, Company, Build, EAVersion; over NATS, the node-scoped hello on gomql5.hello.<node> |
| NATS connection (default) | NATS server, users.conf user `go` (NATS_GO_PASS) | apps/goldrec openPrices (nats.Connect, name `goldrec`, reconnects forever 1 s apart) | subscribe the EA's node-scoped hello, bye and evt; discover and rpc requests through natsbridge |
| Terminal Ping | GoBridge EA | record.pollHealth | No arguments; reply is the trade server clock in seconds |
| Terminal TerminalInfo | GoBridge EA | record.pollHealth | No arguments; reply carries Connected and Build |
| Terminal AccountInfo | GoBridge EA | record.pollHealth | No arguments; recorder keeps only login, server, company, trade_allowed |
| Terminal SymbolSelect | GoBridge EA | Recorder.selectSymbol, Recorder.resync | symbol string, enable bool |
| Terminal SymbolsGet | GoBridge EA | Recorder.selectSymbol, Recorder.resync | group pattern string, selectedOnly bool |
| Terminal SubscribeTicks | GoBridge EA | Recorder.serveTerminal | symbol string; ticks then arrive on the Ticks channel |

## Dependencies

| Direction | Area | Through |
|---|---|---|
| apps -> client | client | `mt5` package imported by apps/goldrec and examples/basic: Listen (direct), Terminal methods, Tick, ServerTimeMsc; `mt5/natsbridge` (NewServer, Accept) for NATS |
| apps -> ea | ea | the EA reaches goldrec over NATS (`natsbridge.NewServer`, default) or, opt-in, `mt5.Listen` with GOBRIDGE_TOKEN |
| apps -> nats | client (natsbridge) | `openPrices` connects as NATS user `go`; password NATS_GO_PASS, never logged |
| apps -> protocol | protocol | Terminal.Hello() returns protocol.Hello; apps reads its fields without importing protocol |
| examples -> client | client | examples/basic imports `mt5` for Listen and Config (part of the apps area) |
| tooling -> apps | tooling | scripts/goldrec-e2e.sh, scripts/session.sh and the Makefile run apps/goldrec |
