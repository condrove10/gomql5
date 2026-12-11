# Status

## Current

| Task | Stage | Mode | Ultracode | Updated |
|---|---|---|---|---|
| NATS bridge (EA ws/tcp + Go nats.go) | Build: T4 gap round 2 (uncommitted WIP, cut by usage limit) -> verify, challenge, merge T1-T4; then F1-F4, N8-N10 | ATTENDED | On | 2026-12-11 |
| CODEX session-6 review: diff + claim parity | Done | ATTENDED | Off | 2026-12-10 |
| Live E2E hardening | Finish (prior session) | AFK | Harness on | 2026-11-05 |

## Worktrees

```mermaid
gitGraph
  commit id: "d638bd2 main"
  branch "feat/nats-bridge"
  commit id: "67d9430 merge nats-go + nats-ea"
  commit id: "f0d371d status"
  branch "test/t1"
  commit id: "c86377e T1"
  checkout "feat/nats-bridge"
  branch "test/t2"
  commit id: "e071cb4 T2"
  checkout "feat/nats-bridge"
  branch "test/t3"
  commit id: "41113d5 T3"
  checkout "feat/nats-bridge"
  branch "test/t4"
  commit id: "10eb460 T4"
```

| Worktree path | Branch | Task | Stage | Last commit | Next step | Tier |
|---|---|---|---|---|---|---|
| /home/condrove10/github/gomql5 | feat/nats-bridge (local only) | NATS bridge | Build | f0d371d tooling: status after merging Go and EA NATS sides | merge test/t1-t4 | top |
| /home/condrove10/github/gomql5/.claude/worktrees/wf_371fc187-cca-1 | test/t1 | T1 | Challenge | c86377e client: NATS lifecycle gap tests and ErrClosed for calls cut by close | challenge | cheap+top |
| /home/condrove10/github/gomql5/.claude/worktrees/wf_371fc187-cca-2 | test/t2 | T2 | Challenge | e071cb4 client: pin node isolation under the shipped nats.conf | challenge | cheap+top |
| /home/condrove10/github/gomql5/.claude/worktrees/wf_371fc187-cca-3 | test/t3 | T3 | Challenge | 41113d5 ea: fakenats lifecycle scenarios for discover, bye, oversized events, a silent server and EA inputs | challenge | cheap+top |
| /home/condrove10/github/gomql5/.claude/worktrees/t4 | test/t4 | T4 | Build (gap 2 WIP) | 10eb460 tooling: e2e.sh --check large,reconnect runs the compiled EA through a NATS restart and a 5 MB response | verify + commit gap-2 WIP | top |
| /home/condrove10/github/gomql5-nats-go | feat/nats-go | N2-N4 | Merged | d4b2c59 examples: -transport nats and -nats-url for examples/basic | - | - |
| /home/condrove10/github/gomql5-nats-ea | feat/nats-ea | N5-N7 | Merged | 9bc02aa ea: nats.conf and entrypoint presets for the NATS transport | - | - |

## Tasks

