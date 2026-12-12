# goldrec: gold positioning recorder

`apps/goldrec` records **Myfxbook XAUUSD aggregate positioning** (long/short
percentages, lots, position counts, average entry prices) and, as a separate
series, **broker gold ticks** from a GoBridge EA. It writes append-only JSON
Lines, so the data can be inspected later. It is not a trading bot: it contains
no order calls and produces no signals.

Status: the repository records a subsequent FTMO-Demo broker-price test on
2026-11-05, and an authenticated Myfxbook probe on 2026-12-11 (`make probe-api`
PASS: login and one XAUUSD outlook request ok, observation clean, quality none,
`budget_used` 2; §4). 15-second sentiment capture remains unverified. Broker
price connectivity does not verify a sentiment feed. See §5 and
`docs/ROADMAP.md` for the reported evidence.

## 1. Run it

```bash
go build -o bin/goldrec ./apps/goldrec
```

Paid API pilot (60 s, 1,440 outlook requests a day plus logins, under the
documented 2,880 allowance):

```bash
MYFXBOOK_EMAIL=… MYFXBOOK_PASSWORD=… NATS_GO_PASS=… bin/goldrec -source api -entitlement paid -interval 60s -budget 2880 -nats-url nats://127.0.0.1:4222 -out goldrec-data
```

Free pilot (100 requests a day per the docs, so about 15 min):

```bash
MYFXBOOK_EMAIL=… MYFXBOOK_PASSWORD=… bin/goldrec -source api -entitlement free -interval 15m -budget 100 -nats-url "" -out goldrec-data
```

One authenticated probe (login plus one outlook, then exit):

```bash
MYFXBOOK_EMAIL=… MYFXBOOK_PASSWORD=… bin/goldrec -source api -once -out goldrec-probe
```

The probe exits unsuccessfully if it cannot record a valid matching observation.
`attempts.jsonl` records each failed attempt with one of the non-`ok` statuses
listed below (authentication, transport, quota, HTTP, parse and app errors). A
response without the provider symbol still has status `ok`: the miss is a
`symbol_absent` quality event in `events.jsonl`. A matching observation that
can't be interpreted goes to `quarantine.jsonl`, and the probe line prints the
count as `quarantined=`.

No vendor access: synthetic fixtures, labelled `source_mode:"replay"`:

```bash
NATS_GO_PASS=… bin/goldrec -source replay -interval 15s
```

The EA reaches goldrec over NATS by default: both connect to `-nats-url`, and
the EA's hello reaches goldrec through `mt5/natsbridge` (docs/protocol.md,
"NATS transport"). The broker side is the usual container (`docker compose
up`, or `docker run … gomql5/mt5:local`) with `MT5_LOGIN`/`MT5_PASSWORD`/
`MT5_SERVER` set and `GOBRIDGE_TRANSPORT=nats` plus the `NATS_*` settings of
`docker/mt5/entrypoint.sh`. Run one controlling Go process per NATS server:
goldrec subscribes to ticks after each `Accept`, and another Go process that
starts (`natsbridge.NewServer` sends `discover`) clears those subscriptions
on every node without telling goldrec. goldrec then re-subscribes only
through its quiet resync, and only while the terminal reaches its trade
server.

Direct stays supported as an explicit opt-in: the EA dials goldrec, which
listens on `-listen` and needs `GOBRIDGE_TOKEN`; the container then runs with
`GOBRIDGE_TRANSPORT=direct` and `GOBRIDGE_HOST`/`GOBRIDGE_PORT` pointing at
goldrec:

```bash
GOBRIDGE_TOKEN=… bin/goldrec -transport direct -listen :7788 -source replay -interval 15s
```

Use `-broker-symbol` for brokers that call gold `GOLD`, `XAUUSD.r` and so on.
If the symbol is missing, goldrec logs the `*XAU*,*GOLD*` candidates and
records a `broker_symbol_unavailable` event.

