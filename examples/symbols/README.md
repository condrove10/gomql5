# symbols

Lists the broker's symbols. With `-fresh` it also probes each quote: it
subscribes to the group, waits for ticks, reads their age, then unsubscribes.
Use it on a weekend to find a 24/7 symbol for the tests.

```
NATS_GO_PASS=<password> go run ./examples/symbols -group '*BTC*' -fresh
```

| Flag | Default | Meaning |
|---|---|---|
| `-group` | `*` | broker symbol mask for `symbols_get` |
| `-selected` | false | only the symbols in Market Watch |
| `-fresh` | false | probe every symbol in the group and show its quote |
| `-probe` | `3s` | how long `-fresh` waits for ticks |
| `-fresh-age` | `60s` | a quote is fresh when it is younger than this |
| `-limit` | `40` | rows to print after the sort; `0` = no limit |
| `-json` | false | JSON lines instead of a table |

Output with `-fresh` is sorted by quote age, so fresh symbols come first and a
symbol without a tick comes last:

```
6 symbols for group "*"
DOGEUSD        bid=0.04735      ask=0.04744      age=    1.2s fresh
BTCUSD         bid=47510.09     ask=47511.09     age=    1.4s fresh
EURUSD         bid=1.07826      ask=1.07834      age=92174.0s
XAGUSD         bid=0            ask=0            age=no quote
```

A JSON line has `name`, `bid`, `ask`, `spread`, `quote_age_s`, `fresh` and,
when the read failed, `error`.

Why the probe: the terminal refreshes a quote only while something streams the
symbol. A symbol that nothing streams reports a zero quote, and
`SymbolInfoTick` fails until the symbol is selected and synchronized. The probe
therefore asks the question that matters: does a tick arrive now? The age is the
broker clock (`ping`) minus the tick time, both from the broker, so the local
clock and its time zone do not matter.

The probe can take `-probe` per group and it changes nothing that lasts: every
subscription is removed before the command prints.

Exit codes: 0 on success, 2 on a usage error, 1 when the bridge fails.
