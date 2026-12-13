# ea

## Purpose
- `GoBridge.mq5` is the MT5-side Expert Advisor. `InpTransport` selects `direct` (dial Go `mt5.Server`, token hello) or `nats` (publish and subscribe on a NATS server).
- Direct frames are a 4-byte big-endian length plus UTF-8 JSON. NATS carries one JSON object per message; the subjects are `gomql5.*`.
- `Nats.mqh` is the NATS client (`CNatsClient`, WebSocket or TCP stream); it includes `Ws.mqh`, the RFC 6455 client. `Json.mqh` is the flat JSON parser and writer.
- The NATS path is a state machine in `NatsTimer`, which replaces the direct `OnTimer` body. Ticks are pushed from `PollTicks` in both modes.
- MQL5 compiles only in MetaEditor, inside the container. This map changes no MQL5, so it adds no compile claim.

## Flows

Start-up transport choice (`OnInit`):

```mermaid
flowchart TD
  A["OnInit trims and lowers InpTransport"] --> B{"nats?"}
  B -- yes --> C["NatsInit: node valid, not reserved"]
  C -- bad --> X["INIT_PARAMETERS_INCORRECT"]
  B -- no --> D{"direct or empty?"}
  D -- no --> X
  D -- yes --> E["InpToken must not be empty"]
  C --> F["EventSetMillisecondTimer InpTimerMs"]
  E --> F
  F --> G["INIT_SUCCEEDED"]
```

NATS state machine (`NatsTimer`, every timer tick):

```mermaid
flowchart TD
  B{"g_nats Active?"} -- no --> C{"reconnect delay elapsed?"}
  C -- yes --> E["NatsConnect: new session, Open"]
  E -- fail --> F["NatsLost: clear subs, retry later"]
  B -- yes --> G["g_nats.Pump"]
  G -- fail --> F
  G -- ok --> H{"TakeReady?"}
  H -- yes --> I["NatsOnReady: subscribe rpc and discover, PublishHello"]
  H -- no --> J["Next message loop"]
  I --> J
  J --> K{"sid equals rpc?"}
  K -- yes --> L["NatsRpc"]
  K -- no --> M["sid equals discover: NatsDiscover"]
  L --> N["hello due: PublishHello, or reconnect on node change"]
  M --> N
  N --> O["PollTicks while Ready"]
```

Client stack (`CNatsClient.Open`):

```mermaid
flowchart LR
  A["CNatsClient.Open(host, ws, tcp, user, pass)"] --> B["CWsClient.Connect on InpNatsWsPort"]
  B -- "handshake ok" --> C["INFO, CONNECT, PING"]
  B -- "handshake fails" --> D["CTcpStream on InpNatsPort"]
  D --> C
  C --> E["PONG: Ready"]
  E --> F["Publish and Subscribe frames"]
  F --> G["Pump parses MSG, PING, -ERR"]
```

Request and reply (`NatsRpc`):

```mermaid
flowchart TD
  A["Pump delivers MSG on the rpc sid"] --> B["NatsRpc(reply, data)"]
  B --> C["Respond: parse and Dispatch"]
  C --> D{"reply subject set?"}
  D -- yes --> E["Publish response to reply"]
  E --> F{"refused for max_payload?"}
  F -- yes --> G["Publish ErrorJson -1 response too large"]
  F -- no --> H["response delivered"]
```

Shutdown (`OnDeinit`):

```mermaid
flowchart TD
  A["OnDeinit: EventKillTimer"] --> B{"g_nats_mode?"}
  B -- yes --> C["NatsShutdown"]
  C --> D{"Ready and bye sent and flushed?"}
  D -- no --> E["ByeOnFreshConnection, 1500 ms budget"]
  D -- yes --> F["g_nats.Close graceful"]
  E --> F
  B -- no --> G["Disconnect deinit"]
```

## Key symbols

