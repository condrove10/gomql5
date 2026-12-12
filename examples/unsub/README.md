# unsub

Shows that `unsubscribe_ticks` stops a stream. The command subscribes, streams
for `-after`, unsubscribes every symbol, then watches for `-window`:

```
NATS_GO_PASS=<password> go run ./examples/unsub -symbol BTCUSD -after 2s -window 3s
```

| Flag | Default | Meaning |
|---|---|---|
| `-symbol` | `EURUSD` | symbols, comma separated |
| `-after` | `2s` | stream this long before the unsubscribe |
| `-window` | `3s` | watch this long after it; must be above zero |

A pass looks like this:

```
2026/12/13 00:31:02 subscribed BTCUSD; unsubscribing in 2s
tick BTCUSD bid=48024.69 ask=48025.69
2026/12/13 00:31:04 1 ticks in 2s; unsubscribed BTCUSD; watching 3s
no tick in 3s: unsubscribe holds
```

Ticks that the bridge read before the unsubscribe ack are still queued and are
not evidence of a live stream: the command drops them, prints how many, and
only then watches.

Exit codes: 0 when no tick arrives in the window, 1 when one does (the terminal
still sends that symbol), 2 on a usage error. Ctrl-C exits 0 with
`no verdict (interrupted before the window ended)`; it proves nothing.

Note: a slow quote produces no tick at all, and the pass then proves nothing.
Run it on a symbol whose quote is fresh (see `examples/symbols -fresh`).
