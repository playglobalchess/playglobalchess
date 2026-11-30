# Project Status & Infra State

> Living snapshot of where the project actually is. Read this at the start of a fresh session. Update it whenever infra, accounts or the current phase change. The authoritative *plan* is `docs/MASTER-PLAN.md`; this is the *state*. Facts here were checked against the repo and GitHub on the date below; anything not checked says so.

| Field | Value |
|---|---|
| Last updated | 2026-11-30 (main at PR #245) |
| Phase | **P0 foundations, with a first playable game.** G-A (engine) GREEN. The three G-D contract specs are RATIFIED (SPEC-S2-PROTOCOL, SPEC-PE-API-CONTRACT, SPEC-S3-DATA-MODEL). The wire codec is at **v1.3** and runs in Rust, iOS/Android bindings, wasm, Go and the web TS mirror. The game server (X-2) and the first web client (F-01) are merged and play a full game end to end in CI (`web-e2e`). X-3 accounts is specced (RATIFIED) and scaffolded. |
| Next step | **Fix the existing defects before X-3, in the owner's agreed order.** Steps 1 to 4 are merged: engine (#195-#200, #205, #217), game rules and clocks (#206, #208-#212, #214, #215), quick safety fixes (#216, #218, #219, #222) and the transport sharding (#223; its follow-up guard is #224). Step 5 is under way: **GS-8 stage 1 (restart recovery on one node) is built** (#226, #230, #232-#234, #236, #237). **GS-9 build step 1 (the service record: lease, gaps, `service` node) is merged** (#243-#245); next is GS-9 step 2 (clock projection and the proof inside `Decide`, switch off), then steps 3 to 5 (#207), then GS-8 stage 2 (#173 with #98, needs owner decisions D2 to D5), then #187 and #175, then the protocol bump list. X-3 accounts follows the agreed list. |

## What is done

| Area | State |
|---|---|
| Engine (S1, Rust) | GREEN (G-A). Perft corpus and bench run nightly. `Move::from_uci` non-ASCII panic is fixed. Audit defects fixed: en passant respects pins (#195, #119), saturating fullmove and bounded FEN rank parsing (#196, #148), `parse_fen` rejects impossible positions (#197, #120), the flag branch uses the Lichess mating-material rule (#199, #121). G-A scorecard box 9 corrected (#193). |
| Wire codec (ADR-14) | **v1.3 merged** (#161): messages `0x0B-0x0D`, `0x88-0x8A`, events `0x0D-0x11`, `status` enum, the full STATE body with six decode invariants enforced on encode and decode. Golden vectors reproduced byte-for-byte by Rust, Go, wasm; Swift and Kotlin host parity read the v1.3 fields through the bindings. `PROTOCOL.md` carries wire 1.3; the takeback/decline/duplicate-MOVE **behaviour** rows are still in `PROTOCOL-V1.3-TAKEBACK-DRAW-STATE.md` §7 until GS-7 lands. |
| Game server (X-2, Go) | Lifecycle, clock, engine seam, live session, resign/abort/draw, DynamoDB event store, Redis matchmaking and WS transport, plus **GS-7** (#163): one Evolve/Decide reducer, so a live game always equals a rebuild; takeback with consent and clock rewind; draw decline and a 20-ply cooldown; a durable first-clock start (`ClockStarted`); MOVE idempotency with recurring plies; STATE clocks charged to `server_t`. The invariant harness passes with nothing excused. Since then: the Redis claim requires both seekers to still be waiting, so a matched seeker cannot be re-claimed into a second game (#165, #90); every connection has a write pump (64-frame queue, 5 s write deadline, slow consumers are disconnected), so a peer that stops reading cannot stall the opponent or the flag ticker (#166, #91); the pool decides the clock, not the client (interim catalogue `transport.DefaultPools` until X-13, bounded resolver, refused SEEKs logged; #167, #93). **End of game (#169, #170, #172):**
- A finished game still serves STATE. RESYNC of an ended game the user played returns STATE(ENDED) rebuilt from the stream, and a seat that missed GAME_END is pushed it once on its next login (24 h, 100k cap; #102).
- A store error after a write is checked by a strongly consistent, retried re-read of the stream (DynamoDB `Load` now sets `ConsistentRead`). A move that did commit is acked normally, so an ambiguous commit no longer strands the opponent (#89).
- A resent move that ended the game is re-acked with the result, even after the game is dropped (#122). Lookups of games not live here are budgeted at 20 per connection per minute.
- The GAME_END claim can no longer latch (#88). The broadcast runs on a server context, its result comes from the session snapshot (no store read), and a call that does not broadcast releases the claim. The flag ticker repairs an ending that was not broadcast, and if it cannot, it records both seats as having missed it and drops the game. Session, indices and ticker are reclaimed on every ending.

**Clocks and sessions since #199:** the flag ticker retries through store outages (#206) and sleeps until the deadline instead of polling (#212, #182); session lifecycle gaps are closed (#208, #125); a move is charged to its receipt time (#211, #183); the first-move rule follows Lichess (#210, #124); an ambiguous persist is confirmed through the real store and covered per command (#214, #95; #215, #176); the repetition history includes the start position (#205); transport state is sharded and sessions are built outside the registry lock (#223, #174). Rated SEEK is refused unless rated play is enabled, which it is not by default (#218, #179), and daily pools are gone (#219, #178).

**GS-8 stage 1, restart recovery on one node (built, spec in #225):**
- Game ids are time-ordered UUIDv7, the state records the user in each seat, and a user cannot be paired with themselves (#230, #227).
- A live-game index (`user_live_games`, `live_games`, `user_recent_games`) is written in the same DynamoDB transaction as a game's opening and ending (#226, #232).
- `startGame` is the only way a session is built and always arms the deadline ticker. At start the node adopts every live game in the index, retrying while the store is down (#233).
- AUTHENTICATE finds the user's games through the index, shows each missed ending once, and repairs stale rows; a lookup or start that may pass refuses the login with a retryable error (#234).
- Tests: the #203 single-node crash phase kills the session at random writes and checks that nothing acknowledged is lost (#236); a web e2e kills the e2e server mid-game and restarts it on DynamoDB Local, and both players get the game back (#237).
- Limits: one serving node only (multi-node is GS-8 stage 2, #173). Restart downtime is still charged to the player on move, so stage 1 ships only while rated play is off, until GS-9 (#207). There is no IaC for the DynamoDB tables yet (#228). |
| Web client (S4, F-01) | First-playable client (#62, #66) plus the GS-7 web reducer: STATE alone resumes a game (seat, ply, status, result, prompts; #101), draw decline, and a takeback button in unrated games (request, opponent accept/decline), modelled on chess.com. A real-server e2e covers a takeback. **Clocks tick** (#168, #112): the side to move counts down from the last server value, your own move stops your clock at once, GAME_END freezes both, and the running clock is marked by ▶ and "running" text. Display only, anchored at frame arrival (the client sends no PING); it keeps ticking while disconnected because the server keeps charging. The dev pool is now `blitz-5+0`. After every reconnect the client RESYNCs the game it was in (a GAME_END lost on a dropped socket, or a game that ended while away; #169). An `ERROR{INTERNAL}` mid-game ("move not confirmed") triggers a RESYNC instead of a banner, retried with backoff (1, 2, 4, 8 s) until STATE arrives, with a refresh hint after 3 tries (#171). |
| Accounts (X-3) | Spec RATIFIED (#72, #73); contract and data-model amendments applied (#74); pure-Go skeleton scaffolded (#75). Handle syntax is undefined (#134), so handles are not final. Other `services/*` folders exist (rating, anti-cheat, puzzles, content); their state was not re-verified for this update. |
| Mobile | Codec parity only (Swift and Kotlin host runs in CI; device runs are manual). No client app yet. The `mobile` CI job builds the Android parity Gradle modules and compiles no parity tests or bindings (#133). |

## CI (`.github/workflows/ci.yml`)

- **Fail-safe filters (#160, closes #86 and #87).** `services`, `web` and `web-e2e` run on every change except docs and other applications, so a `protocol/` or `engine/` change always runs them. `rest-contract` and `ci-filter-audit` run on every change. Leaf jobs (`engine`, `protocol`, `mobile`, `platform`, `protocol-parity`) keep owner filters. `platform/ci/check_ci_filters.py` enforces the policy.
- **Nightly runs every job** (each gate has a schedule bypass), plus the slow perft corpus and the perf bench.
- `protocol-parity` (macOS, Swift run + Kotlin compile) is a **hard gate**.
- **Security gates (#192), run on every change:** `govulncheck` (both Go modules), `npm-audit` (web runtime deps), `cargo-deny` (advisories and sources, every `Cargo.lock`, policy in `deny.toml`) and `secret-scan` (gitleaks over the full history, policy in `.gitleaks.toml`). CodeQL runs in its own workflow (`codeql.yml`) and is not part of `ci-ok`. Dependabot security updates and GitHub secret scanning with push protection are on. Not covered yet: licence checks (no project licence is decided) and dependency-review on PRs.
- **Required-check design (#117):** one aggregate job, `ci-ok`, needs every other `ci` job and fails on a failure, a cancellation, or a skip its path gate does not justify (`platform/ci/ci_ok.py`). `docs-check` now runs on every PR so `validate-docs` always reports.
- **DynamoDB Local** backs the store integration tests in `services` and, since #237, the restart e2e in `web-e2e`.
- **Known CI gaps (open issues):** `engine-cgo` has no gate (#114); toolchains, images and actions are not pinned (#115); nightly failures are silent (#116); branch protection is designed but not yet applied (#117, `docs/ops/BRANCH-PROTECTION.md`); stub jobs pass by finding nothing (#146).
- **Flaky (closed):** `TestRedis_ConcurrentMutualPairCreatesOneGame`. The 2026-11-10 nightly failed with 2 matches, the #90 race that #165 fixed, and the first nightly after the fix (2026-11-11) was green, so #76 is closed. #76 originally reported 0 matches, which #90 does not obviously explain, so one green night is weak evidence: reopen #76 if a 0-match failure returns.

## Open work (72 open issues on 2026-11-30)

- **GS-8 and GS-9.** GS-8 (#225) is the spec of record: stage 1 built, stage 2 not approved (decisions D2 to D5). GS-9 (#229, clock credit and outage abort for #207) is the spec of record, owner-approved at v0.8; build step 1 is merged (#243 re-checked the citations, #244 the lease and gap store, #245 the `service` node); nothing reads the snapshot yet, so there is no behaviour change. Steps 2 to 5 are not built.
- **One live game per user (#105).** Built as the Lichess rule: a SEEK is refused while the user is on the move in a live game or moved less than 15 s ago, one pending seek per user (a new SEEK replaces it, a closing connection cancels its own), and frames fan out to every connection of a user with a cap of 8 (#240, #241, #242). #105 stays open for the distinct error code, which waits for the protocol bump (#130). Open questions Q-MM7 and Q-MM8 were decided in GS-5 section 3.5.
- **Game server:** #98 and #173 stay open until GS-8 stage 2 and its #203 multi-node phase pass. Also open: #207 (outage credit, GS-9), #224 (guard against node-wide scans on hot paths), #235 (bound the AUTHENTICATE index reads, drop poison `live_games` rows at adoption), #92 (no per-connection frame ordering; GAME_END can overtake MOVE_ACCEPTED), #228 (no IaC for the DynamoDB tables).
- **Protocol:** #105 (one live game per user is not enforced; needs an owner decision), #104 (no rate limit, connection cap, auth timeout or heartbeat), #131 (`MATCHED.opponent` carries the user id, not the handle), #150 (codec test gaps).
- **Web:** low-time warnings and clock announcements are #142; the WEB-F01 DoD checkbox is #136.
- **Docs:** this file is #231.
- Counts by label (72 open): game-server 12, protocol 16, web 17, ci 6, specs 6, accounts 3, mobile 1, accessibility 2; 17 are `spec-first`; by severity 12 high, 34 medium, 14 low.

## Accounts & infra (external, not in git)

| Thing | State |
|---|---|
| Domain | `playglobalchess.com` at **Cloudflare** (DNS authoritative). |
| Email | Zoho Mail, **India data center** (`.zoho.in`). Primary mailbox `chess@playglobalchess.com`. MX = `mx.zoho.in`/`mx2`/`mx3`. DKIM/DMARC and aliases/groups per `email-domain-setup.md` were still to finish (not re-checked). |
| GitHub org | `playglobalchess`, owned by `playglobalchess-admin`. A personal account `geniiashu-chessarena` also has CLI auth on this machine. |
| Repo | `playglobalchess/playglobalchess`, PUBLIC (since 2026-11-26), default branch `main`. PRs are squash-merged. |
| Teams | 10 created: engine, realtime, platform-team, platform-eng, web, mobile, trust-safety, learn-content, community, architecture. |
| Branch protection | **NOT applied yet** (#117). The repo is public, so rulesets are available. The ruleset (`.github/rulesets/main.json`) and the required checks (`ci-ok`, `validate-docs`) are committed; applying it is the owner's call, see `docs/ops/BRANCH-PROTECTION.md`. Until then `main` is protected by convention, the Kiro Crew policy and the preToolUse guard hook. |
| Production data | None exists. Wire and event-format changes need no migration (owner decision Q-V3, 2026-11-09). |

## Decisions locked (details in MASTER-PLAN ADRs)
ADR-1 Glicko-2 per pool · ADR-2 anti-cheat in-house · ADR-3 N-seat container · ADR-4 variant rules pinned · ADR-5 1-52 numbering · ADR-6 global launch, COPPA as needed · ADR-7 i18n-ready P0 · ADR-8 freemium · ADR-9 native + shared Rust core · ADR-10 Postgres + event store + Redis + columnar, WS binary · ADR-11 Rust engine · ADR-12 Go services · ADR-14 one wire codec · ADR-15 uniform Go-Rust cgo C-ABI · ADR-17 RESYNC and DRAW_OFFERED · ADR-18 `MOVE_ACCEPTED` carries `uci` · **ADR-19 takeback consent, draw decline, `ClockStarted`, full STATE (DECIDED 2026-11-09 on the owner's attestation that S2, S4, PE, S6 and the architecture group approved).**

## Outstanding owner/human actions (not buildable by Kiro)
1. Apply the branch ruleset (`docs/ops/BRANCH-PROTECTION.md`), then turn on CODEOWNERS enforcement once the teams have members (#117).
2. Finish Zoho DKIM/DMARC and create aliases/groups (`email-domain-setup.md`).
3. Approve each spec before Kiro implements it (spec-first). GS-7, GS-8 stage 1 and GS-9 v0.8 are approved. Still open: GS-8 stage 2 decisions D2 to D5 (#173), one live game per user (#105), the IaC tool for the DynamoDB tables (#228), and the X-3 handle spec (#134) before sign-up work.
4. Legal: confirm per-market compliance specifics before G-F (ADR-6).
5. Open items OPEN-1/2/3/7/8 (lesson taxonomy, community "others", bot personalities, tools list, shop scope): answer when Kiro reaches those modules.

## Working agreements worth remembering
- A PR that finishes a milestone (a spec step, a gate, a closed issue cluster, a spec merged as the record) updates this file in the same PR, citing the PR or issue for each claim. Adopted 2026-11-30 after 18 merged PRs went unrecorded (#231).
- Do not write `fixes #N` in a PR body for work the PR does not do. GitHub closes the issue on merge (this closed #84 early on #161 and was reopened).
- Kiro decides per PR whether an independent review is needed, and states the call and the reason in the PR. Review (one round, context-free reviewer) when a bug would hurt players or data and tests cannot fully reproduce the failure: concurrency, trust boundaries, protocol and state-machine changes. Skip it for small, well-tested, cheap-to-fix changes. Fix real findings, push back with evidence on the rest, then stop. Skipping reviews to save cost only moves the review to the owner (the #165-#167 findings came from owner review). If the reviewer cannot start (low host memory), say so and retry rather than presenting a self-review as independent: on #172 the independent round found two bugs the self-review missed.
