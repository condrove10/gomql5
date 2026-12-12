# client

## Purpose
- Go side of the bridge in three packages: `mt5` (direct TCP `Server`, `Terminal`, typed API, and the `Link` seam), `mt5/natsbridge` (NATS transport over `nats.go`) and `mt5/mt5test` (FakeEA, NATSFakeEA and WireEA test doubles).
- Both transports yield the same `*mt5.Terminal`: `Call`, the typed wrappers, `Ticks()`, `Done`, `Err` and `Close` behave alike.
- Direct: the EA dials `mt5.Server`, and the hello handshake gates each connection.
- NATS: `natsbridge.Server` watches hello, bye and event subjects on a `*nats.Conn`. Each new (node, session) becomes a Terminal; requests go to `gomql5.<node>.rpc`.
- Unit tests use an embedded nats-server (`mt5/natsbridge`) and the doubles, so `go test` needs no terminal.

## Flows

Direct handshake (`mt5.Server`):

```mermaid
sequenceDiagram
    participant EA as GoBridge EA or FakeEA
    participant S as mt5.Server
    participant T as Terminal
    EA->>S: TCP connect
    EA->>S: hello frame (type, proto, token, ea_version, build, login, server, company)
    S->>S: check type, proto and token (constant time)
    alt accepted
        S->>T: newTerminal starts readLoop and pingLoop
        T-->>S: Accept returns Terminal
    else rejected
        S-->>EA: close without reply
    end
```

NATS admission (`natsbridge.Server.onHello`):

```mermaid
sequenceDiagram
    participant EA as GoBridge EA or NATSFakeEA
    participant N as NATS server
    participant NS as natsbridge.Server
    participant T as Terminal
    EA->>N: PUB gomql5.hello.node (hello with node, session, transport, heartbeat_ms)
    N->>NS: deliver on gomql5.hello.*
    NS->>NS: check type, proto, node valid and reserved, session set, node equals subject token
    NS->>NS: newPeer, subscribe gomql5.node.evt.>, arm heartbeat timer
    NS->>T: Terminal queued for Accept (an older session closes with ErrClosed)
    NS->>N: beats from the same session re-arm the timer
```

Discover on start (`NewServer` sends it):

```mermaid
flowchart LR
    A["natsbridge.NewServer"] --> B["Server.Discover publishes gomql5.discover"]
    B --> C["EA NatsDiscover clears tick subscriptions"]
    C --> D["EA PublishHello at once"]
    D --> E["onHello creates a new session"]
    E --> F["Accept returns Terminal, caller resubscribes"]
```

Request over the Link (`Terminal.Call`):

```mermaid
flowchart TD
    A["Caller: Terminal.OrderSend or Call"] --> B["callLink wraps the deadline"]
    B --> C["peer.RoundTrip"]
    C --> D["nc.RequestWithContext gomql5.node.rpc"]
    D --> E["EA NatsRpc answers on the reply subject"]
    E --> F["peer returns the response bytes"]
    F --> G["Call decodes result or protocol.Error"]
```

Events, heartbeat and bye:

```mermaid
flowchart TD
    A["EA NatsEvent publishes gomql5.node.evt.tick"] --> B["peer.subscribeEvents handler"]
    B --> C["LinkFeed.Event"]
    C --> D["Terminal.handleEvent into ticks channel"]
    E["EA hello on the open session"] --> F["peer.beat re-arms the heartbeat timer"]
    F --> G["timeout: feed.Close with ErrClosed"]
    P["pingLoop Call fails: error wraps ErrClosed"] --> G
    H["EA bye on gomql5.bye.node"] --> I["onBye closes the peer with ErrClosed"]
```

Package dependencies:

```mermaid
flowchart LR
    MT5["mt5 Terminal and Server"] --> PROTO["protocol"]
    LINK["mt5 link.go Link seam"] --> MT5
    NB["mt5/natsbridge"] --> LINK
    NB --> NATSGO["nats.go client"]
    TEST["mt5/mt5test doubles"] --> PROTO
    TEST --> NATSGO
    APPS["apps/goldrec and examples/basic"] --> MT5
    APPS --> NB
    TOOLS["tools/e2eprobe and natsusers"] --> NB
```

## Key symbols

