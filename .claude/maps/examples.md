# examples

## Purpose

Small runnable programs, one action each: list symbols, subscribe, unsubscribe,
print a snapshot, draw a full-screen board. They exist to show the client API
from the outside and to give a person a ready command for each action.
Every program uses `examples/internal/conn` for the transport flags and the
server, so the transport code has one copy. Each directory has a README.

## Flows

```mermaid
flowchart LR
  M["main of symbols, sub, unsub, stats, tui"] --> R["conn.Options.Register + Validate"]
  R --> O["conn.Options.Open"]
  O -->|nats| N["nats.Connect + natsbridge.NewServer"]
  O -->|direct| D["mt5.Listen with GOBRIDGE_TOKEN"]
  N --> T["*mt5.Terminal via Accept"]
  D --> T
  T --> API["Terminal methods: SymbolsGet, SubscribeTicks, UnsubscribeTicks, SymbolInfo, Ping"]
  T --> K["Terminal.Ticks channel"]
  C["conn.Capabilities"] --> S["stats and tui: allowed and blocked actions"]
  A["terminal flags"] --> C
```

```mermaid
flowchart LR
  subgraph read only
    SY["symbols: SymbolsGet, then SubscribeTicks + Ticks as the quote probe"]
    ST["stats: TerminalInfo, AccountInfo, Ping, SymbolsTotal"]
  end
  subgraph stream
    SU["sub: SubscribeTicks, Ticks"]
    UN["unsub: SubscribeTicks, UnsubscribeTicks"]
  end
  subgraph screen
    TU["tui: model, Update, View; tea.Tick once a second"]
  end
  SY --> T2["Terminal"]
  ST --> T2
  SU --> T2
  UN --> T2
  TU --> T2
```

## Key symbols

| Symbol | Kind | Path | Grep anchor | Role |
|---|---|---|---|---|
| Options.Register | method | examples/internal/conn/conn.go | `func (o *Options) Register(fs *flag.FlagSet)` | Binds `-transport`, `-nats-url`, `-listen` with the same defaults as examples/basic |
| Options.Validate | method | examples/internal/conn/conn.go | `func (o *Options) Validate(fs *flag.FlagSet) error` | Refuses `-listen` together with `-transport nats` |
| Options.Open | method | examples/internal/conn/conn.go | `func (o *Options) Open(ctx context.Context) (term *mt5.Terminal, closeAll func(), err error)` | Starts NATS or direct, waits for the EA, returns the terminal and one close function |
| Capabilities | function | examples/internal/conn/conn.go | `func Capabilities(ti mt5.TerminalInfo, ai mt5.AccountInfo) []Capability` | The allowed and blocked actions, with the flags that decide each |
| symbols probe | flag | examples/symbols/main.go | `flag.Duration("probe", 3*time.Second` | How long the -fresh subscription probe waits for ticks |
| sub recv time | statement | examples/sub/main.go | `l.RecvMs = tk.ReceivedAt.UnixMilli()` | One tick as JSON: symbol, time_msc, bid, ask, recv_ms |
| unsub window flag | flag | examples/unsub/main.go | `flag.Duration("window", 3*time.Second` | How long the command watches for a tick after the unsubscribe |
| stats JSON indent | statement | examples/stats/main.go | `enc.SetIndent("", "  ")` | The whole `-json` output: hello, terminal, account, counts, capabilities |
| TradeMode | function | examples/internal/conn/conn.go | `func TradeMode(mode int) string` | Names ACCOUNT_TRADE_MODE (demo, contest, real); stats and tui share it |
| tui model | struct | examples/tui/main.go | `type model struct {` | Screen state: board, subscriptions, tick tail, stats |
| tui waitTick | method | examples/tui/main.go | `func (m *model) waitTick() tea.Cmd` | Turns one tick from `Terminal.Ticks` into a message and re-arms |
| tui refreshBoard | method | examples/tui/main.go | `func (m *model) refreshBoard() tea.Cmd` | Reads `SymbolInfo` for the board in a command, never in `Update` |
| tui setSub | method | examples/tui/main.go | `func (m *model) setSub(name string, on bool) tea.Cmd` | Subscribe or unsubscribe one symbol in the background |
| tui View | method | examples/tui/main.go | `func (m *model) View() tea.View` | Draws hello, account, capabilities, board and tick tail |

## Dependencies

| Direction | Area | Through |
|---|---|---|
| out | client | `mt5.Listen`, `mt5.Terminal` methods, `mt5/natsbridge.NewServer`, `mt5.Server.Accept` |
| out | protocol | `protocol.Hello` in the stats snapshot and the tui header |
| out | external | `charm.land/bubbletea/v2` in examples/tui only |
| in | tooling | `scripts/e2e.sh` runs `examples/basic`; `docker/mt5/test/compose_test.sh` pins its argv |
| in | image | `docker-compose.yml` app service builds `examples/basic/Dockerfile` |