| Number | Task | File or symbol | Check | Tier | State |
|---|---|---|---|---|---|
| N1 | Protocol: NATS transport section (subjects, hello/discovery, liveness, errors) | `docs/protocol.md` | review; FakeEA tests encode it | top | Done |
| N2 | Go transport seam: `Terminal` over a transport interface, direct TCP unchanged | `mt5/server.go` | existing tests green, race | top | Done (merged 67d9430) |
| N3 | Go NATS side in subpackage (core `mt5` stays dependency-free) | `mt5/natsbridge` (new), nats.go v1.56.0 | embedded nats-server tests | top | Done (merged 67d9430) |
| N4 | FakeEA over NATS | `mt5/mt5test` | each test fails first | top | Done (merged 67d9430) |
| N5 | MQL5 WebSocket client (RFC 6455, masked binary, ping/pong/close, no compression) | `mql5/Include/GoBridge/Ws.mqh` (new) | MetaEditor compile 0 errors; e2e | top | Done (merged 67d9430) |
| N6 | MQL5 NATS client (INFO/CONNECT/PING/PONG/SUB/PUB/MSG/-ERR), ws then nats:// fallback | `mql5/Include/GoBridge/Nats.mqh` (new) | e2e nats-ws and forced fallback | top | Done (merged 67d9430) |
| N7 | EA transport input `direct` / `nats`, node id, publish events | `GoBridge.mq5` | e2e all transports | top | Done (merged 67d9430) |
| N8 | nats-server service + config (ws listener, auth), copy new .mqh, allow-list NATS host | `docker-compose.yml`, `docker/nats/`, `entrypoint.sh` | e2e | cheap | Planned |
| N9 | e2e: `--transport direct|nats-ws|nats-tcp` | `scripts/e2e.sh`, shell tests | stub tests fail first; real PASS lines | top | Planned |
| N10 | Docs and maps | README, `docs/docker.md`, ROADMAP, `.claude/maps` | anchors one hit | cheap | Planned |
| T1 | Go fault tests: natsbridge + NATS FakeEA on embedded nats-server (server restart, slow consumer/drops, oversized payload, malformed hello, duplicate session, permission -ERR, discover race) | `mt5/natsbridge`, `mt5/mt5test` | each fails first; race x20 | top | Approved |
| T2 | Wire-conformance fake EA in Go: raw RFC 6455 masked frames + raw NATS text (no nats.go), byte-for-byte what Ws.mqh/Nats.mqh send, against embedded server and `docker/nats/nats.conf` (ws listener, users, permissions, 32 MiB) | `mt5/mt5test` (new) | fails on a broken frame/permission | top | Approved |
| T3 | Scripted fake NATS server (Go, TCP + WS) the REAL compiled EA connects to in the container: split frames, partial MSG, server PING, -ERR, close, ws upgrade refused -> nats-tcp fallback | `tools/fakenats` (new), `docker/mt5/test` | real EA log + assertions; each fault shown | top | Approved |
| T4 | e2e: `scripts/e2e.sh --transport direct,nats-ws,nats-tcp` real terminal | `scripts/e2e.sh` | PASS line per transport | top | Approved |
| T4g2 | Critic-2 gaps: EA node change at runtime, Go restart while EA runs, two Go clients on one EA (e2eprobe checks + modelEA) | `tools/e2eprobe` | fail-first per check; real e2e --check | top | WIP (uncommitted, 2026-12-11) |
| M1 | Challenge (Haiku robustness + Opus coverage), fix, merge test/t1-t4 into feat/nats-bridge | 4 branches | make check, shell tests, e2e all transports | cheap+top | Planned |
| F1 (2a) | Per-node NATS users: EA may only use `gomql5.<node>.*` | `docker/nats/nats.conf`, entrypoint presets, `docs/protocol.md`, TestWireNodeIsolation | isolation subtests fail first, then pass; e2e nats-ws/tcp | top | Planned |
| F2 (2b) | Hello carries `heartbeat_ms`; Go timeout = 3 x heartbeat_ms | `GoBridge.mq5`, `protocol.Hello`, `natsbridge`, `mt5test`, `docs/protocol.md` | FakeEA 5000/10000 ms test fails first; e2e | top | Planned |
| F3 (2c) | EA clears tick subscriptions on discover; one controlling client documented | `GoBridge.mq5` (discover handler), `docs/protocol.md`, e2eprobe restart/clients checks | modelEA + real e2e --check | top | Planned |
| F4 (2d) | Direct mode: response > MAX_FRAME gets an error reply | `GoBridge.mq5` dispatch / SendFrame | e2e --check large (direct) fails first | top | Planned |
| C1-C4 | Symbol retry, health poll, server_time, -check-live | `apps/goldrec/record/` | FakeEA tests, injected bugs | top, cheap (C3) | Done |
| C5-C11, C16 | Live classifier, reasons, preflight, state promotion, title | `scripts/goldrec-e2e.sh` | Stub tests, injected bugs, real runs | top, cheap (C7, C10, C11) | Done |
| C12-C14 | No silent skip, .env lint, state status | `scripts/session.sh`, `scripts/envlint.sh`, `Makefile` | Shell tests, injected bugs | cheap | Done |
| C15 | Docs | `README.md`, `docs/*.md` | Login absent from the tree | cheap | Done |
| Review 1-6 | Findings from the squashed review | `scripts/goldrec-e2e.sh`, `scripts/session.sh` | Test failed first, then passes | cheap | Done |
| R1 | Apply CODEX zip, LF-normalized | 25 files, `015768c` | diff --stat = ignore-cr stat (+644/-150 tracked) | top | Done |
| R2 | Sweep changed symbols | `.claude/sweeps/<area>.md` | gopls index non-empty | cheap | Done (4 Go areas indexed; shell via shellcheck + git grep) |
| R3 | Review + claim parity C1-C12 | squashed diff 536ec8f..015768c | 2 skeptics per finding; mutation per claim | top | Done: 7 fixes (R1-R7), 11 nits, C10/C12 partial |
| R4 | Gate on CODEX tree | vet, test -race, shell tests, e2e, goldrec-e2e | logs in `.claude/outputs/` | top | Done: check PASS, e2e PASS, goldrec-e2e PASS, shell 1 regression (R1) |
| R5 | Fix R1-R4 (patches, workflow wf_85e5a255-ef1) | bacc51f, 1836f78 | test fails first, then passes; independent re-check | top/cheap | Done |
| R5b | R5/R6 scenario write-ups | `.claude/outputs/R5-scenario.md`, `R6-scenario.md` | real reproductions | top | Done; user to choose repair option |
| R5c | R7 + nits on staging | `staging/codex-nits` | check, shell, fuzz 30s, mt5 x30 race, e2e, goldrec-e2e PASS; final review: 0 important, 5 nits fixed | per task | Done; merge pending user |
| R8 | R5 option C + R6 option B | bd988f4, edfe012, e6f0186, 8e52b83 | fail-first per test; 3-lens Opus review (2 confirmed, fixed); make check, make shell, fuzz 30s, goldrec-e2e PASS | top | Done |
| R6 | Merge into local `e2e/live-hardening`, create local `main` | merge commit | make check PASS, make shell PASS, goldrec-e2e PASS | top | Done |
| Open | Myfxbook (no credentials), `examples/basic -trade` (needs the master password) | `docs/ROADMAP.md` | Not run | - | Not started |