Stop it with SIGINT or SIGTERM. It flushes on the way out. Run it under a
supervisor (systemd `Restart=always`, or compose `restart: unless-stopped`).
Run only one goldrec per Myfxbook account, because the ledger and session are
per process.

| flag / env | default | meaning |
|---|---|---|
| `-source` | `api` | `api`, `replay` or `none` (prices only) |
| `-interval` | `60s` | positioning poll period |
| `-budget` | `100` | vendor requests per rolling 24 h. Every login, outlook and failed request counts. |
| `-ledger` | `<out>/ledger.log` | persistent request ledger |
| `-entitlement` | `unknown` | written on every record as declared, never inferred |
| `-transport` | `nats` | `nats` (default: EA and goldrec both connect to `-nats-url`) or `direct` (opt-in: the EA dials `-listen`) |
| `-nats-url` | `nats://127.0.0.1:4222` | NATS server for `-transport nats`. Empty disables prices. Reconnects forever (1 s apart); the first connect must succeed. |
| `-listen` | `:7788` | `-transport direct` only: the address the EA dials. Empty disables prices. Setting it with `-transport nats` is a usage error (exit 1). |
| `-broker-symbol` | `XAUUSD` | broker gold symbol |
| `-provider-symbol` | `XAUUSD` | symbol name in the Myfxbook response |
| `-out` | `goldrec-data` | data directory |
| `-once`, `-duration` | | probe, or a bounded run |
| `MYFXBOOK_EMAIL`, `MYFXBOOK_PASSWORD` | | vendor login. Never logged or archived. |
| `NATS_GO_USER`, `NATS_GO_PASS` | `go`, empty | NATS login for `-transport nats` (the connection is named `goldrec`). Never logged. |
| `GOBRIDGE_TOKEN` | | EA shared token, `-transport direct` only (required there) |

### Judge a live run: `-check-live`

`-check-live` records nothing. It judges the data already in `-out` against
the live rules L1 to L7 (`docs/TESTING.md`) for one connection of the latest
run. It prints one `reason=` line and exits with that rule's rc (0 ok, 64
pending, the others as in the `docs/TESTING.md` table):

```bash
bin/goldrec -check-live -out goldrec-data -expect-login <login> -expect-server <server> -min-fresh 3 -conn 1
```

`-expect-login` and `-expect-server` are required. `-conn` is the connection
number, from 1. `-min-fresh` defaults to 3 and does not count the
connection's first record. `-max-lag` (default `60s`) is how far behind the
broker's clock the newest fresh record may arrive (L7, `reason=lagging`, rc 32);
an `ok` line reports the largest lag of the fresh records as `max_lag_ms`.

## 2. What is recorded

Every line carries `schema:"goldrec/1"`, a stable `id` (`<run_id>-<stream>-<seq>`),
the `run_id` and the per-stream `seq`. All collector times are UTC.

