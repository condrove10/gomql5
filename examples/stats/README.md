# stats

Prints one snapshot of the bridge: the EA hello, the terminal, the account, the
symbol counts and the actions that the terminal and the account allow.

```
NATS_GO_PASS=<password> go run ./examples/stats -symbol BTCUSD
```

| Flag | Default | Meaning |
|---|---|---|
| `-symbol` | `EURUSD` | symbol to describe (spread, digits, volume); `-symbol ""` skips it |
| `-json` | false | one JSON object instead of text |

Text output (the `-symbol` line is `symbol`, not `symbols`; it is shown
together with the counts):

```
ea: version=0.2.0 build=6368 login=<login> server="FTMO-Demo" node="<login>" session="..." transport="nats-ws" heartbeat_ms=1000
terminal: MetaTrader 5 build=6368 connected=true trade_allowed=true ea_trade_allowed=true dlls=false broker_time=2026-12-13 00:23:15
account: <login> FTMO-Demo EUR balance=10000.00 equity=10000.00 free=10000.00 leverage=1:100 mode=demo
symbols: 1840 total, 12 in Market Watch; BTCUSD spread=100 digits=2 vol min/step=0.01/0.01
capabilities:
  read account, terminal and market data     allowed      ready
  stream ticks (subscribe_ticks)             allowed      ready
  check and send orders                      allowed      ready
dropped ticks: 0
```

The capability lines are the answer to "what may this bridge do now". Each one
lists the terminal and account flags that decide it:

| Capability | Allowed when |
|---|---|
| read account, terminal and market data | the terminal is connected |
| stream ticks | the terminal is connected |
| check and send orders | terminal trade allowed, EA trade allowed and account trade allowed |

A refused action prints the flags that block it, for example
`account trade not allowed`.

`-json` prints one object with the keys `hello`, `terminal`, `account`,
`broker_time_s`, `symbols_total`, `symbols_selected`, `symbol` and
`capabilities`. `symbol` is left out when the read failed or `-symbol` is
empty; a failed read is a warning, not an exit.

Exit codes: 0 on success, 2 on a usage error, 1 when the bridge fails.