## Decisions

| Date | Decision | Reason | By |
|---|---|---|---|
| 2026-11-05 | Route to FTMO-Demo: one manual login in the image | The login saved a working `servers.dat` | User |
| 2026-11-05 | `git init` here, baseline on `main`, work on `e2e/hardening` | No clone was given; nothing runs without git | AFK |
| 2026-11-05 | Login masked before the first commit | Never enters history | AFK |
| 2026-11-05 | D2 = BTCUSD | Exists on FTMO-Demo (E6) and is the Makefile default | AFK |
| 2026-11-05 | D3 = no real login with bad credentials | Lockout policy unknown | AFK |
| 2026-11-05 | Rc 31 fires on any live title without `Read Only` | Section 12 confirmed the title under the read-only password | AFK |
| 2026-11-05 | Terminal-running refusal only for host-network containers | A bridged terminal cannot reach the port on 127.0.0.1 | AFK |
| 2026-11-05 | Host capture: TCP headers of all port 443 traffic on eth0 | Test terminals share the host network; a filter by terminal is impossible | AFK |
| 2026-11-05 | Do not run `make clean-docker` | Prunes the whole host | Agent choice, reported |
| 2026-11-05 | `.env` holds the read-only password only | `scripts/session.sh` asks for it | Agent choice, reported |

