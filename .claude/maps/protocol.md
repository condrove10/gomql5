# protocol

## Purpose
- The bridge's wire contract, in two transports that carry the same JSON objects. Direct: each message is one frame, a 4-byte big-endian length then one UTF-8 JSON object, over TCP from the EA to `mt5.Server`.
- NATS: the same objects as NATS messages on `gomql5.*` subjects; the hello, bye and discover subjects are the session protocol, and per-node users limit who may publish where.
- Requests are flat objects of scalar params. Frames and NATS payloads are capped at 32 MiB (`DefaultMaxFrame`, `MAX_FRAME`, nats.conf `max_payload`).
- Versioning: `protocol.Version` and the EA's `PROTO_VERSION` are both 1; a hello with another value is dropped (NATS) or closed (direct).
- The authoritative text is docs/protocol.md; this map lists where each rule lives in code.

## Flows

Direct handshake (EA connects, Go validates the hello):

```mermaid
flowchart LR
  EA_Connect["EA TryConnect"] --> EA_Hello["EA sends hello frame"]
  EA_Hello --> GO_Read["handshake: ReadFrame"]
  GO_Read --> GO_Decode["json.Unmarshal into Hello"]
  GO_Decode --> CHK_Type{"type is hello"}
  CHK_Type -- no --> CLOSE["close, no reply"]
  CHK_Type -- yes --> CHK_Proto{"proto equals Version"}
  CHK_Proto -- no --> CLOSE
  CHK_Proto -- yes --> CHK_Token{"token matches, constant time"}
  CHK_Token -- no --> CLOSE
  CHK_Token -- yes --> OK["newTerminal, no ack sent"]
```

NATS hello admission (`Server.onHello`):

```mermaid
flowchart TD
  A["EA publishes gomql5.hello.node"] --> B["onHello: json.Unmarshal"]
  B --> C{"type hello, proto Version, session set"}
  C -- no --> X["dropped"]
  C -- yes --> D{"node valid, not reserved, equals subject token"}
  D -- no --> X
  D -- yes --> E{"bye already seen for this session?"}
  E -- yes --> X
  E -- no --> F{"same session as the open peer?"}
  F -- yes --> R["peer.beat re-arms the heartbeat timer"]
  F -- no --> G["newPeer: timeout from Config, else 3 x heartbeat_ms, else 6 s"]
  G --> H["old session closed with ErrClosed, subscribe evt, queue Terminal"]
```

Discover (a Go process starts):

```mermaid
flowchart LR
  A["natsbridge.NewServer"] --> B["Server.Discover: gomql5.discover"]
  B --> C["EA NatsDiscover clears tick subscriptions"]
  C --> D["EA hello at once"]
  D --> E["new session, caller subscribes after Accept"]
```

Request lifecycle (direct: Go call to EA response):

```mermaid
flowchart LR
  CALL["Terminal.Call"] --> MARSHAL["json.Marshal Request"]
  MARSHAL --> WRITE["protocol.WriteFrame"]
  WRITE --> PUMP["EA Pump reads length"]
  PUMP --> LENCHK{"length 1 to MAX_FRAME"}
  LENCHK -- no --> DROP["EA Disconnect"]
  LENCHK -- yes --> PARSE["CFlatJson Parse, Dispatch"]
  PARSE --> SEND["EA SendFrame res"]
  SEND --> READ["Go readLoop ReadFrame"]
  READ --> ENV["decode Envelope, pending channel by id"]
  ENV --> RET["Call returns result or Error"]
```

Module dependencies:

```mermaid
flowchart LR
  PROTO["protocol"]
  MT5["mt5 server, api, link"]
  NB["mt5/natsbridge"]
  MT5TEST["mt5/mt5test doubles"]
  EA["GoBridge.mq5"]
  GOLDREC["apps/goldrec tests"]
  TOOLS["tools/e2eprobe, natsusers"]
  PTESTS["protocol tests and fuzz"]
  MT5 --> PROTO
  NB --> PROTO
  MT5TEST --> PROTO
  GOLDREC --> MT5TEST
  TOOLS --> NB
  PTESTS --> PROTO
  EA -. "frames, subjects, constants" .-> PROTO
```

