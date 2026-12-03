# Status

## Current

| Task | Stage | Mode | Ultracode | Updated |
|---|---|---|---|---|
| CODEX session-6 review: diff + claim parity | Done: R1-R7, nits, R5 option C, R6 option B merged into local `main` | ATTENDED | On | 2026-12-03 |
| Live E2E hardening | Finish (prior session) | AFK | Harness on | 2026-11-05 |

## Worktrees

```mermaid
gitGraph
  commit id: "7f80b85"
  branch "e2e/live-hardening"
  commit id: "536ec8f (30 commits)"
  branch "review/codex-session6"
  commit id: "015768c codex as delivered"
  commit id: "7acef5f status"
  commit id: "bacc51f R4"
  commit id: "1836f78 R1-R3"
  checkout "e2e/live-hardening"
  merge "review/codex-session6"
  branch main
```

| Worktree path | Branch | Task | Stage | Last commit | Next step | Tier |
|---|---|---|---|---|---|---|
| /home/condrove10/github/gomql5 | claude/blissful-pascal-1g9ubj | (default branch, untouched) | - | 7f80b85 Merge pull request #8 | - | - |
| /home/condrove10/github/gomql5-codex-review | e2e/live-hardening (local; `review/codex-session6` merged at 1836f78) | CODEX review | Merged | merge commit (this one) | Staging nits on `staging/codex-nits` | top |
| (no worktree) | main (local, = e2e/live-hardening, no upstream) | - | Created | 7a5057a | User sets upstream | - |
| /home/condrove10/github/gomql5-staging | staging/codex-nits | R7 + nits | Merged (a76f66c) | cd695f4 | - | top |
| /home/condrove10/github/gomql5-ledger | fix/ledger-repair | R5 + R6 | Merged | 8e52b83 maps: ledger repair symbols | User sets upstream for main | top |

Prior-session worktrees (`../gomql5-claude-blissful-pascal-1g9ubj*`) are not on this host; git wins.

## Tasks

| Number | Task | File or symbol | Check | Tier | State |
|---|---|---|---|---|---|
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
| 2026-12-02 | Commits use repo committer identity via `-c user.*` (no git identity configured) | Host has no global identity | Agent choice, reported |

## Assumptions

- The proposal's "the plan" is §5 and §8 of `.claude/outputs/live-e2e-proposal.md`.
- The proposed map areas are accepted, because no reply changed them.
- `advanced_start.html` is the user's: left in place and excluded through `.git/info/exclude`.
- `gomql5-vnc` stays on its original image; recording and the user's session take priority over refreshing it.