| 2026-12-02 | Review on `review/codex-session6` from `origin/e2e/live-hardening` (536ec8f), no fetch | User: branch not moved | User |
| 2026-12-02 | Strip CRLF from CODEX files; keep base `servers.dat.verified` | Repo is LF; zip binary was LF->CRLF corrupted | User (LF), agent (binary) |
| 2026-12-02 | Findings written up only; fixes and merge to `e2e/live-hardening` decided later; no `main` exists | User | User |
| 2026-12-02 | Run e2e + goldrec-e2e (EURUSD) in addition to vet/race/shell | User: "run" | User |
| 2026-12-02 | Fix R1-R4 on `review/codex-session6`, then merge into local `e2e/live-hardening` | Answer 1 | User |
| 2026-12-02 | R5/R6: repair (self-heal) preferred; scenario write-up with real examples first | Answer 2 | User |
| 2026-12-02 | R7 + nits as patches on `staging/codex-nits` (own worktree), tested and reviewed, not merged | Answer 3 | User |
| 2026-12-02 | Create local `main` at merged `e2e/live-hardening`; upstream handled later with the user | Answer 4 | User (tip choice: agent) |
| 2026-12-03 | Merge staging; implement R5 option C and R6 option B | "yes and go ahead" | User |
| 2026-12-03 | R5 escalation: 3 consecutive failed polls OR 5 min unusable, whichever first; named constants, no flag | User did not choose; restart is cheap and runs the repair | Agent choice, reported |
| 2026-12-10 | Delete every branch with no commits outside `main` (local + origin), remove worktrees, scratch copies and `gomql5/mt5:local` | User: "cleanup, get rid of the other branches" | User |
| 2026-12-02 | Commits use repo committer identity via `-c user.*` (no git identity configured) | Host has no global identity | Agent choice, reported |
| 2026-12-10 | Recommended options: embedded nats-server in Go tests; core NATS ticks (JetStream later); node = InpNode, else login, else `default` | "go-ahead following recommended" | User |
| 2026-12-10 | Test plan T1-T4 all; T2 in CI on embedded server; T3/T4 failures fixed in the same workflow and re-checked; ultracode on, ATTENDED | "go-ahead following up with recommended" | User |
| 2026-12-10 | Own MIT WebSocket client in `mql5/Include/GoBridge`; fallback nats:// TCP; keep direct bridge; push main | Answers 1-4 | User |
| 2026-12-11 | Resume scope (a): verify+commit T4 gap-2 WIP, challenge all branches, fix, merge test/t1-t4 into feat/nats-bridge, then N8-N10 | Answer 1 | User |
| 2026-12-11 | Fix 2a per-node NATS users, 2b heartbeat_ms in hello, 2c clear subs on discover (fallback if impossible: EA challenges Go, drops streams after repeated misses), 2d direct-mode error reply | Answer 2 | User |
| 2026-12-11 | Real terminal runs permitted (serialized, containers prefixed per test) | Answer 3 | User |
| 2026-12-11 | Tiers: Haiku 5.5 (always effort high) for sweeps, gates, log reduction, robustness challenge, exact fixes, maps/status; Opus 5.5 high for design, MQL5/protocol, coverage challenge, critic, final review; Haiku step failing its check twice reruns on Opus | Answer 4 | User |
| 2026-12-11 | Previous `gap:T4` failure = 5-hour usage limit, not a bug; no Fable escalation | Journal of wf_88cb416a-29b | Agent, reported |
| 2026-12-11 | Removed stray `e2eprobe` build output; `/e2eprobe` ignored | Answer 5 | User |

## Assumptions

- The proposal's "the plan" is §5 and §8 of `.claude/outputs/live-e2e-proposal.md`.
- The proposed map areas are accepted, because no reply changed them.
- `advanced_start.html` is the user's: left in place and excluded through `.git/info/exclude`.
- `gomql5-vnc` stays on its original image; recording and the user's session take priority over refreshing it.