| Symbol | Kind | Path | Grep anchor | Role |
|---|---|---|---|---|
| InpTransport | input | mql5/Experts/GoBridge/GoBridge.mq5 | `input string InpTransport   = "nats";` | `direct` or `nats`; anything else refuses init |
| InpNode | input | mql5/Experts/GoBridge/GoBridge.mq5 | `input string InpNode` | Node id; empty uses the account login, else `default` |
| InpHeartbeatMs | input | mql5/Experts/GoBridge/GoBridge.mq5 | `input int    InpHeartbeatMs = 2000;` | Hello period sent as `heartbeat_ms` (NATS) |
| OnInit | function | mql5/Experts/GoBridge/GoBridge.mq5 | `int OnInit()` | Chooses the transport and sets the millisecond timer |
| OnTimer | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void OnTimer()` | Hands off to NatsTimer in NATS mode; direct: connect, Pump, PollTicks |
| OnDeinit | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void OnDeinit(const int reason)` | Stops the timer; NATS sends bye, direct disconnects |
| NatsInit | function | mql5/Experts/GoBridge/GoBridge.mq5 | `bool NatsInit()` | Validates InpNode and rejects reserved names |
| NatsTimer | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void NatsTimer()` | NATS state machine: connect, Pump, requests, hello, ticks |
| NatsConnect | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void NatsConnect()` | New session, resets subscriptions, opens the client |
| NatsLost | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void NatsLost()` | Logs once, clears subscriptions, schedules a retry |
| NatsOnReady | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void NatsOnReady()` | Subscribes the rpc and discover subjects, then PublishHello |
| NatsDiscover | function | mql5/Experts/GoBridge/GoBridge.mq5 | `// gomql5.discover: a Go process started.` | Clears tick subscriptions and answers with a hello |
| PublishHello | function | mql5/Experts/GoBridge/GoBridge.mq5 | `g_nats.Publish(SUBJ_HELLO+"."+g_node,"",w.Text());` | Publishes the hello on gomql5.hello.node |
| NatsRpc | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void NatsRpc(const string reply,const string data)` | Answers one request on its reply subject; error reply when too large |
| NatsEvent | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void NatsEvent(const string event,const string json)` | Publishes gomql5.node.evt.event |
| NatsShutdown | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void NatsShutdown()` | Sends bye, flushes, closes the client |
| ByeOnFreshConnection | function | mql5/Experts/GoBridge/GoBridge.mq5 | `bool ByeOnFreshConnection(const uint budget_ms)` | Sends bye on a new connection when the bye on the session connection was not sent or flushed |
| Dispatch | function | mql5/Experts/GoBridge/GoBridge.mq5 | `bool Dispatch(const string m` | Method-name switch to the M_* handlers (both transports) |
| PollTicks | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void PollTicks()` | Emits a tick event when time_msc changes |
| M_Subscribe | function | mql5/Experts/GoBridge/GoBridge.mq5 | `bool M_Subscribe(CFlatJson &p` | SymbolSelect, then adds the symbol to g_subs |
| SendFrame | function | mql5/Experts/GoBridge/GoBridge.mq5 | `bool SendFrame(const string json)` | Direct: length-prefixed frame, loops on partial sends |
| HandleMessage | function | mql5/Experts/GoBridge/GoBridge.mq5 | `void HandleMessage(const string msg)` | Direct: parses the request, runs Dispatch, sends res or error |
| ResolveNode | function | mql5/Experts/GoBridge/GoBridge.mq5 | `string ResolveNode()` | InpNode, else account login, else `default` |
| NatsUser | function | mql5/Experts/GoBridge/GoBridge.mq5 | `string NatsUser()` | InpNatsUser, or `ea-<node>` when InpNatsPass is set |
| CNatsClient | class | mql5/Include/GoBridge/Nats.mqh | `class CNatsClient` | NATS protocol client: Open, Pump, Subscribe, Publish, Flush, Close |
| CNatsClient.Open | method | mql5/Include/GoBridge/Nats.mqh | `Open(const string host,const uint ws_port,const uint tcp_port` | WebSocket first, TCP fallback, then CONNECT |
| CNatsClient.Publish | method | mql5/Include/GoBridge/Nats.mqh | `Publish(const string subject,const string reply,const string payload)` | PUB with optional reply subject |
| CNatsClient.Subscribe | method | mql5/Include/GoBridge/Nats.mqh | `Subscribe(const string subject)` | SUB with a new sid |
| CWsClient | class | mql5/Include/GoBridge/Ws.mqh | `class CWsClient` | RFC 6455 client: handshake, masked binary frames, ping, pong, close |
| CWsClient.Connect | method | mql5/Include/GoBridge/Ws.mqh | `Connect(const string host,const uint port,const string path,const uint timeout_ms)` | Opens the socket and runs the upgrade |
| CWsStream | class | mql5/Include/GoBridge/Nats.mqh | `class CWsStream : public CByteStream` | Byte stream over CWsClient |
| CTcpStream | class | mql5/Include/GoBridge/Nats.mqh | `class CTcpStream : public CByteStream` | Byte stream over a plain socket (nats:// fallback) |
| SUBJ_HELLO | macro | mql5/Experts/GoBridge/GoBridge.mq5 | `#define SUBJ_HELLO` | Subject prefix `gomql5.hello`, plus `.node` |
| PROTO_VERSION | macro | mql5/Experts/GoBridge/GoBridge.mq5 | `#define PROTO_VERSION 1` | Protocol version in the hello, mirrors protocol.Version |
| MAX_FRAME | macro | mql5/Experts/GoBridge/GoBridge.mq5 | `#define MAX_FRAME     33554432` | Direct-mode frame cap (32 MiB) |
| handshake | method | mt5/server.go | `func (s *Server) handshake(c net.Conn` | Go side of the direct hello check |
| onHello | method | mt5/natsbridge/natsbridge.go | `func (s *Server) onHello(m *nats.Msg) {` | Go side of the NATS hello check |

## Contract

| Endpoint or message | Server | Client | Payload |
|---|---|---|---|
| hello, direct (EA to Go, first frame) | `handshake` in mt5/server.go | `TryConnect` in GoBridge.mq5 | `type`, `proto`, `token`, `ea_version`, `build`, `login`, `server`, `company`; token is cleared server-side |
| hello, NATS `gomql5.hello.<node>` | `onHello` in mt5/natsbridge | `PublishHello` in GoBridge.mq5 | hello fields without token, plus `node`, `session`, `transport` (`nats-ws` or `nats-tcp`), `heartbeat_ms` |
| discover, NATS `gomql5.discover` | `Server.Discover` in mt5/natsbridge | `NatsDiscover`: clears subscriptions, then `PublishHello` | `{}` |
| rpc, NATS `gomql5.<node>.rpc` | `peer.RoundTrip` (NATS request) | `NatsRpc` runs `Respond` | request object; the reply subject is the answer's subject |
| reply, NATS reply subject | `peer.RoundTrip` receives it | `NatsRpc` publishes it | response object; too large gives `{"type":"res","id","ok":false,"error":{"code":-1,"message":"response too large: ..."}}` |
| evt, NATS `gomql5.<node>.evt.<kind>` | `peer.subscribeEvents` | `NatsEvent` from `PollTicks` | event object, `tick` kind in use |
| bye, NATS `gomql5.bye.<node>` | `onBye` in mt5/natsbridge | `NatsShutdown` and `ByeOnFreshConnection` | `{"node","session"}` |
| res and event, direct | `Terminal.readLoop` and `handleEvent` | `SendFrame`, `HandleMessage`, `PollTicks` | `{"type":"res",...}`, `{"type":"event","event":"tick",...}` |
| connect, NATS server | nats-server 2.15.3 (docker/nats) | `CNatsClient.SendConnect` | `CONNECT {"verbose":false,"pedantic":false,...}` with the EA user and pass |

Frame limits: EA `MAX_FRAME` is 33554432 bytes (direct). NATS `max_payload` is 32 MiB in docker/nats/nats.conf; a message over it is refused by the client before it is sent.

## Dependencies

| Direction | Area | Through |
|---|---|---|
| ea depends on protocol | protocol | Direct frame layout and type names; `PROTO_VERSION` mirrors `protocol.Version`; NATS subjects and hello fields in docs/protocol.md |
| ea depends on client | client | Method names in mt5/api.go; direct handshake in mt5/server.go; NATS admission and subjects in mt5/natsbridge |
| client depends on ea | client | Go consumes EA replies, events, hellos and byes on the same subjects and frames |
| ea depends on image | image | docker/mt5/entrypoint.sh copies mql5/ and compiles GoBridge.mq5; writes GoBridge.set (InpTransport, InpNats*, InpNode) |
| ea depends on nats server | image | docker/nats/nats.conf (ws port 8080, nats port 4222) and users.conf (`ea-<node>` permissions) |
| ea includes | ea | GoBridge.mq5 includes `GoBridge/Json.mqh` and `GoBridge/Nats.mqh`; Nats.mqh includes `GoBridge/Ws.mqh` |
