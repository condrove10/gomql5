# basic

Waits for the EA, prints the terminal and account, prints five H1 bars, then
streams ticks. `-trade` also opens and closes a minimum-volume position, so use
it on a demo account only.

```
NATS_GO_PASS=<password> go run ./examples/basic -symbol BTCUSD
```

| Flag | Default | Meaning |
|---|---|---|
| `-symbol` | `EURUSD` | symbol to query and stream |
| `-ticks` | `10` | ticks to print, then exit; `0` = until Ctrl-C |
| `-trade` | false | open and close a min-volume position (demo only) |
| `-transport` | `nats` | `nats` or `direct` |
| `-nats-url` | `nats://127.0.0.1:4222` | NATS server for `-transport nats` |
| `-listen` | `:7788` | for `-transport direct`: the address the EA dials |

The direct link needs `GOBRIDGE_TOKEN` and is opt-in:

```
GOBRIDGE_TOKEN=<token> go run ./examples/basic -transport direct -listen :7788
```

`-listen` with `-transport nats` is a usage error (exit 2), because the EA meets
the app on the NATS server instead.

The output is text, one line per record. Exit codes: 0 when the tick count is
reached or you press Ctrl-C, 2 on a usage error, 1 when the bridge fails.
