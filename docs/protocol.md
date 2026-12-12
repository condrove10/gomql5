# gomql5 bridge protocol, version 1

The protocol between a Go application (`mt5.Server`) and the GoBridge EA
(`mql5/Experts/GoBridge/GoBridge.mq5`).

## Transport

The EA has two transports. NATS (`InpTransport=nats`, the default of the EA,
the image and the Go examples) is described in [NATS transport](#nats-transport);
the direct TCP link (`InpTransport=direct`, opt-in) is described here. The
JSON objects are the same on both.

* TCP. **The EA connects to Go.** MQL5's `Socket*` functions can only connect
  (`SocketCreate`/`SocketConnect`); there is no listen or accept.
* The terminal only allows connections to hosts in *Tools → Options → Expert
  Advisors → Allow WebRequest for listed URL*. A program cannot add hosts to
  that list itself.
* TLS (planned): the Go side wraps its listener with `tls.NewListener` and the
  EA calls `SocketTlsHandshake` after connecting. The framing doesn't change.

## Framing

```
+----------------+-------------------------------+
| uint32 BE  N   | N bytes UTF-8 JSON (1 object) |
+----------------+-------------------------------+
```

* `N` must be between 1 and 32 MiB (`protocol.DefaultMaxFrame`, `MAX_FRAME`
  in the EA). Either side drops the connection on a bad length.
* The EA does not send a response over `MAX_FRAME`. It answers the call with
  an error response instead, code `-1` and message `response too large: <n>
  bytes` (`n` = the response's size), and keeps the connection, so the call
  fails at once.
* A stream that ends inside a frame is an error (`io.ErrUnexpectedEOF`), not
  a clean disconnect.

## Handshake

The EA's first frame is:

```json
{"type":"hello","proto":1,"token":"…","ea_version":"0.1.0",
 "build":5000,"login":12345678,"server":"Broker-Demo","company":"Broker Ltd"}
```

Go checks `proto == 1` and compares `token` in constant time. If either check
fails, Go closes the connection without replying. There is no ack: once the
hello is accepted, Go simply starts sending requests. The EA retries the
connection every `InpReconnectMs`.

## Requests (Go → EA)

A request is a **flat** JSON object: `id` (uint64, unique per connection),
`method` (string), and the parameters as scalar siblings. The EA's parser
(`CFlatJson`) rejects nested objects and arrays, and the Go encoder refuses
to produce them.

```json
{"id":7,"method":"copy_rates_range","symbol":"EURUSD","timeframe":16385,"from":1767225600,"to":1767312000}
```

## Responses (EA → Go)

```json
{"type":"res","id":7,"ok":true,"result":<any JSON>}
{"type":"res","id":7,"ok":false,"error":{"code":-4,"message":"symbol 'XYZ' not found"}}
```

Error codes:

* **Negative codes** come from the bridge itself. They reuse the Python
  package's `RES_E_*` values where the meaning is the same:
  * `-1`: failure
  * `-2`: invalid params
  * `-4`: not found
  * `-7`: unknown method
* **Positive codes** are MQL5 `GetLastError()` values.

A trade the server rejects is **not** an error. `order_send` returns
`ok:true` with the trade server's `retcode`, as Python does.

## Events (EA → Go, unsolicited)

```json
{"type":"event","event":"tick","data":{"symbol":"EURUSD","time":…,"bid":…,"ask":…,"last":…,"volume":…,"time_msc":…,"flags":6,"volume_real":…}}
```

The EA polls `SymbolInfoTick` for every subscribed symbol on each timer tick
(`InpTimerMs`, default 10 ms) and in `OnTick`. It sends an event when
`time_msc` changes. The EA sends only the latest quote per poll, so ticks
between polls and during a disconnect are not delivered and nothing counts
them; `DroppedTicks` counts only Go-side overflow. A consumer that needs every
tick should use `CopyTicksRange` from the last stored `time_msc` as the
record, on reconnect and periodically. Subscriptions are cleared on
disconnect and, over NATS, on every `gomql5.discover` (a Go process
starting), so **Go must re-subscribe after a reconnect, and after `Accept`**.

## Time

All `time*` fields and parameters are MT5 datetimes: seconds (or ms for
`*_msc`) in the **broker's server time zone**, encoded as if they were UTC.
This matches the Python package. `mt5.ServerTime` decodes them. When Go
sends a `time.Time`, it sends that time's wall-clock reading in whatever
zone it carries.

## NATS transport

Instead of dialling Go, the EA connects to a NATS server
(`InpTransport=nats`, its default; an empty `InpTransport` means the same). Go connects to the same server with `nats.go`
(package `mt5/natsbridge`). The JSON objects are the same as above; only the
framing and the routing change.

* **Connection.** The EA tries `ws://<InpNatsHost>:<InpNatsWsPort>` first (a
  RFC 6455 client: masked binary frames, no compression) and falls back to
  `nats://<InpNatsHost>:<InpNatsPort>` (plain TCP) when the WebSocket
  handshake fails. Both carry the NATS client protocol (`INFO`, `CONNECT`,
  `PING`/`PONG`, `SUB`, `PUB`, `MSG`, `+OK`, `-ERR`). The NATS host must be on
  the terminal's allow-list, like the Go host in direct mode.
* **Auth.** NATS users replace the bridge token: the EA sends `user`/`pass`
  in `CONNECT`. The server has one user per node, limited to that node's
  subjects, so a terminal cannot act for another node (nats-server 2.15.3
  applies permission templates only to JWT users, so the users are listed
  in the config, not templated):
  * EA user `ea-<node>`: publish `gomql5.hello.<node>`, `gomql5.bye.<node>`,
    `gomql5.<node>.evt.>`; subscribe `gomql5.<node>.rpc`, `gomql5.discover`;
    one reply per request (`allow_responses`).
  * Go user `go`: publish `gomql5.*.rpc`, `gomql5.discover`; subscribe
    `gomql5.hello.*`, `gomql5.bye.*`, `gomql5.*.evt.>`, `_INBOX.>`.

  With `InpNatsUser` empty and `InpNatsPass` set, the EA logs in as
  `ea-<node>`, so a node id that follows the login changes the user with it.
  `docker/nats/nats.conf` includes `users.conf`: the shipped one has node
  `default`; `tools/natsusers` writes one for other nodes
  (`NATS_EA_NODES`). It holds no password: user `ea-<node>` reads its
  password from `NATS_EA_PASS_<node>` (`-` written as `_`), `go` from
  `NATS_GO_PASS`. Because the server checks only the subject, Go drops (and
  logs) a hello or bye whose `node` differs from the subject's last token.
* **Node.** Each terminal has a node id, `InpNode`, or the account login
  when it is empty and the terminal is logged in, else `default`. It must be
  one subject token: letters, digits, `-` and `_`. `hello` and `bye` are
  reserved (`natsbridge.ReservedNodes`): node `hello`'s rpc subject
  `gomql5.hello.rpc` is node `rpc`'s hello subject, so with both, EA `rpc`
  could publish a request there with a reply subject it reads, and node
  `hello`'s EA would run and answer it (`bye` likewise). The EA refuses a
  reserved `InpNode` at init, `tools/natsusers` refuses to write a user for
  one, and Go drops a hello that names one.
* **Payload size.** One message holds one JSON object. nats-server's default
  `max_payload` is 1 MB; the bundled config raises it to 32 MiB to match
  `MAX_FRAME`. Over `max_payload`, the publishing client refuses the
  message before it reaches the server: a request fails at once on the Go
  side (`nats.ErrMaxPayload`); an event is dropped by the EA and logged; a
  response is replaced by an error response with code `-1` and message
  `response too large: …`, so the call fails at once. Direct mode does the
  same over `MAX_FRAME` (see Framing), with the message `response too large:
  <n> bytes`.

| Subject | Direction | Payload |
|---|---|---|
| `gomql5.hello.<node>` | EA → Go | The `hello` object without `token`, plus `node` (the subject's node), `session` (a new random value per EA connection), `transport` (`nats-ws` or `nats-tcp`) and `heartbeat_ms` (integer, the EA's `InpHeartbeatMs`), in that order. Sent on connect, every `InpHeartbeatMs` (default 2000) and in reply to `gomql5.discover` |
| `gomql5.discover` | Go → EA | `{}`. One subject for every node: every EA connected to the NATS server first clears its tick subscriptions, then answers by publishing its hello at once, so a restarted Go side finds running terminals with no subscriptions left from before. The EA serves `discover` and `rpc` messages in the order they arrive, so a request sent after a discover on the same connection is served after its clear |
| `gomql5.<node>.rpc` | Go → EA | A request object, sent as a NATS request (with a reply subject) |
| reply subject | EA → Go | The response object |
| `gomql5.<node>.evt.<event>` | EA → Go | An event object, e.g. `gomql5.12345678.evt.tick` |
| `gomql5.bye.<node>` | EA → Go | `{"node":…,"session":…}` (the subject's node) on a clean EA shutdown |

Lifecycle, as seen from Go:

* A hello with a new `(node, session)` pair is a new `*mt5.Terminal`
  (`natsbridge.Server.Accept`). A new session for a known node closes the old
  terminal with `ErrClosed` first, as a reconnect does in direct mode, and
  subscriptions must be renewed the same way.
* A terminal whose heartbeats stop for its heartbeat timeout, or that sends
  `bye`, is closed with `ErrClosed`. The timeout is fixed by the session's
  first hello: `natsbridge.Config.HeartbeatTimeout` when it is set (negative
  disables it), else 3 × `heartbeat_ms` (2000 → 6 s), else
  `DefaultHeartbeatTimeout` (6 s). A `heartbeat_ms` outside
  [100, 600000] (`MinHeartbeatMs`, `MaxHeartbeatMs`; the EA refuses both ends
  at init: an `InpHeartbeatMs` below 100 or above 600000, so a GoBridge.mq5
  hello is always in range) falls back to the 6 s default with a logged
  warning, `0` included; a hello without the key (an EA older than
  `heartbeat_ms`) or with `null` gets the default silently. A
  `heartbeat_ms` that is not a JSON integer makes the hello undecodable,
  and it is dropped like any malformed hello.
* A Go-side ping that fails (`Config.PingInterval`, default 15 s; the ping's
  deadline passes or the NATS request fails) closes the terminal with an error
  that matches `ErrClosed` under `errors.Is`. The ping's own error is wrapped
  under it, so an outage longer than `PingInterval` closes the terminal the
  same way as the EA going quiet.
* A request with no subscriber (NATS "no responders") fails at once with
  `ErrClosed`. Request ids stay unique per Go client.
* When the Go client's own NATS connection closes for good (the caller
  closes it, or its reconnect attempts run out), the `natsbridge.Server`
  shuts down: every terminal it created closes with `ErrClosed`, and
  `Accept` returns an error matching both `ErrServerClosed` and
  `nats.ErrConnectionClosed`. `Server.Close` alone returns plain
  `ErrServerClosed` from `Accept` and leaves the connection open.
* Tick subscriptions belong to the EA, not to a Go client, and one Go
  process controls them. Every Go client of a node shares the one set, and
  an empty `unsubscribe_ticks` clears it for all of them. A `discover` (a
  Go process starting: `natsbridge.NewServer` sends it) clears the set
  before the EA answers with its hello, so subscriptions do not outlive the
  process that made them: a restarted Go side finds the same session
  through `discover`, with no subscriptions, and **must (re)subscribe after
  `Accept`**. A second Go process that starts clears the first one's
  subscriptions the same way, on **every** node, not only on the nodes it
  uses (the subject carries no node); the first one is not told, so run
  one Go process per NATS server. Only the `go` user may publish
  `discover`, and it may already send `unsubscribe_ticks` to every node.
  Events reach every Go client subscribed to the node. An EA reconnect or
  node change also clears the subscriptions. (`tools/e2eprobe` checks
  `clients` and `restart` pin this. They accept the second or restarted Go
  client's Terminal only within 1s of a discover sent right after a
  heartbeat hello, so they check the discover reply, not the next
  heartbeat.)
* With `InpNode` empty, the node id follows the login while the EA runs. When
  a login appears, changes or goes away, the EA sends `bye` for the old
  `(node, session)` and reconnects as the new node with a new session (check
  `node`).

## Methods

| method | params | result |
|---|---|---|
| `ping` | – | `{"time": TimeTradeServer()}` |
| `terminal_info` | – | object (see `mt5.TerminalInfo`) |
| `account_info` | – | object (`mt5.AccountInfo`) |
| `symbols_total` | `selected` bool | `{"total": n}` |
| `symbols_get` | `group` string (`"*USD*,!EUR*"`), `selected` bool | `["EURUSD", …]` |
| `symbol_info` | `symbol` | object (`mt5.SymbolInfo`) |
| `symbol_info_tick` | `symbol` | tick object |
| `symbol_select` | `symbol`, `enable` bool | `true` |
| `copy_rates_from_pos` | `symbol`, `timeframe`, `start`, `count` | `[[time,open,high,low,close,tick_volume,spread,real_volume], …]` oldest first |
| `copy_rates_range` | `symbol`, `timeframe`, `from`, `to` | same |
| `copy_ticks_range` | `symbol`, `from_msc`, `to_msc`, `flags` | `[[time,bid,ask,last,volume,time_msc,flags,volume_real], …]` |
| `orders_get` | `symbol`, `ticket` (0 = any) | `[order, …]` |
| `positions_get` | `symbol`, `ticket` | `[position, …]` |
| `history_orders_get` | `from`, `to` (0 = now+1 day), `symbol`, `ticket` (a ticket ignores the dates) | `[order, …]` |
| `history_deals_get` | same | `[deal, …]` |
| `order_check` | MqlTradeRequest fields: `action`, `magic`, `order`, `symbol`, `volume`, `price`, `stoplimit`, `sl`, `tp`, `deviation`, `type`, `type_filling`, `type_time`, `expiration`, `comment`, `position`, `position_by` | MqlTradeCheckResult object |
| `order_send` | same as `order_check` (if a `TRADE_ACTION_DEAL` has `price` 0, the EA fills in ask or bid) | MqlTradeResult object |
| `subscribe_ticks` | `symbol` | `true` |
| `unsubscribe_ticks` | `symbol` (empty = all) | `true` |

Bars and ticks are sent as arrays to keep responses small. A response holds at
most `InpMaxItems` rows (default 200000); for larger ranges the EA returns
`-2`, and you should split the range.

## Adding a method

1. EA: add a branch to `Dispatch()` and an `M_*` function in `GoBridge.mq5`.
2. Go: add a `Method*` constant and a typed wrapper in `mt5/api.go`.
   `Terminal.Call` works immediately, even before the wrapper exists.
3. Add a test in `mt5/mt5_test.go` using `mt5test.FakeEA`.
4. Document it in the table above. Bump `protocol.Version` only for
   incompatible changes.
