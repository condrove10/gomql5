# Overview

## Purpose
- Index of the gomql5 area maps. Start here, then open the map of the area you change.
- The bridge has two transports: `nats` (the default: the EA and Go meet on a NATS server, WebSocket first, TCP fallback) and `direct` (opt-in: the EA dials Go).
- Wire contract: [protocol.md](protocol.md) (frames, flat requests, `gomql5.*` subjects). Go side: [client.md](client.md). MQL5 side: [ea.md](ea.md).
- Terminal runtime: [image.md](image.md) (Docker image, entrypoint, compose overlay, nats.conf and users). Recorder: [apps.md](apps.md).
- Runnable programs: [examples.md](examples.md) (symbols, sub, unsub, stats, tui).
- Verification: [tooling.md](tooling.md) (e2e transports and checks, fakenats, e2eprobe, natsusers).

## Flows

```mermaid
flowchart LR
  apps --> client
  client --> protocol
  ea -. "wire format and subjects" .-> protocol
  ea -. "direct TCP or NATS" .-> client
  image --> ea
  image -. "nats.conf users" .-> protocol
  tooling --> image
  tooling --> apps
  tooling --> client
  tooling -. "fakenats, e2eprobe" .-> ea
```

Area index (what each map covers):

```mermaid
flowchart TD
  P["protocol: frames, subjects, limits"] --> C["client: mt5, natsbridge, mt5test"]
  C --> E["ea: GoBridge.mq5, Nats.mqh, Ws.mqh"]
  E --> I["image: docker/mt5, docker/nats, compose"]
  I --> T["tooling: e2e.sh, e2eprobe, fakenats, natsusers"]
  A["apps: goldrec recorder"] --> C
  X["examples: one action per program"] --> C
```

## Key symbols

| Symbol | Kind | Path | Grep anchor | Role |
|---|---|---|---|---|
| Listen | func | mt5/server.go | `func Listen(addr string` | Direct transport entry point (Go side, opt-in) |
| natsbridge.NewServer | func | mt5/natsbridge/natsbridge.go | `func NewServer(nc *nats.Conn, cfg Config)` | NATS transport entry point (Go side, default); sends discover |
| openPrices | func | apps/goldrec/main.go | `func openPrices(transport, addr string` | goldrec's transport switch: NATS (default) or direct, from `-transport` |
| WriteFrame | function | protocol/protocol.go | `func WriteFrame(` | Direct frame writer shared by Go and the test doubles |
| OnInit | function | mql5/Experts/GoBridge/GoBridge.mq5 | `int OnInit()` | EA start: chooses direct or nats |
| InpTransport | input | mql5/Experts/GoBridge/GoBridge.mq5 | `input string InpTransport   = "nats";` | EA transport switch; default nats |
| entrypoint transport | shell default | docker/mt5/entrypoint.sh | `GOBRIDGE_TRANSPORT must be 'direct' or 'nats'` | Container transport switch |
| run_one | shell function | scripts/e2e.sh | `run_one() {` | One transport end to end, with its PASS or FAIL line |
| realMain | function | tools/e2eprobe/main.go | `func realMain(args []string, stdout, stderr io.Writer) int {` | Probe app entry point |
| checklog | function | tools/fakenats/checklog.go | `func checklog(args []string, stdout io.Writer) int {` | Checks the EA's Experts log against fakenats results |

## Contract

No endpoints at this level: the wire contract (hello, request, response, event, and the `gomql5.hello.<node>`, `gomql5.bye.<node>`, `gomql5.discover`, `gomql5.<node>.rpc`, `gomql5.<node>.evt.<kind>` subjects) is in [protocol.md](protocol.md), with its server and client sides in [client.md](client.md) and [ea.md](ea.md).

## Dependencies

| Direction | Area | Through |
|---|---|---|
| out | protocol | client and ea implement the frames, hello and subjects in docs/protocol.md |
| out | client | apps use natsbridge.NewServer (NATS, the default in goldrec, examples/basic and tools/e2eprobe) or mt5.Listen (direct, opt-in) |
| out | image | the EA is compiled and run inside the image; nats.conf and users.conf are the NATS server's users |
| out | tooling | every area is verified by scripts/e2e.sh, the Go tests and tools/fakenats |
| in | apps | apps/goldrec opens the NATS bridge (natsbridge.NewServer) by default, or mt5.Listen for direct; tooling runs its checks through goldrec-e2e.sh |
