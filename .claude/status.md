# Status

## Current

| Task | Stage | Mode | Ultracode | Updated |
|---|---|---|---|---|
| NATS bridge (EA ws/tcp + Go nats.go) | Gate: live-account NATS e2e merged (b6eb8b7), make session all PASS; Build: goldrec NATS (G1-G4) + NATS default everywhere (D1-D2) | ATTENDED | On | 2026-12-11 |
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
| /home/condrove10/github/gomql5 | feat/nats-bridge (local only) | NATS bridge | Finish | 80f8967 maps: NATS transport in the area maps | user: push/PR decision | top |
| /home/condrove10/github/gomql5/.claude/worktrees/wf_371fc187-cca-1 | test/t1 | T1 | Merged | 558f370 client: pin both subDenied guards and fix a lifecycle failure message | - | - |
| /home/condrove10/github/gomql5/.claude/worktrees/wf_371fc187-cca-2 | test/t2 | T2 | Merged | 3adb1e9 client: build wire EA replies and events from the EA source, test decoder limits | - | - |
| /home/condrove10/github/gomql5/.claude/worktrees/wf_371fc187-cca-3 | test/t3 | T3 | Merged | ecb8309 ea: fakenats checks tested without a terminal, heartbeat hellos checked, usage errors before docker | - | - |
| /home/condrove10/github/gomql5/.claude/worktrees/t4 | test/t4 | T4 | Merged | 0663e3e tooling: e2eprobe clients and restart time the discover reply against the heartbeat | - | - |
| /home/condrove10/github/gomql5/.claude/worktrees/fix-f12 | fix/f12 | F1+F2 | Merged | b8dff19 nats: reserve node ids hello and bye; warn on a present heartbeat_ms 0 | - | - |
| /home/condrove10/github/gomql5/.claude/worktrees/fix-f3 | fix/f3 | F3 | Merged | d988e51 tooling: discover and a request behind it in wire order; global discover documented | - | - |
| /home/condrove10/github/gomql5/.claude/worktrees/fix-f4 | fix/f4 | F4 | Merged | aaea116 tests: pin the F4 refusal block, the MAX_FRAME boundary and the refused ping | - | - |
| /home/condrove10/github/gomql5/.claude/worktrees/fix-f56 | fix/f56 | F5+F6 | Merged | 0eb42b2 client: pin that NewServer failures and Server.Close remove the status listener | - | - |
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
| N8 | nats-server service + config (ws listener, auth), copy new .mqh, allow-list NATS host | `docker-compose.yml`, `docker/nats/`, `entrypoint.sh` | e2e | cheap | Done (N8-N10 row) |
| N9 | e2e: `--transport direct|nats-ws|nats-tcp` | `scripts/e2e.sh`, shell tests | stub tests fail first; real PASS lines | top | Done (T4) |
| N10 | Docs and maps | README, `docs/docker.md`, ROADMAP, `.claude/maps` | anchors one hit | cheap | Done (N8-N10 row) |
| T1 | Go fault tests: natsbridge + NATS FakeEA on embedded nats-server (server restart, slow consumer/drops, oversized payload, malformed hello, duplicate session, permission -ERR, discover race) | `mt5/natsbridge`, `mt5/mt5test` | each fails first; race x20 | top | Done |
| T2 | Wire-conformance fake EA in Go: raw RFC 6455 masked frames + raw NATS text (no nats.go), byte-for-byte what Ws.mqh/Nats.mqh send, against embedded server and `docker/nats/nats.conf` (ws listener, users, permissions, 32 MiB) | `mt5/mt5test` (new) | fails on a broken frame/permission | top | Done |
| T3 | Scripted fake NATS server (Go, TCP + WS) the REAL compiled EA connects to in the container: split frames, partial MSG, server PING, -ERR, close, ws upgrade refused -> nats-tcp fallback | `tools/fakenats` (new), `docker/mt5/test` | real EA log + assertions; each fault shown | top | Done |
| T4 | e2e: `scripts/e2e.sh --transport direct,nats-ws,nats-tcp` real terminal | `scripts/e2e.sh` | PASS line per transport | top | Done |
| T4g2 | Critic-2 gaps: EA node change at runtime, Go restart while EA runs, two Go clients on one EA (e2eprobe checks + modelEA) | `tools/e2eprobe` | fail-first per check; real e2e --check | top | Done (684055f, fixes 77e631f, 0663e3e) |
| M1 | Challenge (Haiku robustness + Opus coverage), fix, merge test/t1-t4 into feat/nats-bridge | merges 1b3407a..873a2bd; gate fixes acaec3c (noexec TMPDIR), 83e1f4f (EA: Ws.mqh close code read before echo) | make check PASS; shell 24/24; e2e direct, nats-ws, nats-tcp x tick,large,clients,restart,node,reconnect PASS; fakenats 29 ok + w,n,v ok; race x20 | cheap+top | Done (race x20: 6 packages ok, 0 FAIL) |
| F1 (2a) | Per-node NATS users; hello/bye move to node-scoped subjects `gomql5.hello.<node>` / `gomql5.bye.<node>`, Go drops a body whose node differs from the subject token | `docker/nats/nats.conf`, `entrypoint.sh` presets, `GoBridge.mq5` PublishHello/bye, `natsbridge` SubjectHello/Bye, `mt5test` NATSFakeEA + WireEA, `tools/fakenats`, `docs/protocol.md` Auth | TestWireNodeIsolation first two subtests flip (fail first on today's conf); forged hello on other node dropped; e2e nats-ws/tcp | top (docs cheap) | Done |
| F2 (2b) | Hello `heartbeat_ms` (int, optional); per-peer timeout = explicit Config.HeartbeatTimeout, else 3 x heartbeat_ms, else 6 s | `protocol.Hello`, `natsbridge` onHello/peer timer, `GoBridge.mq5` PublishHello, `mt5test`, fakenats, `docs/protocol.md` | unskip TestEAHeartbeatAboveDefaultTimeout (fails first); WireEA source parity; e2e | top (docs cheap) | Done |
| F3 (2c) | EA clears g_subs/g_sub_last on discover, then hello; docs: one controlling Go process, resubscribe after Accept | `GoBridge.mq5` discover branch, e2eprobe clients/restart pins + model rows, fakenats discover scenario, `docs/protocol.md` | model mResetOnDiscover becomes the correct row; real e2e --check restart,clients fail first on today's EA | top (pin flips cheap) | Done |
| F4 (2d) | Direct mode: oversize response -> ErrorJson(id,E_FAIL,"response too large") | `GoBridge.mq5` HandleMessage SendFrame, `docs/protocol.md`, `docs/TESTING.md` | e2e --check large direct fails fast (not 30 s); fails first on today's EA | top (docs cheap) | Done |
| F5 | Server watches nc CLOSED: Accept returns ErrServerClosed (wrapping nats.ErrConnectionClosed), live Terminals fail with ErrClosed | `natsbridge` NewServer/Accept | unskip TestAcceptReturnsWhenConnCloses (fails first) | top | Done |
| F6 | Heartbeat-failed close wraps ErrClosed (`%w: %w`) | `mt5/server.go` pingLoop | unskip TestNATSOutageLongerThanPingInterval (fails first); direct tests unchanged | cheap (exact) | Done |
| R | Opus review of squashed diff F1-F6 (1 important = gate gap, fixed by run; 2 nits fixed ea2aa28, 36f071f); full gate; maps | feat/nats-bridge | make check, shell 24, e2e direct/nats-ws/nats-tcp all checks, fakenats 29 + w/n/v, 197 anchors | top + cheap | Done |
| N8-N10 | compose NATS service review (no mismatch), e2e transports (T4), docs + maps | 51112c3, 80f8967 | anchors one hit | cheap | Done |
| L1 | Live-account support for NATS in e2e.sh (--account, scripts/lib/live.sh, e2eprobe -live, read-only guard L3 rc 31 on the title mode segment) | `scripts/e2e.sh`, `scripts/lib/live.sh`, `tools/e2eprobe` | 160 stub checks fail-first; live: PASS nats-ws, PASS nats-tcp (FTMO-Demo, BTCUSD, Read Only) | top + cheap | Done (merged b6eb8b7) |
| L2 | session fuzz lists tracked fuzz tests only | `scripts/session.sh` | fuzz FAIL with nested worktrees -> PASS | top | Done (8088a55) |
| L3 | Myfxbook authenticated probe | `make probe-api` | PASS: login + outlook, XAUUSD 51/49, budget_used=2 | - | Done (docs pending) |
| G1 | record.Config.Server -> Accept-only interface; NATS recorder tests on embedded nats-server | `apps/goldrec/record` | fail-first NATSFakeEA tests | top | Approved |
| G2 | goldrec -transport direct|nats, -nats-url, NATS_GO_USER/PASS | `apps/goldrec/main.go` | flag tests fail-first | top | Approved |
| G3 | goldrec-e2e.sh --transport; shared scripts/lib/nats.sh | `scripts/goldrec-e2e.sh`, `scripts/e2e.sh` | stub tests; real nats-ws/tcp no account + --require-live | top + cheap | Approved |
| G4 | Docs + maps (apps.md stale mustServer) | `docs/goldrec.md`, README, `.claude/maps/apps.md` | anchors one hit | cheap | Approved |
| D1 | NATS default: EA InpTransport, entrypoint GOBRIDGE_TRANSPORT, compose base = NATS + docker-compose.direct.yml overlay, examples/basic + e2eprobe -transport default | `GoBridge.mq5`, `entrypoint.sh`, compose files, `examples/basic`, `tools/e2eprobe` | stub tests fail-first; MetaEditor compile; e2e --compose both | top | Approved |
| D2 | Script/session defaults: e2e.sh + goldrec-e2e.sh default nats-ws; session runs NATS e2e, goldrec NATS, live NATS steps (direct kept) | `scripts/*.sh`, `Makefile` | stub tests; make session | top + cheap | Approved |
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
| 2026-12-11 | F1 per-node users via nats-server permission templates if v2.15.3 supports them for config users (verify in source), else generated per-node user include | Answer 1 (a) | User |
| 2026-12-11 | F1 moves hello/bye to `gomql5.hello.<node>` / `gomql5.bye.<node>`; older NATS EAs incompatible | Answer 2 | User |
| 2026-12-11 | F5 and F6 added; build F1-F6 | Answer 3 | User |
| 2026-12-11 | F1+F2 one branch (both change the hello), F3, F4, F5+F6 parallel worktrees under .claude/worktrees/fix-*; terminal steps serialized | Overlap in PublishHello/natsbridge hello | Agent, reported |
| 2026-12-12 | goldrec NATS live run and e2e-live-nats join default `make session` | Answer 1 | User |
| 2026-12-12 | NATS is the default and preferred transport everywhere (EA input, entrypoint, compose base, examples/basic, e2eprobe, goldrec, e2e.sh, goldrec-e2e.sh, session, docs); direct stays supported and tested as opt-in (compose overlay docker-compose.direct.yml) | Answer 2 ("NATS default and preferred everywhere") | User (direct kept: agent, reported) |

## Assumptions

- The proposal's "the plan" is §5 and §8 of `.claude/outputs/live-e2e-proposal.md`.
- The proposed map areas are accepted, because no reply changed them.
- `advanced_start.html` is the user's: left in place and excluded through `.git/info/exclude`.
- `gomql5-vnc` stays on its original image; recording and the user's session take priority over refreshing it.