## Key symbols

| Symbol | Kind | Path | Grep anchor | Role |
|---|---|---|---|---|
| Version | constant | protocol/protocol.go | `const Version = 1` | Protocol version compared in the hello (both transports) |
| DefaultMaxFrame | constant | protocol/protocol.go | `const DefaultMaxFrame = 32 << 20` | Frame cap, 32 MiB |
| WriteFrame | function | protocol/protocol.go | `func WriteFrame(` | Writes one length-prefixed frame; rejects empty payloads |
| ReadFrame | function | protocol/protocol.go | `func ReadFrame(r io.Reader, maxSize int)` | Reads one frame; enforces the size cap and zero-length check |
| ErrFrameTooLarge | variable | protocol/protocol.go | `ErrFrameTooLarge = errors.New` | Sentinel for oversize frames |
| Hello | type | protocol/protocol.go | `// NATS transport only (docs/protocol.md "NATS transport")` | Fields of the EA hello; NATS adds node, session, transport, heartbeat_ms |
| HeartbeatMs | field | protocol/protocol.go | `json:"heartbeat_ms,omitempty"` | Hello heartbeat period; absent or 0 means not sent |
| Request | type | protocol/protocol.go | `type Request struct {` | Go-to-EA request with scalar params |
| Request.MarshalJSON | method | protocol/protocol.go | `func (r Request) MarshalJSON()` | Flattens params; rejects reserved names and non-scalar types |
| Envelope | type | protocol/protocol.go | `type Envelope struct {` | Union decoded from every EA-to-Go message |
| handshake | method | mt5/server.go | `func (s *Server) handshake(c net.Conn) (*Terminal, error) {` | Direct: reads hello; checks type, proto and token |
| Terminal.Call | method | mt5/server.go | `func (t *Terminal) Call(ctx context.Context, method string` | Marshals a Request, writes it, waits for the response |
| SubjectDiscover | constant | mt5/natsbridge/natsbridge.go | `SubjectDiscover = "gomql5.discover" // Go -> EA` | Go to EA: `{}` asks every EA to publish its hello |
| HelloWildcard | constant | mt5/natsbridge/natsbridge.go | `HelloWildcard = "gomql5.hello.*"` | Subject Go subscribes to for hellos |
| MinHeartbeatMs | constant | mt5/natsbridge/natsbridge.go | `MinHeartbeatMs = 100` | Lower bound of a usable heartbeat_ms |
| MaxHeartbeatMs | constant | mt5/natsbridge/natsbridge.go | `MaxHeartbeatMs = 600_000` | Upper bound of a usable heartbeat_ms (10 min) |
| ReservedNodes | function | mt5/natsbridge/natsbridge.go | `func ReservedNodes() []string` | Node names hello and bye, which would collide with subject names |
| validNode | function | mt5/natsbridge/natsbridge.go | `func validNode(node string) bool {` | One subject token: letters, digits, `-`, `_` |
| Server.onHello | method | mt5/natsbridge/natsbridge.go | `func (s *Server) onHello(m *nats.Msg) {` | NATS hello checks and session admission |
| Server.heartbeatTimeout | method | mt5/natsbridge/natsbridge.go | `func (s *Server) heartbeatTimeout(` | Peer timeout: Config, else 3 x heartbeat_ms, else 6 s |
| Server.onBye | method | mt5/natsbridge/natsbridge.go | `func (s *Server) onBye(m *nats.Msg) {` | Closes a peer on bye whose node matches the subject |
| Server.Discover | method | mt5/natsbridge/natsbridge.go | `func (s *Server) Discover() error {` | Publishes gomql5.discover |
| UsersConf | function | mt5/natsbridge/users.go | `func UsersConf(nodes []string) (string, error) {` | Renders the per-node NATS users (no secrets) |
| MAX_FRAME | macro | mql5/Experts/GoBridge/GoBridge.mq5 | `#define MAX_FRAME     33554432` | EA-side direct frame cap, same 32 MiB value |
| PROTO_VERSION | macro | mql5/Experts/GoBridge/GoBridge.mq5 | `#define PROTO_VERSION 1` | Protocol version the EA sends in its hello |
| SUBJ_HELLO | macro | mql5/Experts/GoBridge/GoBridge.mq5 | `#define SUBJ_HELLO` | Hello subject prefix on the EA side |
| SendFrame | function | mql5/Experts/GoBridge/GoBridge.mq5 | `bool SendFrame(const string json)` | EA writes the length prefix and body (direct) |
| Pump | function | mql5/Experts/GoBridge/GoBridge.mq5 | `bool Pump()` | EA splits the receive buffer into frames (direct) |
| NATS transport section | doc heading | docs/protocol.md | `Instead of dialling Go, the EA can connect to a NATS server` | The authoritative NATS rules: auth, node, payload, lifecycle |

