# Examples

Each directory is one small program with its own README. All of them speak to
the same EA through the same package, so the flags are the same:
`-transport`, `-nats-url`, `-listen`. The default transport is NATS.

| Program | What it does | README |
|---|---|---|
| `basic` | account, terminal, bars and a tick stream; `-trade` on a demo account | [basic/README.md](basic/README.md) |
| `symbols` | list symbols and quote age, to find one that trades now | [symbols/README.md](symbols/README.md) |
| `sub` | subscribe to one or more symbols and print ticks as JSON lines | [sub/README.md](sub/README.md) |
| `unsub` | subscribe, then unsubscribe, and prove that the stream stops | [unsub/README.md](unsub/README.md) |
| `stats` | one snapshot: hello, terminal, account, capabilities | [stats/README.md](stats/README.md) |
| `tui` | full-screen view: board, capabilities, live ticks, keys | [tui/README.md](tui/README.md) |

Run any of them against a running stack:

```
docker compose up -d nats mt5
NATS_GO_PASS=<password> go run ./examples/stats
```

`docker-compose.yml` needs `NATS_EA_PASS` and `NATS_GO_PASS` in `.env`; see the
root README, "NATS transport".
