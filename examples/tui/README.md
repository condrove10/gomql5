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

A quote appears on the board only while the symbol is subscribed: the terminal
refreshes the quote of a streaming symbol and reports a zero quote for one that
nothing streams. Start with `-subscribe`, or press `s` on the highlighted line,
and the price appears within a second.

On exit the command unsubscribes the symbols this screen subscribed (`-subscribe`,
`s`, `a`) and leaves the others; it restores the terminal screen. A symbol that
was already subscribed when the screen started is subscribed again by `s` and
removed on exit. The screen reads at most one board and one stats request at a
time, so a slow link does not pile up calls. It needs a terminal of at least
80x24 for the full board.

The TUI uses `charm.land/bubbletea/v2`; it is the only example that needs an
external module.

Exit codes: 0 on quit, 2 on a usage error, 1 when the bridge fails.
