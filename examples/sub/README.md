# sub

Subscribes to one or more symbols and writes every tick as one JSON line. A
shell pipeline or another program can read the stream:

```
NATS_GO_PASS=<password> go run ./examples/sub -symbol BTCUSD,XAUUSD -n 5
```

| Flag | Default | Meaning |
|---|---|---|
| `-symbol` | `EURUSD` | symbols, comma separated |
| `-n` | `0` | ticks to print, then exit; `0` = no count limit |
| `-duration` | `0` | stop after this long; `0` = no time limit |

One line:

```
{"symbol":"BTCUSD","time_msc":1765585000123,"bid":48024.69,"ask":48025.69,"volume":3,"recv_ms":1765585000456}
```

`time_msc` is the broker clock. `recv_ms` is the local UTC time the bridge read
the tick; it is absent when the field is zero.

The command subscribes to every name before it prints and does not unsubscribe
on exit. Over NATS (the default) the next command's discover clears the
subscriptions, so a later command starts with none; over `-transport direct`
they last until the EA reconnects. Use `examples/unsub` to remove one, or stop
the EA to end them all.

Exit codes: 0 when the count or the time limit is reached or you press Ctrl-C,
2 on a usage error, 1 when the bridge fails.