| Symbol | Kind | Path | Grep anchor | Role |
|---|---|---|---|---|
| Listen | func | mt5/server.go | `func Listen(addr string` | Opens a TCP listener for direct mode and wraps NewServer |
| NewServer | func | mt5/server.go | `func NewServer(ln net.Listener` | Starts the accept loop; requires Token unless AllowNoToken |
| Server.handshake | method | mt5/server.go | `func (s *Server) handshake(c net.Conn` | Reads the hello and checks type, proto and token |
| Terminal | type | mt5/server.go | `type Terminal struct` | One EA session: pending calls, tick channel, close state |
| Terminal.Call | method | mt5/server.go | `func (t *Terminal) Call(ctx context.Context, method string` | Generic request and response; routes to the link path when set |
| Terminal.readLoop | method | mt5/server.go | `func (t *Terminal) readLoop()` | Routes responses to pending channels and events to handleEvent |
| Terminal.handleEvent | method | mt5/server.go | `func (t *Terminal) handleEvent(` | Pushes tick events to the channel and counts drops when full |
| Terminal.pingLoop | method | mt5/server.go | `func (t *Terminal) pingLoop()` | Heartbeat ping as a normal Call |
| heartbeat ErrClosed wrap | statement | mt5/server.go | `mt5: heartbeat failed: %w: %w` | A failed ping closes the Terminal with an error matching ErrClosed |
| Link | interface | mt5/link.go | `type Link interface {` | Message transport seam: RoundTrip, RemoteAddr, Close |
| NewLinkTerminal | func | mt5/link.go | `func NewLinkTerminal(link Link` | Builds a Terminal over a Link and returns its LinkFeed |
| LinkFeed | type | mt5/link.go | `type LinkFeed struct` | The transport's way to push events and close the Terminal |
| Terminal.callLink | method | mt5/link.go | `func (t *Terminal) callLink(` | Call body on the link path |
| Terminal.OrderSend | method | mt5/api.go | `func (t *Terminal) OrderSend(` | Typed order_send wrapper |
| Terminal.SubscribeTicks | method | mt5/api.go | `func (t *Terminal) SubscribeTicks(` | Typed subscribe_ticks wrapper; over NATS the subscriptions are the EA's and reset on discover |
| natsbridge.NewServer | func | mt5/natsbridge/natsbridge.go | `func NewServer(nc *nats.Conn, cfg Config)` | Subscribes hello and bye, then sends discover |
| natsbridge.Config | type | mt5/natsbridge/natsbridge.go | `HeartbeatTimeout time.Duration` | Applied to every Terminal (RequestTimeout, PingInterval, MaxFrame, TickBuffer, Logger) plus HeartbeatTimeout |
| natsbridge.Server.Discover | method | mt5/natsbridge/natsbridge.go | `func (s *Server) Discover() error {` | Publishes gomql5.discover |
| natsbridge.Server.Accept | method | mt5/natsbridge/natsbridge.go | `func (s *Server) Accept(ctx context.Context) (*mt5.Terminal, error) {` | Returns the next new (node, session) Terminal |
| natsbridge.Server.onHello | method | mt5/natsbridge/natsbridge.go | `func (s *Server) onHello(m *nats.Msg) {` | Admits a session after the hello checks |
| natsbridge.Server.onBye | method | mt5/natsbridge/natsbridge.go | `func (s *Server) onBye(m *nats.Msg) {` | Closes the peer for a bye whose node matches its subject |
| natsbridge.peer.RoundTrip | method | mt5/natsbridge/natsbridge.go | `func (p *peer) RoundTrip(ctx context.Context, req []byte)` | One NATS request to gomql5.node.rpc |
| natsbridge.peer.subscribeEvents | method | mt5/natsbridge/natsbridge.go | `func (p *peer) subscribeEvents() error {` | Subscribes gomql5.node.evt.> for the peer |
| natsbridge.HelloSubject | func | mt5/natsbridge/natsbridge.go | `func HelloSubject(node string) string { return "gomql5.hello." + node }` | Returns gomql5.hello.node |
| natsbridge.RPCSubject | func | mt5/natsbridge/natsbridge.go | `// RPCSubject is the subject requests for node are sent to.` | Returns gomql5.node.rpc |
| natsbridge.EventSubject | func | mt5/natsbridge/natsbridge.go | `func EventSubject(node, event string) string` | Returns gomql5.node.evt.event |
| natsbridge.DefaultHeartbeatTimeout | const | mt5/natsbridge/natsbridge.go | `const DefaultHeartbeatTimeout = 6 * time.Second` | Fallback peer timeout (3 x 2000 ms) |
| natsbridge.UsersConf | func | mt5/natsbridge/users.go | `func UsersConf(nodes []string) (string, error) {` | Renders the per-node users block for nats.conf |
| mt5test.New | func | mt5/mt5test/fakeea.go | `func New(token string) *FakeEA {` | Direct-mode FakeEA with default hello and ping handler |
| mt5test.FakeEA.Dial | method | mt5/mt5test/fakeea.go | `func (f *FakeEA) Dial(addr string) error {` | Connects to mt5.Server, sends hello, serves requests |
| mt5test.NewNATS | func | mt5/mt5test/natsea.go | `func NewNATS(node string) *NATSFakeEA {` | NATS-mode FakeEA for one node |
| mt5test.NATSFakeEA.PublishHello | method | mt5/mt5test/natsea.go | `func (f *NATSFakeEA) PublishHello() error {` | Publishes the hello on gomql5.hello.node |
| mt5test.NewWire | func | mt5/mt5test/wireea.go | `func NewWire(node, user, pass string) *WireEA {` | Raw RFC 6455 and NATS client that sends the EA's bytes |
| mt5test.WireEA.Connect | method | mt5/mt5test/wireea.go | `func (w *WireEA) Connect(host string, wsPort, tcpPort int) error {` | Tries the WebSocket, then falls back to TCP |