## Contract

| Endpoint or message | Server | Client | Payload |
|---|---|---|---|
| hello, direct (EA to Go, first frame) | `mt5.Server` handshake | GoBridge `TryConnect`; `mt5test.FakeEA.Dial` | `type`, `proto`, `token`, `ea_version`, `build`, `login`, `server`, `company` |
| request, direct (Go to EA) | `Terminal.Call` | GoBridge `Pump` and `HandleMessage`; FakeEA | flat object: `id` (uint64), `method` (string), scalar params |
| response, direct (EA to Go) | `Terminal.readLoop` by id | GoBridge `SendFrame` via `SendError` or dispatch | `type`, `id`, `ok`, `result` or `error` {`code`, `message`} |
| event tick, direct (EA to Go) | `Terminal.handleEvent` | GoBridge `PollTicks` | `type`, `event`, `data` |
| hello, NATS `gomql5.hello.<node>` | `Server.onHello` | GoBridge `PublishHello`; `NATSFakeEA` and `WireEA` `PublishHello` | hello without token, plus `node`, `session`, `transport`, `heartbeat_ms` (integer) |
| discover, NATS `gomql5.discover` | `Server.Discover` (from `NewServer`) | GoBridge `NatsDiscover` | `{}` |
| rpc, NATS `gomql5.<node>.rpc` | `peer.RoundTrip` (a NATS request) | GoBridge `NatsRpc` | flat request object; the reply subject is the answer's subject |
| reply, NATS reply subject | `peer.RoundTrip` | GoBridge `NatsRpc` | response object; a reply over `max_payload` becomes error code -1, `response too large` |
| evt, NATS `gomql5.<node>.evt.<kind>` | `peer.subscribeEvents` | GoBridge `NatsEvent` | event object, e.g. kind `tick` |
| bye, NATS `gomql5.bye.<node>` | `Server.onBye` | GoBridge `NatsShutdown`, `ByeOnFreshConnection` | `{"node","session"}` |
| size caps | direct `MAX_FRAME` and `DefaultMaxFrame`; nats.conf `max_payload` | both sides | 32 MiB each; the WebSocket frame cap (`WS_MAX_FRAME`, 64 MiB) covers a 32 MiB message and its protocol line |

## Dependencies

| Direction | Area | Through |
|---|---|---|
| protocol to client | client | `ReadFrame`, `WriteFrame`, `Hello`, `Envelope`, `Request` and `Error` in mt5/server.go, mt5/api.go, mt5/natsbridge and mt5/mt5test |
| protocol to ea | ea | Frame layout, flat-request rule, hello fields, subject names, `MAX_FRAME` and `PROTO_VERSION` in GoBridge.mq5 |
| protocol to apps | apps | apps/goldrec/record tests use `protocol.Error` codes through mt5test |
| protocol to tooling | tooling | protocol/protocol_test.go and protocol/fuzz_test.go (`FuzzReadFrame`, `FuzzRequestFlat`); tools/e2eprobe checks the hello and discover rules end to end |
| protocol to image | image | nats.conf and users.conf limit each node's subjects; the Auth section of docs/protocol.md is their rule |
