# symbols

Lists the broker's symbols. With `-fresh` it also reads each quote and prints
its age, which tells you which symbol trades at this moment. Use it on a
weekend to pick a 24/7 symbol for the tests.

```
NATS_GO_PASS=<password> go run ./examples/symbols -group '*BTC*' -fresh
```

| Flag | Default | Meaning |
|---|---|---|
| `-group` | `*` | broker symbol mask for `symbols_get` |
| `-selected` | false | only the symbols in Market Watch |
| `-fresh` | false | read each quote; one request per symbol, no Market Watch change |
| `-fresh-age` | `60s` | a quote is fresh when it is younger than this |
| `-limit` | `40` | maximum symbols to print; `0` = no limit |
| `-json` | false | JSON lines instead of a table |

Output with `-fresh` is sorted by quote age, so fresh symbols come first:

```
27 symbols for group "*BTC*"
BTCUSD         bid=48024.69     ask=48025.69     age=    1.2s fresh
BTCUSD.x       bid=0            ask=0            age= no quote
```

A JSON line has `name`, `bid`, `ask`, `spread`, `quote_age_s`, `fresh` and,
when the read failed, `error`.

The age comes from `SymbolInfo` (the broker's quote time) minus the broker's
clock, which `ping` returns. It does not use the local clock, because broker
time is one to three hours ahead of UTC. `SymbolInfo` needs no selection, so the
command leaves Market Watch as it found it; `SymbolInfoTick` would fail with
MQL5 error 4304 until the symbol is selected.

Exit codes: 0 on success, 2 on a usage error, 1 when the bridge fails
(no EA, NATS down, terminal closed).

Note: on a weekend the forex market is closed and its quotes are old. The age
column shows this at once; do not read an old quote as a live market.
