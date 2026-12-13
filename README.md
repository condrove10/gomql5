# gomql5

A pure-Go client for **MetaTrader 5**, with an API modelled on the official
[`MetaTrader5`](https://pypi.org/project/MetaTrader5/) Python package. It also
ships a Docker image that runs the MT5 terminal headless under Wine, and one
application built on it: [`goldrec`](#goldrec-gold-positioning-recorder), a
read-only recorder for Myfxbook XAUUSD positioning next to broker gold ticks.

```
┌──────────────── docker: mt5 ─────────────────┐          ┌──── your Go app ────┐
│ Wine ─ terminal64.exe ─ GoBridge.mq5 (EA) ───┼── TCP ──▶│ mt5.Server          │
│        (headless Xvfb, optional VNC)         │  4-byte  │  └─ *mt5.Terminal   │
└──────────────────────────────────────────────┘  len+JSON└─────────────────────┘
```

| | |
|---|---|
| **Library** (`mt5`, `protocol`) | account, symbols, ticks and bars, orders and positions, history, trading, live tick streaming, raw calls |
| **EA** (`mql5/`) | GoBridge Expert Advisor: dials your Go app and serves requests inside the terminal |
| **Image** (`docker/mt5`) | MT5 + Wine + Xvfb; compiles the EA, logs in, allow-lists your host, attaches the EA |
| **Testing kit** | `mt5test.FakeEA` mock, fuzz targets, end-to-end scripts, a one-command verification session (`make session`) |
| **App** (`apps/goldrec`) | Myfxbook XAUUSD long/short positioning + broker gold ticks → append-only JSONL with provenance |

Contents:

1. [Why not port the Python package?](#why-not-port-the-python-package)
2. [Quick start](#quick-start)
3. [NATS transport](#nats-transport)
4. [Using the package](#using-the-package)
5. [goldrec](#goldrec-gold-positioning-recorder)
6. [Make targets and verification sessions](#make-targets-and-verification-sessions)
7. [Testing](#testing)
8. [Without Docker](#without-docker)
9. [Layout](#layout)

## Why not port the Python package?

The `MetaTrader5` wheel only runs on Windows. It's a thin wrapper around a
compiled module that talks to `terminal64.exe` over an **undocumented named
pipe** (`\\.\pipe\MT5.Terminal.<hash>`). A Go port would mean
reverse-engineering that private protocol, and it would still be tied to
Windows.

Instead, a small open-source MQL5 Expert Advisor runs inside the terminal and
connects out to your Go program over TCP. The protocol is ours and documented
([docs/protocol.md](docs/protocol.md)). MQL5 sockets can only connect, never
listen, so the Go side is the server. For how MT5 runs on Linux/Docker in
2026, see [docs/docker.md](docs/docker.md).

## Quick start

### Docker Compose (terminal + example app)

```bash
cp .env.example .env
```

Edit `.env`: set `NATS_EA_PASS` and `NATS_GO_PASS` (each
`openssl rand -hex 24`) and a **demo** account (`MT5_LOGIN`, `MT5_PASSWORD`,
`MT5_SERVER`), and optionally `VNC_PASSWORD`.

```bash
docker compose up --build
```

The EA and the Go app meet on the `nats` service: NATS is the default
transport (see [NATS transport](#nats-transport)). The `app` service runs
[`examples/basic`](examples/basic/main.go). It prints account info, symbol
info and the last H1 bars, then streams ticks.

On start, the `mt5` container:

1. Compiles the EA (the log shows `Result: 0 errors, 0 warnings`).
2. Logs in with `MT5_*`.
3. Resolves `nats` (the EA's peer) to an IP.
4. Adds that IP to the terminal's allowed-host list by driving the Options
   dialog with `xdotool`.
5. Checks that the EA connected, and retries if it didn't.

Use `docker stop -t 30` so the terminal can shut down cleanly. Details and
caveats are in [docs/docker.md](docs/docker.md).

The direct link (the EA dials the app, no NATS server) stays available as an
opt-in: set `GOBRIDGE_TOKEN` (`openssl rand -hex 24`) in `.env` and run its own
compose file instead of `docker-compose.yml`:

```bash
docker compose -f docker-compose.direct.yml up --build
```

> **No account, no live data.** Without `MT5_*` the terminal shows only its
> bundled history and cached quotes (`TerminalInfo.Connected == false`). The
> first "tick" you see is the cached quote, not the market.

### Your own Go app against the container (host networking, direct link)

Without a NATS server, the direct link is the shortest path. It is opt-in on
both sides (`-transport direct`, `GOBRIDGE_TRANSPORT=direct`):

```bash
GOBRIDGE_TOKEN=dev go run ./examples/basic -transport direct -listen 127.0.0.1:7788 -symbol XAUUSD -ticks 0
```

```bash
docker run --rm --network host --shm-size 512m -e GOBRIDGE_TRANSPORT=direct -e GOBRIDGE_TOKEN=dev -e GOBRIDGE_HOST=127.0.0.1 -e GOBRIDGE_PORT=7788 -e MT5_LOGIN -e MT5_PASSWORD -e MT5_SERVER gomql5/mt5:local
```

Build the image first with `make image` (or `scripts/e2e.sh --build`).

## Examples

`examples/` holds small programs, one action each, with a README in every
directory. They share the transport flags, so the same binary runs over NATS or
the direct link.

| Program | Action |
|---|---|
| [`examples/basic`](examples/basic/README.md) | account, terminal, bars, tick stream, optional demo trade |
| [`examples/symbols`](examples/symbols/README.md) | list symbols and the age of each quote |
| [`examples/sub`](examples/sub/README.md) | subscribe to one or more symbols, print ticks as JSON lines |
| [`examples/unsub`](examples/unsub/README.md) | unsubscribe and prove that the stream stops |
| [`examples/stats`](examples/stats/README.md) | one snapshot of hello, terminal, account and capabilities |
| [`examples/tui`](examples/tui/README.md) | full-screen board with keys for sub, unsub and refresh |

```bash
docker compose up -d nats mt5
NATS_GO_PASS=<password> go run ./examples/stats -symbol BTCUSD
```

The index is [examples/README.md](examples/README.md).

## NATS transport

NATS is the default and preferred transport: the EA and the Go app meet on a
NATS server instead of the EA dialling the app. It is the default of the image
(`GOBRIDGE_TRANSPORT`), the EA (`InpTransport`), `examples/basic` and
`tools/e2eprobe` (`-transport`); the direct link is the opt-in alternative.
The wire contract is in [docs/protocol.md](docs/protocol.md), "NATS
transport"; the compose setup is `docker-compose.yml`, the server config
`docker/nats/`.

### Run it with compose

Set `NATS_EA_PASS` and `NATS_GO_PASS` in `.env` (the other values as in the
quick start; `GOBRIDGE_TOKEN` is not needed), then:

```bash
docker compose up --build
```

* The `nats` service is `nats:2.15.3`, with `docker/nats/nats.conf` and
  `docker/nats/users.conf` mounted read-only. It publishes no ports to the host.
* `docker-compose.yml` refuses to start without `NATS_EA_PASS` and
  `NATS_GO_PASS`. `docker-compose.direct.yml` (the direct link) does not ask
  for them; it needs `GOBRIDGE_TOKEN` instead.
* The EA tries the WebSocket port (`NATS_WS_PORT`, default 8080) first and
  falls back to TCP 4222. The app runs with `-transport nats`.

To check the transports from the host (a real terminal, one run per transport):

```bash
scripts/e2e.sh --build --transport direct,nats-ws,nats-tcp --check large,reconnect
```

`--check` also takes `clients`, `restart` and `node`, which need `nats-*`.

With a broker account (`MT5_LOGIN`, `MT5_PASSWORD`, `MT5_SERVER` in the
environment or in `.env`, `E2E_ENV` to pick another file), the same run logs
the terminal in and needs a live tick:

```bash
scripts/e2e.sh --account --transport nats-ws,nats-tcp
```

Each transport passes only when the EA ends on the login's node, its hello and
`account_info` name your login on the expected server, and a live tick (not
the cached quote) arrives within `LIVE_BUDGET` seconds (default 60). The login
is printed as `<login>`. A login the broker rejects stops the run at once
(exit 23) without trying the next transport, and so does a window title
without `Read Only` (exit 31): use the investor password. `make e2e-live-nats` runs it
with a session log (`make session` too, when `MT5_*` is set). Details: `docs/TESTING.md` §3, "With a broker account".

### Several nodes

Each terminal has a node id: `GOBRIDGE_NODE` (the EA's `InpNode`), else the
account login, else `default`. The NATS server holds one user per node, and
that user may only use the node's own subjects. The shipped
`docker/nats/users.conf` has node `default` only. For other nodes, generate
the users file:

```bash
NATS_EA_NODES="default 424242" go run ./tools/natsusers -o users.local.conf
```

`tools/natsusers` writes no secret. Each node's password is read by the
server from its own variable, `NATS_EA_PASS_<node>` (`-` written as `_`). It
refuses the reserved ids `hello` and `bye`, ids that are not one subject token
(letters, digits, `-`, `_`), and two nodes that map to the same variable.

Mount the file in an override file, give the `nats` service a password
variable per node, and set the terminal's node. For one terminal on node
`424242`:

```yaml
# docker-compose.nodes.yml
services:
  nats:
    environment:
      NATS_EA_PASS_424242: ${NATS_EA_PASS:?set NATS_EA_PASS in .env}
    volumes:
      - ./users.local.conf:/etc/nats/users.conf:ro
  mt5:
    environment:
      GOBRIDGE_NODE: "424242"
```

```bash
docker compose -f docker-compose.yml -f docker-compose.nodes.yml up --build
```

A terminal with no `GOBRIDGE_NODE` that follows its account login needs a
user for every node it may take. It sends one password (`InpNatsPass`) for all
of them, so each such node's `NATS_EA_PASS_<node>` must hold that same value.
List those nodes in `NATS_EA_NODES`.

### The Go side

```go
nc, err := nats.Connect("nats://nats:4222", nats.UserInfo("go", os.Getenv("NATS_GO_PASS")))
srv, err := natsbridge.NewServer(nc, natsbridge.Config{}) // publishes gomql5.discover
term, err := srv.Accept(ctx)                              // one *mt5.Terminal per (node, session)
```

`examples/basic -nats-url nats://nats:4222` does the same (NATS is its default
transport), with the user from `NATS_GO_USER` (default `go`) and the password
from `NATS_GO_PASS`.

Rules that differ from direct mode:

* **One Go process per NATS server.** Tick subscriptions belong to the EA.
  Every `gomql5.discover`, which a starting Go process sends, clears them on
  every node, and the EA does not tell the process that was already running.
  Subscribe again after each `Accept`.
* A new session for a node closes that node's previous `Terminal` with
  `mt5.ErrClosed`.
* A terminal closes with `ErrClosed` when the EA says `bye`, when its hellos
  stop for three times the `heartbeat_ms` it announces (6 s by default), or
  when a ping fails.
* When the `*nats.Conn` closes for good, `Accept` returns an error that
  matches both `mt5.ErrServerClosed` and `nats.ErrConnectionClosed`.

### Migration: older NATS EAs do not work

An EA or Go side built before the per-node change (the `984abc5` base of this
branch) cannot talk to the current server or the current Go side. Compared
with that base, the protocol changed in these ways:

* The EA publishes its hello and bye on `gomql5.hello.<node>` and
  `gomql5.bye.<node>`, not `gomql5.hello` and `gomql5.bye`. The base Go side
  subscribed to the bare subjects, and the current one to the wildcards.
* The NATS users are `ea-<node>` and `go`, not `ea` and `go`. The current
  `nats.conf` has no user `ea`, so a CONNECT as `ea` is refused.
* The hello carries `heartbeat_ms`, and the Go side times out from it. The base
  hello has no such key.
* `EA_VERSION` is `0.1.0` in both, so the hello cannot tell the versions
  apart.

Rebuild the image, or copy `mql5/` into the terminal's MQL5 folder, and build
the app from the same commit. Then use the current `docker/nats` files and set
`NATS_EA_PASS` and `NATS_GO_PASS`. Direct mode needs no change, but an oversized
direct response now gets an error reply instead of no reply.

### Migrating from the direct default

NATS is now the default everywhere. A setup written for the direct link needs
one of these changes:

* **`docker run gomql5/mt5:local`** without `GOBRIDGE_TRANSPORT` is NATS. The
  entrypoint stops at start-up unless `NATS_EA_PASS` is set. For the direct
  link, pass `-e GOBRIDGE_TRANSPORT=direct -e GOBRIDGE_TOKEN=…` (the command
  in "Your own Go app" above).
* **`docker compose up`** (`docker-compose.yml`) needs `NATS_EA_PASS` and
  `NATS_GO_PASS` in `.env`. Without them Compose stops with `required variable
  NATS_EA_PASS is missing a value`. For the direct link, keep `GOBRIDGE_TOKEN`
  in `.env` and run `docker compose -f docker-compose.direct.yml up --build`.
  That file needs no NATS variable.
* **`docker-compose.nats.yml` is gone.** `docker-compose.yml` is the NATS setup
  itself, so `-f docker-compose.yml -f docker-compose.nats.yml` becomes plain
  `docker compose up`.
* **`GOBRIDGE_TOKEN` is not read by the NATS setup.** It is only needed for the
  direct link.
* **`examples/basic`, `tools/e2eprobe` and `goldrec` default to `-transport
  nats`.** For the old link, pass `-transport direct` and the address the EA
  dials (`-listen`, default `:7788`), with `GOBRIDGE_TOKEN` set.
* **`scripts/e2e.sh` and `scripts/goldrec-e2e.sh` default to `nats-ws`.** Pass
  `--transport direct` for the direct link.
* **An EA built before the node-scoped subjects does not work** with the
  current server or Go side. See "Migration: older NATS EAs do not work" above.

## Using the package

```bash
go get github.com/condrove10/gomql5
```

Every snippet below is taken from a runnable example:
[`mt5/example_test.go`](mt5/example_test.go) and
[`apps/goldrec/myfxbook/example_test.go`](apps/goldrec/myfxbook/example_test.go).
`go test ./...` runs them against the fake EA and checks their output.

### Connect and query

```go
srv, err := mt5.Listen(":7788", mt5.Config{Token: os.Getenv("GOBRIDGE_TOKEN")})
if err != nil { … }
defer srv.Close()

term, err := srv.Accept(ctx)       // blocks until an EA completes the handshake
defer term.Close()
h := term.Hello()                  // h.Login, h.Server, h.Company, h.Build, h.EAVersion

ai, _ := term.AccountInfo(ctx)
fmt.Printf("balance %.2f %s, leverage 1:%d\n", ai.Balance, ai.Currency, ai.Leverage)

tk, _ := term.SymbolInfoTick(ctx, "XAUUSD")
fmt.Println(tk.Bid, tk.Ask, mt5.ServerTimeMsc(tk.TimeMsc))   // broker time

bars, _ := term.CopyRatesFromPos(ctx, "XAUUSD", mt5.TimeframeH1, 0, 100) // oldest first
for _, b := range bars {
    fmt.Println(mt5.ServerTime(b.Time), b.Open, b.High, b.Low, b.Close, b.TickVolume)
}
```

More calls, each with the same arguments as in Python:

```go
ti, _ := term.TerminalInfo(ctx)                           // ti.Connected: logged in to a trade server?
n, _ := term.SymbolsTotal(ctx, false)
names, _ := term.SymbolsGet(ctx, "*XAU*,*GOLD*", false)   // names only; wildcard groups as in MT5
si, _ := term.SymbolInfo(ctx, "XAUUSD")                   // digits, contract size, volume steps, …
_ = term.SymbolSelect(ctx, "XAUUSD", true)                // add to Market Watch

from := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)      // read as BROKER time (wall clock)
rates, _ := term.CopyRatesRange(ctx, "XAUUSD", mt5.TimeframeM5, from, from.Add(24*time.Hour))
ticks, _ := term.CopyTicksRange(ctx, "XAUUSD", from, from.Add(time.Hour), mt5.CopyTicksAll)

orders, _ := term.OrdersGet(ctx, mt5.Filter{Symbol: "XAUUSD"})    // pending orders
pos, _ := term.PositionsGet(ctx, mt5.Filter{})                    // all open positions
deals, _ := term.HistoryDealsGet(ctx, from, time.Time{}, mt5.Filter{}) // zero "to" = now + 1 day
```

### Stream ticks

```go
if err := term.SubscribeTicks(ctx, "XAUUSD"); err != nil { … }
for {
    select {
    case tk := <-term.Ticks():
        fmt.Printf("%s %.2f/%.2f\n", tk.Symbol, tk.Bid, tk.Ask)
    case <-term.Done():
        log.Println("disconnected:", term.Err())   // see "Reconnects" below
        return
    }
}
```

The EA polls subscribed symbols every `InpTimerMs` (10 ms) and pushes a tick
whenever `time_msc` changes. If you stop reading, ticks beyond
`Config.TickBuffer` (default 4096) are dropped rather than blocking responses.
`term.DroppedTicks()` counts them. Ticks between polls and during a
disconnect are not delivered, and nothing counts them. A consumer that needs
every tick should treat `term.CopyTicksRange` from the last stored `time_msc`
as the record, on reconnect and periodically.

### Reconnects

A reconnecting EA is a **new** `Terminal` from `Accept`, and subscriptions do
not carry over. Over NATS the same holds for a running EA that a (re)started
Go process finds through `gomql5.discover`: the discover clears its tick
subscriptions, and one Go process controls them. Loop:

```go
for {
    term, err := srv.Accept(ctx)
    if err != nil { return err }            // ctx done or server closed
    _ = term.SubscribeTicks(ctx, "XAUUSD")  // re-subscribe every time
    serve(ctx, term)                        // until <-term.Done()
    term.Close()
}
```

The heartbeat (`Config.PingInterval`, default 15 s) closes a terminal whose
EA stopped answering, so `Done()` fires even on a silent network drop.

### Trading

```go
res, err := term.OrderSend(ctx, mt5.TradeRequest{
    Action: mt5.TradeActionDeal, Symbol: "EURUSD", Volume: 0.01,
    Type: mt5.OrderTypeBuy, TypeFilling: mt5.OrderFillingIoc, Deviation: 20,
    // Price 0 on a market deal: the EA fills in the current ask/bid.
})
switch {
case err != nil:                           // outcome may be unknown; reconcile before retrying
case res.Retcode != mt5.TradeRetcodeDone:  // rejected: res.Retcode, res.Comment
}
chk, _ := term.OrderCheck(ctx, req)        // margin/validity check without sending
```

As in Python, a rejected trade is **not** a Go error. Use a demo account:
`examples/basic -trade` opens and closes a minimum-volume position.

### Errors, timeouts, raw calls

```go
_, err := term.SymbolInfoTick(ctx, "NOPE")
var pe *protocol.Error
if errors.As(err, &pe) && pe.Code == protocol.ErrCodeNotFound { … }   // -4
```

Error codes:

* `-1`: failure
* `-2`: invalid params
* `-4`: not found
* `-7`: unknown method
* Positive codes are MQL5 `GetLastError()` values.

A call without a context deadline gets `Config.RequestTimeout` (30 s).
`errors.Is(err, mt5.ErrClosed)` means the connection is gone.
Calls with an already cancelled context, or cancelled while waiting for the
writer, are rejected before sending. A cancellation racing with transmission,
or a later timeout, cannot establish whether the terminal acted on a request.
Reconcile order state with the broker before deciding whether to retry.
Once a request starts transmitting, the write gets at least 1 s even if the
context deadline is sooner, so `Call` can return up to about 1 s after a short
deadline. A peer that does not accept the frame in that time fails the
connection.

For a method the EA has but Go has no wrapper for yet:

```go
var out json.RawMessage
err := term.Call(ctx, "some_method", map[string]any{"symbol": "XAUUSD", "n": 5}, &out) // scalar params only
```

### Configuration

| `mt5.Config` field | default | |
|---|---|---|
| `Token` | required | shared secret the EA must present (`InpToken` / `GOBRIDGE_TOKEN`) |
| `AllowNoToken` | false | local testing only |
| `HandshakeTimeout` | 10 s | wait for the EA's hello |
| `RequestTimeout` | 30 s | calls whose context has no deadline |
| `PingInterval` | 15 s | heartbeat; negative disables |
| `TickBuffer` | 4096 | `Ticks()` capacity |
| `MaxFrame` | 32 MiB | largest accepted frame |
| `Logger` | `slog.Default()` | connection logs and EA `log` events |

TLS: `mt5.NewServer(tls.NewListener(ln, cfg), mt5.Config{…})` works on the Go
side today. The EA side is on the [roadmap](docs/ROADMAP.md).

### Times

MT5 timestamps are the **broker server's wall clock**, encoded as if they were
UTC (as in Python). `mt5.ServerTime(sec)` and `mt5.ServerTimeMsc(ms)` decode
them. When you pass a `time.Time`, its wall-clock reading is sent as-is, in
whatever zone it carries. See [docs/protocol.md](docs/protocol.md#time).

### Python mapping

| Python `MetaTrader5` | gomql5 |
|---|---|
| `initialize()` / `login()` | the EA connects to `Server.Accept`; login is set in the terminal or container env |
| `terminal_info()`, `account_info()` | `TerminalInfo`, `AccountInfo` |
| `symbols_total/get`, `symbol_info`, `symbol_info_tick`, `symbol_select` | same names in CamelCase (`SymbolsGet` returns names only) |
| `copy_rates_from_pos`, `copy_rates_range`, `copy_ticks_range` | `CopyRatesFromPos`, `CopyRatesRange`, `CopyTicksRange` |
| `orders_get`, `positions_get`, `history_orders_get`, `history_deals_get` | same names, with a `Filter{Symbol, Ticket}` |
| `order_check`, `order_send` | `OrderCheck`, `OrderSend` |
| (none) | `SubscribeTicks` + `Ticks()` channel |
| `mt5.TIMEFRAME_H1`, `mt5.TRADE_RETCODE_DONE`, … | `mt5.TimeframeH1`, `mt5.TradeRetcodeDone`, … (generated from the Python package) |

Not yet ported:

* `copy_rates_from`, `copy_ticks_from`
* `order_calc_margin`, `order_calc_profit`
* `market_book_*`
* `orders_total`, `positions_total`, `history_*_total`

See [docs/ROADMAP.md](docs/ROADMAP.md).

### Testing your own code without a terminal

`mt5/mt5test.FakeEA` speaks the EA side of the protocol. Give it handlers,
dial your server, and push events:

```go
srv, _ := mt5.Listen("127.0.0.1:0", mt5.Config{Token: "t"})
ea := mt5test.New("t")
ea.Handlers["symbol_info_tick"] = func(p map[string]any) (any, *protocol.Error) {
    if p["symbol"] != "XAUUSD" {
        return nil, &protocol.Error{Code: protocol.ErrCodeNotFound, Message: "not found"}
    }
    return json.RawMessage(`{"bid":4001.1,"ask":4001.4,"time_msc":1762268400123}`), nil
}
ea.Handlers["slow"] = func(map[string]any) (any, *protocol.Error) { return nil, mt5test.NoReply } // test timeouts
ea.Dial(srv.Addr().String())
term, _ := srv.Accept(ctx)

ea.SendEvent("tick", map[string]any{"symbol": "XAUUSD", "bid": 4001.2, "time_msc": 1}) // push a tick
ea.SendRaw([]byte("not json"))   // malformed frame: the terminal must close
reqs := ea.Requests()            // everything your code sent, as flat maps
ea.Close()                       // simulate a disconnect
```

## goldrec: gold positioning recorder

[`apps/goldrec`](apps/goldrec) records **Myfxbook XAUUSD aggregate
positioning** (long/short percentages, lots, position counts, average entry
prices) and, as a separate series, **broker gold ticks** from the EA. It
writes append-only JSON Lines with a content-addressed archive of the raw
responses. It does not trade and contains no order calls. The full
documentation, record formats, limitations and decision register are in
[docs/goldrec.md](docs/goldrec.md).

```bash
make build
```

No vendor access needed (labelled synthetic replay plus broker ticks from an
EA over NATS at `nats://127.0.0.1:4222`, the default transport):

```bash
NATS_GO_PASS=… bin/goldrec -source replay -interval 15s
```

Paid API pilot, 60 s:

```bash
MYFXBOOK_EMAIL=… MYFXBOOK_PASSWORD=… NATS_GO_PASS=… bin/goldrec -source api -entitlement paid -interval 60s -budget 2880 -broker-symbol XAUUSD
```

Direct link, opt-in: the EA dials goldrec on `:7788` and presents
`GOBRIDGE_TOKEN`. The container must run with `GOBRIDGE_TRANSPORT=direct`
(see [docs/goldrec.md](docs/goldrec.md) §1):

```bash
GOBRIDGE_TOKEN=… bin/goldrec -transport direct -listen :7788 -source replay -interval 15s
```

One authenticated probe (login and one outlook request, then exit):

```bash
MYFXBOOK_EMAIL=… MYFXBOOK_PASSWORD=… bin/goldrec -source api -once -out goldrec-probe
```

Then inspect what was recorded:

```bash
jq -c '{t:.collected_at, L:.supplied.longPercentage, S:.supplied.shortPercentage, lots:[.supplied.longVolume,.supplied.shortVolume], q:.quality}' goldrec-data/sentiment.jsonl
```

```bash
jq -c '{t:.received_at, bid, ask, live:.trade_server_connected}' goldrec-data/prices.jsonl | tail
```

```bash
cat goldrec-data/status.json
```

What it guarantees:

* **Vendor values are kept verbatim.** `"836.10"` stays `"836.10"`. Derived
  shares are computed separately and named as ours.
* **Problems are flagged, never silently fixed.** Missing, null and invalid
  fields are flagged, and those records go to `quarantine.jsonl` instead of
  being zero-filled.
* **Repeats are recorded.** Every successful poll is an observation, even
  when nothing changed, and is marked `same_as_previous`.
* **No invented times.** The API gives no observation time, so
  `provider_time` is `null`.
* **The request budget survives restarts.** It is persisted and fsynced
  before each request.
* **Re-login is throttled**, so a rejected session can't cause a login loop.
* **Secrets do not reach the archive.** The request URL and the session log
  are redacted before a line is written, and the bundle is scanned for
  leftovers before it is sealed (every gate run reports `secrets in
  bundle: none found`).
* **Cached quotes can't pass as live.** Every price line carries
  `trade_server_connected`.

The parsing layer is usable on its own:

```go
resp, err := myfxbook.Parse(body)              // vendor app errors: resp.Error, resp.Message
n := myfxbook.Normalize(resp.Find("XAUUSD")[0])
fmt.Println(*n.Supplied.LongVolume)            // "836.10"
fmt.Println(*n.Derived.LongVolumeShare)        // 0.62…
fmt.Println(n.Quality, n.Quarantined)          // [total_mismatch] false
```

## Make targets and verification sessions

```bash
make help
```

| target | what it does |
|---|---|
| `make test` | `go vet` + `go test -race` (fast, no log) |
| `make build` | `bin/basic`, `bin/goldrec` |
| `make goldrec` | run the recorder locally (`ARGS=…` to override) |
| `make check` | env + vet + race tests, logged |
| `make fuzz` | every fuzz target for `FUZZTIME` (default 20s) |
| `make image` | build `gomql5/mt5:local` |
| `make probe` | network probes + one Myfxbook API round (if credentials are set) |
| `make e2e` | bridge smoke test against the real terminal, over `nats-ws` (the default) and then `direct` |
| `make fakenats-ea` | the compiled EA against a scripted fake NATS server, default scenarios (`ONLY=…`, `MQL5=…`, `E2E_IMAGE=…`). Scenarios `w`, `n` and `v` need flags this target does not pass: use `scripts/fakenats-ea.sh` (`docs/TESTING.md` §3a) |
| `make e2e-goldrec` | recorder pipeline against the real terminal, with a restart, over `nats-ws` and then `direct` (no account needed) |
| `make e2e-live` | recorder with your broker account, over `nats-ws` and then `direct` (a failure stops before the next): passes only when the account (login and server, from the `account` event), the trade-server connection, the window title and fresh ticks all hold (rules L1 to L7 in `docs/TESTING.md`), **within 1 minute** of the terminal starting (`LIVE_BUDGET`). A named run never skips |
| `make session` | **everything above, in order, into one log** |
| `make session-live` | env, image, probes, e2e-live, e2e-live-nats (account-focused) |
| `make e2e-live-nats` | the NATS transports (`nats-ws,nats-tcp`) with your broker account: the EA on the login's node, a live tick within `LIVE_BUDGET` seconds per transport (`scripts/e2e.sh --account`). Part of `make session`, which skips it without `MT5_*` |
| `make clean`, `make clean-docker` | local outputs; leftover containers and Docker build cache |

### Running a session and handing it back

1. Put credentials in `.env` (git-ignored), or export them. Use the
   account's **read-only (investor) password**: quotes are all that is
   needed, and it can't trade.

   ```
   MT5_LOGIN=<login>
   MT5_PASSWORD=<investor password>
   MT5_SERVER=Broker-Demo
   MT5_SERVERS_DAT=/path/to/servers.dat   # needed when MT5_SERVER is a name
   MYFXBOOK_EMAIL=…        # optional: enables the API probe
   MYFXBOOK_PASSWORD=…
   ```

   The login is config-only: the terminal reads `MT5_LOGIN`, `MT5_PASSWORD`
   and `MT5_SERVER` from its start-up config, and nothing clicks through the
   UI. `MT5_SERVER` has to be one of:

   * **a server name listed in the terminal's `config/servers.dat`.** The
     stock terminal lists only MetaQuotes servers, so a broker name such as
     `FTMO-Demo` falls back to MetaQuotes-Demo ("Invalid account"). Copy
     `servers.dat` from a desktop MT5 that has logged in to the broker once
     (*File → Open Data Folder*, then `config/servers.dat`) and point
     `MT5_SERVERS_DAT` at it.
   * **`address:port`** of the trade server. No `servers.dat` is needed.

   The session keeps the terminal's own copy of `servers.dat` in
   `mt5-state/` (git-ignored). After one successful login, later sessions log
   in from the config alone, even without `MT5_SERVERS_DAT`. If the journal
   shows the fallback to MetaQuotes-Demo, or `authorization on <MT5_SERVER>
   failed`, the live check stops at once and says which of these to fix.

   The live check has a **1-minute budget** (`LIVE_BUDGET=60`): from the
   terminal container's start to the first live tick, once at the start and
   again after the restart. A slower login fails, naming the elapsed time
   and the phase it reached (container started, EA connected, trade server
   connected, first live tick). The phase timings are printed and saved in
   `e2e-live/timings.txt`, e.g. `start: ea_connected=11s trade_server=18s
   first_live_tick=24s (budget 60s)`.

2. Run it. The build takes about 7 GB of disk and network access to
   MetaQuotes.

   ```bash
   make session
   ```

   The live check uses `BTCUSD` by default (`BROKER_SYMBOL`). Crypto trades
   24/7, so the check can't land on a closed market. Pass
   `BROKER_SYMBOL=XAUUSD` for gold during its trading hours.

3. Send back `session-out/<timestamp>.tar.gz`, or just `session.log`.

   * `session.log` has every step's command, output, duration and
     PASS/FAIL/SKIP, then a summary.
   * The bundle adds each step's evidence: terminal journal, compile log,
     screenshots, the recorder's data files, and any fuzz crashers.
   * Secret values are replaced by `[REDACTED]`, and the bundle is scanned
     for leftovers before it is archived.

Behind a TLS-intercepting proxy or Docker Hub rate limits, set
`E2E_CA_CERT`, `HTTPS_PROXY`, `BASE_IMAGE=mirror.gcr.io/library/debian:trixie-slim`
and `GO_IMAGE=mirror.gcr.io/library/golang:1.27-bookworm`.

## Testing

The method is described in [docs/TESTING.md](docs/TESTING.md). Each check is
shown able to fail: inject the bug, watch the test go red, revert.

| layer | where | covers |
|---|---|---|
| Unit + mock | `protocol/`, `mt5/` (`FakeEA`), `apps/goldrec/…` (`httptest` fake vendor) | framing, request flattening, ID multiplexing, timeouts, heartbeat, back-pressure, decoding; **the wire contract of every typed wrapper** (`TestWireContract`: method name + exact params); vendor statuses, session/re-login, budget, redaction; recorder labelling, quarantine, reconnect |
| Runnable examples | `mt5/example_test.go`, `apps/goldrec/myfxbook/example_test.go` | the README's usage, executed with checked output |
| Fuzz | `FuzzReadFrame`, `FuzzRequestFlat` (`protocol`); `FuzzTickRateDecode`, `FuzzServerFrames` (`mt5`); `FuzzParseNormalize`, `FuzzLedgerFile` (`myfxbook`) | no panics or hangs on hostile input, plus invariants: frames within limits round-trip, requests stay flat, supplied values are never invented |
| Shell | `docker/mt5/test/*_test.sh` | container helpers (`/proc` parsing, name resolution, UI lock); the compose files and their `:?` guards (`compose_test.sh`, through `docker compose config`) |
| NATS | `mt5/natsbridge/`, `mt5/mt5test/` (`WireEA`: the EA's bytes without nats.go, against the real server config), `tools/fakenats/` | per-node users and subjects, hello/bye/discover, heartbeat timeouts, server shutdown; the EA's client against scripted faults (`make fakenats-ea`) |
| End to end | `scripts/e2e.sh`, `scripts/goldrec-e2e.sh` | the real terminal under Wine: compile, allow-list, connect, ticks, reconnect |

Run them:

```bash
go test -race ./...
```

```bash
go test -run '^$' -fuzz '^FuzzParseNormalize$' -fuzztime 60s ./apps/goldrec/myfxbook
```

```bash
make session
```

When a fuzz target fails, Go saves the input under
`<pkg>/testdata/fuzz/<Target>/`. Commit it: plain `go test` then replays it as
a regression test.

To look inside a running terminal (screenshots, journal, Experts log, the
allowed-URL list):

```bash
scripts/mt5ctl.sh status
```

```bash
scripts/mt5ctl.sh goto experts-log
```

```bash
scripts/mt5ctl.sh goto journal
```

## Without Docker

1. Copy `mql5/Experts/GoBridge/` and `mql5/Include/GoBridge/` into your
   terminal's `MQL5` folder and compile `GoBridge.mq5` in MetaEditor.
2. Add your NATS server's host (or, for the direct link, your Go host) under
   Tools → Options → Expert Advisors → *Allow WebRequest for listed URL*, and
   enable Algo Trading. Use an **IP address** or `localhost`: the terminal
   silently rejects single-label names like `app`.
3. Attach GoBridge to any chart. NATS is the default (`InpTransport=nats`): set
   `InpNatsHost`, `InpNatsWsPort`/`InpNatsPort`, `InpNatsPass` (and `InpNode`
   if needed). For the direct link set `InpTransport=direct`, `InpHost`,
   `InpPort` and `InpToken`.

## Layout

```
protocol/              framing + message types (Go)
mt5/                   Server, Terminal, typed API, generated constants, examples
mt5/mt5test/           fake EA (mock) for tests
mql5/                  GoBridge EA + JSON helper (MQL5)
apps/goldrec/          Myfxbook positioning + gold tick recorder (myfxbook/, record/)
docker/mt5/            Wine + MT5 image, entrypoint, lib.sh (UI helpers), shell tests
docker/nats/            nats-server config for docker-compose.yml (nats.conf, users.conf)
scripts/               e2e.sh, goldrec-e2e.sh, session.sh (full verification log), mt5ctl.sh
examples/basic/        demo app (also the compose "app" service)
examples/symbols/      list symbols and quote age (find a 24/7 symbol)
examples/sub/          subscribe and print ticks as JSON lines
examples/unsub/        unsubscribe and prove that the stream stops
examples/stats/        one snapshot: hello, terminal, account, capabilities
examples/tui/          full-screen board (bubbletea), keys for sub/unsub
tools/genconst/        regenerates mt5/constants_gen.go from the Python package
tools/natsusers/       writes the NATS users file for a set of nodes (docker/nats/users.conf)
tools/fakenats/        fake NATS server for the EA's client tests (make fakenats-ea)
docs/                  protocol, Docker/Linux notes, testing playbook, goldrec, roadmap
Makefile               build, test, fuzz, image, e2e, session targets
```

## License

MIT. The constant values in `mt5/constants_gen.go` are generated from the
MIT-licensed `MetaTrader5` package (© MetaQuotes Ltd.). MetaTrader is a
trademark of MetaQuotes Ltd.; this project isn't affiliated with them.
