# tui

A full-screen view of one terminal. It shows the EA hello, the account, the
actions the terminal allows, a symbol board, and the newest ticks. Keys change
the subscriptions, so you can see a stream start and stop.

```
NATS_GO_PASS=<password> go run ./examples/tui -symbols BTCUSD,XAUUSD -subscribe BTCUSD
```

| Flag | Default | Meaning |
|---|---|---|
| `-symbols` | Market Watch, else the first 15 | symbols on the board, comma separated |
| `-subscribe` | none | symbols to subscribe at start |

Keys:

| Key | Action |
|---|---|
| `j` / `k`, arrow down / up | move the highlight |
| `s` | subscribe the highlighted symbol |
| `u` | unsubscribe it |
| `a` | subscribe every symbol on the board |
| `x` | unsubscribe every symbol on the board |
| `r` | read the quotes and the stats again |
| `q`, `Esc`, `Ctrl-C` | quit |

The screen reads the board and the stats once per second and drains
`term.Ticks()` as it arrives. It makes no request from `View` or `Update`, so
the screen never stalls on the network.

On exit the command unsubscribes what it subscribed, and it restores the
terminal screen. It needs a terminal of at least 80x24 for the full board.

The TUI uses `charm.land/bubbletea/v2`; it is the only example that needs an
external module.

Exit codes: 0 on quit, 2 on a usage error, 1 when the bridge fails.