| file | one line per | key content |
|---|---|---|
| `attempts.jsonl` | request to the vendor, or replay read | method, request start, response end, duration, HTTP status, `status` (see below), redacted message, body sha256, `raw_ref`, budget used and remaining |
| `sentiment.jsonl` | XAUUSD observation from a successful response | `supplied` (the vendor's exact decimal text, e.g. `"836.10"`), `derived` (our `long_volume_share`, `long_count_share`, `sum_positions`, `percentage_sum`, `total_matches_count`), `quality` flags, `collected_at`, `provider_time:null` with a note, `same_as_previous`, `source_mode`, `entitlement`, `raw_ref` |
| `quarantine.jsonl` | observation that can't be interpreted (a missing, null or invalid required field) | same shape, `quarantined:true`, never zero-filled |
| `prices.jsonl` | broker tick | feed, broker company/server/login, broker symbol, instrument, bid/ask/last/volume/flags, `provider_time_msc` verbatim, the broker wall-clock text, `trade_server_connected`, `received_at`, `conn` (the connection counter, from 1 within the run) and `server_time` (broker server time in seconds, from the health poll) |
| `events.jsonl` | run start/stop, terminal connect/disconnect, `terminal_info`, `instrument` metadata (digits, contract size, currencies), quality events (`symbol_absent`, `unknown_top_level_fields`, `broker_symbol_unavailable`), `ledger_error` (`message`: the first poll the request ledger refused) and `ledger_recovered` (`failed_polls`, `since`: the first poll that reached it again), `account` (`login`, `server`, `company`, `trade_allowed`; written on each connection's first health poll, then on change) | every connection event carries `conn`; `symbol_resync` also carries `server_time` |
| `raw/ab/<sha256>.json.gz` | distinct outlook body (all symbols), verbatim | linked from attempts and observations by `raw_ref`. Login bodies are never archived. |
| `status.json` | health snapshot (every 5 s) | attempts by status, last attempt, last observation, last value change, budget, terminal state, tick count, dropped ticks, last error, `ledger_error` (present only while the request ledger refuses reservations: the latest cause) |
| `ledger.log` | vendor request, reserved and fsynced before it is sent: `<RFC 3339 time> <login\|outlook\|logout\|recovered>` | `recovered` lines are conservative charges written by a repair. Repairs keep their evidence next to it: `ledger.log.torn-*` (a damaged unterminated tail) and `ledger.log.corrupt-*` (the whole file as found before damaged completed lines were repaired) |

Attempt `status` values:

* `ok`
* `transport_error`
* `http_error` (a Cloudflare challenge is named as such)
* `parse_error`
* `app_error` (`{"error":true}`)
* `session_invalid`
* `budget_exhausted` (the 24 h budget is spent; nothing was sent)
* `ledger_error` (the request ledger could not record the reservation, so
  nothing was sent; see Budget in §3)
* `login_throttled`
* `no_credentials`

Quality flags:

* `missing:F`, `null:F`, `invalid:F` (these quarantine the record)
* `numeric_string:F`
* `negative:F`
* `non_integer:F`
* `unknown_field:F`
* `zero_denominator:volume|positions`
* `total_mismatch`: `totalPositions` differs from long + short
* `percentage_sum_off`: the sum is more than 1 away from 100
* `overflow:sum_positions`: `longPositions` + `shortPositions` does not fit in
  int64, so `derived.sum_positions` is null
* `overflow:percentage_sum`: the percentage sum is not finite, so
  `derived.percentage_sum` is null (an infinite sum also raises
  `percentage_sum_off`)

Inspect the data with any JSON tool. For example:

```bash
jq -c '{t:.collected_at, L:.supplied.longPercentage, S:.supplied.shortPercentage, lots:[.supplied.longVolume,.supplied.shortVolume], q:.quality}' goldrec-data/sentiment.jsonl
```

```bash
zcat goldrec-data/$(jq -r .raw_ref goldrec-data/sentiment.jsonl | tail -1) | jq '.symbols[] | select(.name=="XAUUSD")'
```

## 3. Behaviour that matters for data quality

* **Unchanged values are recorded.** Every successful poll is an observation.
  `same_as_previous` marks repeats, and `status.last_value_change_at` tracks
  changes. Identical bodies share one raw object, but their observations stay
  separate.
* **No invented times.** The API supplies no observation time, so
  `provider_time` is `null`. Broker tick time is `time_msc` verbatim (the
  broker server's wall clock, offset unknown), stored next to our UTC
  `received_at`, stamped by the bridge after receiving the event frame and
  before it is queued. This is not a broker timestamp. Account metadata is
  taken from the latest health snapshot when the recorder processes the tick;
  an account transition while a tick is queued can therefore be ambiguous.
* **Sessions.** The client logs in on demand. On `Invalid session.` it tries
  one re-login, and at most one login per 10 min, so an IP-bound or revoked
  session can't loop. The session lives in memory only: each restart costs
  one login.
* **Budget.** Every request is reserved in the ledger, and the ledger is
  fsynced before the request is sent. The window is a rolling 24 h. A
  restart keeps the count. When the budget is spent, polls are recorded as
  `budget_exhausted` and nothing is sent. Read errors stop startup. Damaged
  lines are repaired, never dropped, and each repair is logged once as a WARN
  (`ledger repaired: …` with `kind`, `line`, `bytes`, `charged`, `charged_at`
  and `archive`):
  * A damaged unterminated tail is archived to `ledger.log.torn-*` and
    charged at the current time by the same bound as a damaged completed
    line below. A torn append (at most one partial record) costs one or two;
    disk damage that also lost the final newline costs as much as it would
    one byte earlier.
  * A completed line that is not exactly one record (unparseable bytes, disk
    damage, or a merged line such as `<t2 fragment><t3> login` that a
    pre-Session-6 binary wrote after a crash) is charged
    `max(ceil(bytes/27), embedded timestamps)` times: 27 bytes is the
    shortest record, so this is the most requests the line can hide. The
    charge is timed at the next valid record (append order bounds the lost
    requests) or at a later embedded timestamp; at the current time when no
    valid record follows, the clock stepped back, or the time is in the
    future. So a request is never counted earlier than it was sent, and damage
    older than 24 h costs nothing now. Large damage over-counts on purpose: a
    zeroed 4 KiB block costs 152 requests and can exhaust the budget for up to
    24 h, while broker prices keep recording.
  * The whole file as found is archived to `ledger.log.corrupt-*` (file and
    directory fsynced) before the ledger is rewritten through a temporary
    file, fsync, rename and directory fsync, keeping its mode. A crash before
    the rename can leave a stray `ledger.log.rewrite-*`; the ledger is then
    still as found and is repaired again on the next start. The repaired file
    is clean, so the next start logs nothing.
  * Every open (startup and in-process repair) fsyncs the ledger's directory
    before anything is appended, so a new ledger, or one renamed by a repair
    whose directory fsync failed, cannot lose fsynced reservations with its
    directory entry.
  * **A failed ledger write or fsync at runtime** (disk full, `EFBIG`, `EIO`)
    is recorded as `ledger_error`, not `budget_exhausted`, and nothing is
    sent. Nothing more is appended to the ledger until it is repaired, because
    the failed write may have left a partial record and an append would merge
    two lines. Every later reservation first reopens the ledger and runs the
    startup repair above (the torn tail is archived to `ledger.log.torn-*` and
    charged at the current time). A transient fault therefore costs one poll
    and one or two conservative charges, with no restart and no extra login.
    A missing ledger file is not recreated: that would restore allowance. A
    login refused this way does not start the 10 min re-login wait. In-process repairs are not logged as `ledger repaired` WARNs; the
    `ledger_error`/`ledger_recovered` events and the archive files record them.
  * **Escalation.** The recorder stops (goldrec exits 1, so a supervisor
    restarts it) once the ledger has refused 3 consecutive positioning polls
    or has been unusable for 5 minutes since the first of them, whichever
    comes first: at `-interval 60s` that is the 3rd failed poll, 2 min after
    the first; at `-interval 15m` it is the 2nd.
    Polls that never reach the ledger (`login_throttled`, `no_credentials`)
    neither count nor reset. Under a persistent fault each failed repair
    can leave one more `.torn-*` file: at most two in process and one per
    restart. A restart under the same fault fails in `open ledger` before
    anything is sent.
  * **Operator note.** `status.json` `ledger_error` or a `ledger_error`
    event means positioning is paused (prices keep recording). Check free
    space, quota and the file size limit on the ledger's volume (`-ledger`,
    default `<out>/ledger.log`); the next poll heals by itself once the fault
    clears.
* **Secrets.** The email, password and session go only in the request URL,
  because that is the documented API form. Transport errors are stripped of
  the URL, and messages are redacted, both raw and URL-encoded.
* **Durability.** Attempts, observations and events are fsynced per line.
  Ticks are normally flushed every second; a crash may lose buffered ticks,
  and an operating-system or storage failure can affect durability. A required
  store write failure stops the recorder with an error.
  `DroppedTicks` (the bridge's back-pressure counter, Go-side overflow only)
  goes into events and status. The EA sends only the latest quote per 10 ms
  poll, so ticks between polls and during a disconnect are not delivered and
  nothing counts them. A consumer that needs every tick should treat
  `CopyTicksRange` from the last stored `time_msc` as the record, on
  reconnect and periodically.
  On reopening a JSONL stream, a complete unterminated record is finished; an
  incomplete tail is preserved in a `.torn-*` file before truncation. Completed
  historical lines are not scanned at startup; readers report corruption they
  encounter. Back up both streams, the raw archive and `ledger.log` with its
  `.torn-*` and `.corrupt-*` files.
* **Prices and positioning are separate series.** The instrument label of a
  price feed is `XAUUSD` only when the broker symbol looks like gold. A
  non-gold feed keeps its own name.

## 4. How it was verified (2026-11-04, 2026-12-11)

| check | result |
|---|---|
| Authenticated Myfxbook probe (2026-12-11, `make probe-api`, `session-out/20261211T204225Z`) | **PASS**: `goldrec -source api -once` logged in and fetched one outlook; `attempts` `ok:2`, one XAUUSD observation with `quarantined=0` and quality `[]`, `budget_used=2`. The 15 s sentiment source was not run. |
| `go vet ./... && go test -race -count=1 ./...` | all packages `ok` |
| Adapter tests (`apps/goldrec/myfxbook`) | parsing, quirks (numeric strings, null, NaN/Inf/hex strings, negatives, non-integers, unknown fields, zero denominators, total mismatch), vendor statuses incl. a Cloudflare 403, re-login once then throttle, budget enforcement + restart + torn ledger line + damaged completed ledger lines (merged, corrupt, zeroed; charged, archived, rewritten once) + window expiry, runtime ledger write failures (a real torn append via `RLIMIT_FSIZE` on Linux: `ledger_error`, nothing sent, no append before repair, in-process repair, no re-login wait), secret redaction, no-credentials sends nothing, the captured real error bodies |
| Recorder tests (`apps/goldrec/record`) | replay labelling, repeats kept, quarantine, `raw_ref` resolves to the exact body, failed attempt gives no observation, FakeEA prices + reconnect re-subscribe, wrong broker symbol with candidates, store failure stops the run, shutdown while idle, instrument labels, `ledger_error`/`ledger_recovered` events and `status.ledger_error`, escalation after 3 polls or 5 min (and goldrec exits 1 under a real persistent ledger fault) |
| Checks shown able to fail | 16 injected bugs, each caught by its test and clean after revert. Plus two real defects found in review (price instrument mislabelled; shutdown hang with a wrong symbol), each with a test seen failing before the fix. |
| Vendor reachability (unauthenticated `curl`) | `api/*.json` reachable from this sandbox: HTTP 200, `{"error":true,"message":"Invalid session."}` / `"Required fields missing."`. `www.myfxbook.com/community/outlook/XAUUSD` and `/api` (the docs page): HTTP 403 Cloudflare challenge (not bypassed). |
| Real terminal (`scripts/goldrec-e2e.sh`) | **PASS** with `--broker-symbol EURUSD --min-ticks 1 --restart`: 2 connections, a tick recorded after the restart, positioning replay alongside. The ticks were the cached 2024-08-23 quote with `trade_server_connected:false`. **FAIL (correctly) with XAUUSD:** symbol present (`Gold vs US Dollar`, contract 100), subscribed, but no quote and no history (`CopyRates` error 4401), because the terminal has no account. |

The existing `scripts/e2e.sh` PASS has the same cause: its "tick" is the
cached EURUSD quote, sent once when the EA first polls. It proves the bridge
path, not live market data.

## 5. Capability status and limitations (decision register)

| item | status |
|---|---|
| 15 s positioning capture | **Unresolved source dependency.** The API allowance (2,880 a day, documented) is below 5,760, and the indicator (the 15 s path) has no verified export. goldrec allows a 15 s interval, but the budget then stops requests when it runs out. |
| 60 s paid API pilot | Implemented. The authenticated probe ran on 2026-12-11 (§4); the 60 s pilot run itself is not recorded yet. |
| API field names and semantics | Taken from the handoff's record of the docs (the docs page is now Cloudflare-blocked here). The 2026-12-11 probe parsed one XAUUSD outlook with no quality flags. Unknown or missing fields are flagged, not guessed. Percentage denominators and the volume units are unverified. |
| Session URL-encoding | Sessions containing `%` are decoded once before reuse (an assumption; check on the first real login). |
| Quota window | Treated as a rolling 24 h with every request counted (conservative). Fixed-window and burst rules are unverified. |
| Broker prices | Repository reports an FTMO-Demo live-tick run on 2026-11-05; see the roadmap for its scope. A new XAUUSD live run still requires an available demo account and open market. |
| MT4/MT5 Myfxbook indicator exporter | Not started. It needs the vendor indicator installed and a verified buffer contract. The supplied installer was not run (no authorisation). |
| Website endpoints (`/outlook-data.json`, …) | Not used. The page is behind a Cloudflare challenge, and they are not a documented API. |
| Storage | JSONL plus a gzip raw archive. Deliberately replaceable (SQLite next). No automatic deletion. The ledger file is never compacted (about 120 KB a day at 60 s); it is rewritten only to repair damaged lines. |
| Viewer, exports, Discord, hosting | Not started (out of scope for this step). |

### Credentialed attempt (2026-11-04, cloud sandbox)

An FTMO demo account was tried with its read-only password (never committed or
logged). The terminal took the login, but it bound it to `MetaQuotes-Demo`
(`connection to MetaQuotes-Demo lost`) and never reached a trade server. The
stock terminal has no `FTMO-Demo` entry, and the in-terminal broker search
for "FTMO" did not return from the sandbox. Result: no live XAUUSD ticks.
`scripts/goldrec-e2e.sh --require-live` correctly fails in that state.

Cause, found later: a config login only resolves a server *name* that the
terminal's `config/servers.dat` lists, and the stock file lists MetaQuotes
servers only. The fix is a `servers.dat` that knows the broker (or an
`address:port` server), see §6. Re-run on a machine with normal network
access:

```bash
make session-live
```

## 6. What it takes to go live

1. **Myfxbook credentials.** Done on 2026-12-11 (§4): `-source api -once`
   logged in and recorded one clean XAUUSD observation. Still open: the 60 s
   pilot run and the 15 s source (§5).
2. **A broker account.** Even a demo account works, at a broker whose gold
   symbol you choose. Put `MT5_LOGIN`, `MT5_PASSWORD` and `MT5_SERVER` in
   `.env`. The login is config-only (no UI automation), so the terminal must
   be able to resolve `MT5_SERVER`:
   * a **name** (`FTMO-Demo`) has to be listed in `config/servers.dat`. Copy
     that file from a desktop MT5 that has logged in to the broker once
     (*File → Open Data Folder* → `config/servers.dat`) and add
     `MT5_SERVERS_DAT=/path/to/servers.dat` to `.env`;
   * or set `MT5_SERVER=address:port` and skip `servers.dat`.

   `mt5-state/` keeps the terminal's own copy of `servers.dat` between
   sessions. Measured on FTMO-Demo on 2026-11-05: one manual login (in the
   image, with the read-only password) was enough. After it, config-only
   logins passed `make e2e-live` with `MT5_SERVERS_DAT` unset, from the saved
   file alone. Then run:

   ```bash
   make session-live
   ```

   This runs `goldrec-e2e.sh --require-live`, which passes only on
   `trade_server_connected:true` ticks. It fails at once, naming the fix,
   when the journal shows a fallback to MetaQuotes-Demo or `authorization on
   <MT5_SERVER> failed`.
3. **A host** with stable egress, because the docs say sessions are bound to
   the login IP. Run goldrec under a supervisor, then do a 24 h observation
   run plus a restart/outage exercise.