## Contract

| Endpoint or message | Server | Client | Payload |
|---|---|---|---|
| hello, direct (first frame) | `mt5.Server` handshake | GoBridge TryConnect; `mt5test.FakeEA.Dial` | `{"type":"hello","proto","token","ea_version","build","login","server","company"}` |
| request, direct | `Terminal.Call` writes the frame | GoBridge Dispatch; FakeEA handlers | flat `{"id","method", scalar params}` |
| response, direct | `Terminal.readLoop` matches the id | GoBridge HandleMessage and SendError; FakeEA | `{"type":"res","id","ok","result"}` or `ok` false with `error` |
| event tick, direct | `Terminal.handleEvent` | GoBridge PollTicks; `FakeEA.SendEvent` | `{"type":"event","event":"tick","data":{...}}` |
| hello, NATS `gomql5.hello.<node>` | `natsbridge.Server.onHello` | GoBridge PublishHello; `NATSFakeEA.PublishHello`, `WireEA.PublishHello` | hello without token, plus `node`, `session`, `transport`, `heartbeat_ms` |
| discover, NATS `gomql5.discover` | `natsbridge.Server.Discover` (sent by NewServer) | GoBridge NatsDiscover; NATSFakeEA on discover | `{}` |
| rpc, NATS `gomql5.<node>.rpc` | `peer.RoundTrip` as a NATS request | GoBridge NatsRpc; NATSFakeEA serveRPC | request object; the reply subject carries the response |
| evt, NATS `gomql5.<node>.evt.<kind>` | `peer.subscribeEvents` (`gomql5.<node>.evt.>`) into `LinkFeed.Event` | GoBridge NatsEvent; `NATSFakeEA.SendEvent` | event object, e.g. kind `tick` |
| bye, NATS `gomql5.bye.<node>` | `natsbridge.Server.onBye` | GoBridge NatsShutdown and ByeOnFreshConnection; `NATSFakeEA.Bye` | `{"node","session"}` |
| order_send, subscribe_ticks | `Terminal.OrderSend`, `Terminal.SubscribeTicks` | GoBridge M_OrderSend, M_Subscribe | flat params; result object or `true` |

## Dependencies

| Direction | Area | Through |
|---|---|---|
| out | protocol | `github.com/condrove10/gomql5/protocol` in mt5 and mt5test: Hello, Request, Envelope, Error, ReadFrame, WriteFrame |
| out | nats.go | `github.com/nats-io/nats.go` in mt5/natsbridge and mt5/mt5test (NATS client) |
| out | ea | `docs/protocol.md` and the EA side in GoBridge.mq5 (Dispatch, NatsRpc, PublishHello, NatsEvent) |
| in | apps | `apps/goldrec/main.go` calls mt5.Listen; `examples/basic/main.go` calls natsbridge.NewServer; `apps/goldrec/record/health_test.go` uses mt5test |
| in | tooling | `tools/e2eprobe` imports mt5, natsbridge and mt5test; `tools/natsusers` calls natsbridge.UsersConf; `tools/fakenats` has its own `natsfake` package |
| test | nats-server | `mt5/natsbridge` tests start an embedded `github.com/nats-io/nats-server/v2/server` |
