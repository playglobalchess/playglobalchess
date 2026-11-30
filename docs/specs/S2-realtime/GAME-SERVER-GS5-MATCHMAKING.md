# Game-server GS-5 — matchmaking (implementation spec slice)

| Field | Value |
|---|---|
| Spec ID | SPEC-S2-GAME-SERVER-GS5 (implementation slice of SPEC-S2-GAME-SERVER §3.4) |
| Owner | S2 Real-time |
| Status | REVIEW |
| Version | 0.2 |
| Last updated | 2026-11-30 |
| Implements (master IDs) | X-2, F-01.3 (matchmaking), ADR-10 (Redis = ephemeral), ADR-12 |
| Depends on | SPEC-S2-GAME-SERVER (RATIFIED §3.4); GS-4 (the durable `game.EventStore` the created stream is written to, PR #47); the codec seam (`ClientMsg::Seek`, `ServerMsg::Matched`, `GameCreated`/`PlayerJoined` events — all frozen in `protocol/`) |
| Gates it feeds | Creates the `GameCreated`+`PlayerJoined` stream the live session (GS-3) folds. A hard prerequisite for the F-01 vertical slice; makes no lettered gate green by itself. |

> **Implementation slice of an already-ratified behavior.** SPEC-S2-GAME-SERVER
> §3.4 already DECIDED the matchmaking *model* (a Redis sorted-set seek pool keyed
> by rating, closest-rating pairing over a widening window, allocate game_id →
> append `GameCreated`+two `PlayerJoined` → emit `MATCHED{start_state}`; Redis is
> ephemeral, never truth). GS-5 implements that model for F-01 Standard 2-seat.
> It cites the frozen wire/event shapes (`ClientMsg::Seek`,
> `ServerMsg::Matched`, the `GameCreated`/`PlayerJoined` §4A.8 events) and never
> redefines them. The two hard fairness questions (§3.4 Q-GS3 — window-widening
> schedule, provisional ratings, anti-sniping) stay **parked pending the rating
> service (X-4)**; GS-5 ships a simple, correct, replaceable pairing policy.

## 1. Purpose & scope

Build the matchmaker that turns `SEEK` into a created game: a seeker enters a
Redis-backed pool, the matchmaker pairs two compatible seekers, allocates a
`game_id`, assigns seats/colors, writes the opening stream to the GS-4 store, and
emits `MATCHED{start_state}` to both. After `MATCHED` the live session (GS-3)
takes over from the durable stream — matchmaking's only durable output is the
appended `GameCreated`+`PlayerJoined`.

**In scope (GS-5):**
- A `matchmaker` package under `services/game-server/internal/matchmaking` with:
  - `Seek(ctx, seeker)` — add a seeker to the pool's waiting set and attempt an
    immediate pair; returns a match if one is available now, else enqueues.
  - `Cancel(ctx, seeker)` — withdraw an unmatched seeker (disconnect / explicit).
  - the pairing + widening-window logic (pure, unit-testable, Redis-free core).
- A **Redis seek-pool store** (ADR-10 ephemeral): a sorted-set per pool keyed by
  rating, with an **atomic claim** so two nodes cannot both claim the same
  waiting seeker; removal is deferred until after the opening stream is appended
  (§3.3/§3.4, Q-MM6).
- **Game creation on a pair:** allocate a `game_id` (UUID), assign seats + colors
  (Q-MM3), build the `GameCreated`+two `PlayerJoined` events, and commit them to
  the GS-4 store via a single `AppendBatch` at seq 0 (atomic opening — Q-MM4),
  then hand the stream id back so the caller emits `MATCHED{start_state}`.
- **Config + Redis client lifecycle** (endpoint/credentials from env/secret,
  `context.Context` on every call — ADR-12), with `New` fail-fast on an
  unreachable Redis.
- Tests: pure pairing/windowing unit tests + a Redis-backed integration tier
  (Q-MM5: a Redis service container in CI, gated like GS-4's DynamoDB Local).

**Out of scope (later chunks — do NOT start):**
- The WS transport that carries `SEEK`/`MATCHED` frames and binds a connection to
  a seat — GS-6. GS-5 exposes `Seek`/`Cancel` as Go calls; GS-6 wires the frames.
- Rating-aware fairness tuning (Q-GS3) — needs X-4; GS-5's window schedule is a
  placeholder the rating service will refine.
- Rematch/rejoin pools, N-seat/variant pools, spectator routing.
- Sharding/routing of pools across nodes (§6.3, Q-GS2) — G-E.

## 2. Requirements traced

| Requirement | Where |
|---|---|
| §3.4 pool-based pairing by rating, widening window | §3.2 — the pairing core. |
| §3.4 Redis seek pool, ephemeral, never truth (ADR-10) | §3.3 — sorted-set + atomic claim; a node loss drops only unmatched seekers. |
| §3.4 on pair: GameCreated + 2 PlayerJoined, MATCHED{start_state} | §3.4 — game creation writes the opening stream to the GS-4 store. |
| NFR-2 (no game loss) | §3.3 — matchmaking state is Redis-only; the created game is durable the instant the opening batch commits (GS-4). |
| NFR-5 (no chess logic) | the matchmaker allocates seats/colors and the start FEN STRING (Standard startpos, carried opaquely); it computes no chess. |
| F-01.3 rated/unrated pools | §3.2 — rated seekers pair only with rated, unrated with unrated. |

## 3. Design

### 3.1 Seeker & pool model

A **seeker** is `{user_id, pool_id, rating, rated, seek_id, enqueued_at}`.
`pool_id` already encodes rating-band × format × time-control (§3.3 of the parent
spec), so a pool is a single time-control + rated/unrated bucket; `rating` orders
seekers *within* it. The waiting set is a Redis **sorted set** per pool, score =
`rating`, member = `seek_id` (with the seeker fields in a companion hash keyed by
`seek_id`, TTL'd so an abandoned seek self-expires).

**The pool decides the clock (#93).** A client cannot choose a game's time
control: the transport accepts SEEK only for a known `pool_id` whose time control
equals the SEEK's `time_control`, and refuses anything else with `ERROR` before
enqueue (GS6 §3.2). As a second line of defence the pairing core (§3.2) pairs
only seekers with identical `time_control`, so `createGame` taking the new
seeker's value is the same as taking either's. Interim catalogue: until the REST
pools catalogue (`GET /v1/pools`, X-13) exists, the allow-list is
`transport.DefaultPools`, where each pool id IS its time-control id (bullet-1+0,
bullet-2+1, blitz-3+0, blitz-3+2, blitz-5+0, blitz-5+3, rapid-10+0, rapid-10+5,
rapid-15+10, rapid-30+0). There are no daily pools yet (#178): daily play (a
per-move clock with no base, many concurrent games per user, a "my games" list,
offline move delivery) is unspecified, so a daily SEEK is refused as an unknown
pool until that is specified and built. Rated and unrated seekers
share a pool id and are separated by the `rated` check.

### 3.2 Pairing core (pure, Redis-free)

The pairing decision is a pure function over the current waiting set so it is
unit-testable without Redis:

- On a new seeker S, find the waiting seeker whose rating is closest to S's within
  the current **window** `W(elapsed)`. The window widens with the oldest waiting
  seeker's age: `W(t) = base + slope·t`, capped at `W_max` (concrete numbers are a
  placeholder — Q-GS3/X-4 will tune them; the schedule is a config value, not a
  frozen constant).
- A seeker never pairs with itself; rated pairs only with rated (the pool already
  separates these, so this is an invariant check, not a filter).
- Deterministic tie-break (closest rating, then oldest `enqueued_at`) so the pure
  core is testable against fixed inputs.

### 3.3 Redis seek-pool store (ephemeral, ADR-10)

- `Enqueue(seeker)` — `ZADD pool:{id} rating seek_id` + `HSET seek:{seek_id} …`
  with a TTL (an abandoned seek expires rather than lingering).
- `TryClaim(newSeeker)` — the **atomic claim**: read candidates near the window,
  pick the pure-core winner, and **atomically mark both seek_ids as claimed** (a
  Lua script / `MULTI` that flips a `claimed` flag — e.g. moves them to a
  per-node `claimed:{node}` set with a short TTL — so two nodes cannot both claim
  the same waiting seeker). It does **not** delete them yet. The loser of a
  concurrent claim retries against the updated set. **Removal is deferred to
  after the opening stream is durably appended** (§3.4 step 5, Q-MM6) — the claim
  reserves the pair; game creation commits it. Redis holds no game truth — a node
  loss drops only unmatched/claimed-but-uncommitted seekers (their claim TTL
  lapses and they re-seek).
  **Claim invariant (#90):** the claim succeeds only if BOTH seekers are still
  waiting (their seek hash exists AND they are still members of the pool) and
  NEITHER is claimed, all checked inside the one Lua script. `Remove` deletes the
  claim key together with the hash and the membership, so a claim-keys-only check
  would let a node holding a stale pool read re-claim a just-matched seeker and
  create a second game.
- `Release(seek_id)` — undo a claim (claim held but creation failed): clear the
  `claimed` flag so the seeker is pairable again (bounded by the claim TTL anyway).
- `Remove(seek_id)` — `ZREM` + `DEL` the hash; called in §3.4 step 5 AFTER the
  opening append, to finalize the match.
- `Cancel(seek_id)` — a seeker withdraws: `ZREM` + `DEL` the hash (same as Remove,
  caller-initiated).

### 3.4 Game creation on a pair (writes the opening stream)

On a successful atomic **claim** of A and B (the pair is reserved in Redis, not
yet removed), in this exact order so a crash never consumes a seeker without a
created game (Q-MM6):
1. allocate `game_id` = a UUIDv7 (time-ordered; GS-8 stage 1 step 2 changed it from v4, 2026-11-27, so an index keyed by `game_id` sorts newest first and the creation time is recoverable); `stream_id = StreamIDFor(game_id)`.
2. assign seats + colors (Q-MM3): seat 0 / seat 1, colors white/black.
3. build `GameCreated{pool_id, rated, seats:[{0,white},{1,black}], start_fen =
   Standard startpos string, time_control}` + `PlayerJoined{0, A}` +
   `PlayerJoined{1, B}` (seat↔user per the color assignment).
4. **FIRST** commit all three as a **single `AppendBatch` anchored at seq 0**
   (seqs 0,1,2 in one atomic batch) to the GS-4 store (Q-MM4) — an atomic
   opening: a crash can never leave a half-created game (GameCreated with no
   players), mirroring GS-4's atomic-terminal guarantee. The created stream is
   now durable truth.
5. **THEN** `Remove` both seek_ids from Redis (finalize the claim), and return
   `(game_id, start_state)` so the caller (GS-6 transport) emits
   `MATCHED{start_state}` to both seats. If step 4 fails, `Release` the claims
   (the pair becomes pairable again) and surface the error — nothing was created,
   nothing lost. If the crash lands BETWEEN step 4 and step 5, the game exists and
   is reachable; the stale claims lapse via TTL — the safe direction (Q-MM6).
   The `start_state` is the §4A.6 `StateBody` for the opening position (reused per
   Q-P4 — one state format).

The live session (GS-3) is then constructed from the durable stream exactly as it
is for a reconnect — matchmaking has no special handoff beyond the committed
events.

### 3.5 One live game per user (#105)

**Decision (owner, 2026-11-30): follow Lichess.** A SEEK is refused while the user
has an *engaged* live game. Lichess applies this at seek creation
(`NoPlaybanOrCurrent` then `NoCurrentGame`, `app/controllers/Setup.scala` and
`app/http/CtrlFilters.scala`; it replies 403 "You are already playing
<opponent>"). The predicate is `isMyTurnOrJustMoved`
(`modules/round/src/main/RoundGame.scala:37-40`): the game is started and
playable, and it is either the user's turn or the last move was less than 15 s
ago. Lichess looks at real-time games against humans only (`playingRealtimeNoAi`).

**Engaged, for us.** A live game the user is seated in, not ended, where either
(a) `State.TurnIdx` is the user's seat, or (b) the last move was less than 15 s
ago. The last-move time is `State.LastChangeTS` (set by `ClockStarted`, each
`MovePlayed` and each takeback: `game/statemachine.go:401, 435, 633`); while
`ClockStartedSet` is false it is `game.GameCreatedMs(gameID)` (`game/gameid.go:25`).
The 15 s figure is Lichess's; we adopt it as `engagedWindow`.

**Consequence, stated plainly.** This is not "one live game at a time". A user
whose opponent has been thinking for more than 15 s may start a second game, as on
Lichess. Hard cap: none in this slice (Lichess's `maxPlayingRealtime = 100` guards
correspondence seeks and is not relevant while we have no daily pools, #178).

**Where it runs.** `transport.handleSeek`, after the pool and time-control checks
and before any enqueue. It reads `Server.userGames[uid]` and each registered
session's `StateSnapshot`. That set is complete for an authenticated user on this
node because a login whose index lookup fails is refused (GS-8 §4.4,
`transport/reconnect.go`), so a user is never authenticated with a live game the
node does not know. A game whose session cannot be read counts as engaged (fail
closed) and the SEEK is refused with INTERNAL.

**One pending seek per user.** A new SEEK from a user who already has a pending
seek, in any pool and on any connection, cancels the old one and enqueues the new
one (Lichess `LobbySyncActor`: `hookRepo.bySri(hook.sri).foreach(remove)`). A
double click is therefore one seek, not an error. The transport records
`user -> (pool_id, seek_id)` under `userMu`, passes the `seek_id` into
`Matchmaker.Seek`, and calls `SeekPool.Cancel` on replacement and when the owning connection
closes; MATCHED clears the record (the pool's `Remove` already dropped the seek). Before this slice nothing called `Cancel` (a Redis seek lingered for `seekTTL`,
`matchmaking/redis.go:34`); the transport now does, on its own bounded context
(never the request's, which ends with the connection). When a cancel fails the
record is kept so a close or replacement retries it, on the SEEK error path and in
the on-match cleanup below; a replaced seek whose cancel fails, and a close-time
cancel that fails, are left to the pool TTL (a self-pair is impossible, #227). When a match lands, any
OTHER pending seek of a matched user (a replacement that raced the pairing) is
withdrawn too, after the seats are bound, so the guard sees the new game. That
other seek's connection is not told, so its client keeps showing "seeking" until
it receives MATCHED or reconnects. While a pairing's session is being built (the
game is not yet in `userGames`) its two users count as engaged (`matching`), so a
SEEK in that window is refused. The window from the claim to the opening write
remains open. A session that stopped is followed to the rebuilt session the
registry holds for the same game before the game is judged gone.

**Refusal reply.** `ERROR{PROTOCOL_VIOLATION}` with the text "already in a game",
logged, nothing enqueued, connection stays open. §4A.7 is frozen, so no new code
yet; a distinct code belongs to the protocol bump (#130).

**What this does not guarantee.**
- The check is not atomic with game creation. Lichess has the same property: its
  join path (`Biter.canJoin`) does not re-check. Because "engaged" depends on whose
  turn it is and on the clock, it cannot be a conditional write in the opening
  transaction (GS-8 §4.3). A SEEK that passes the check in the same instant the
  user's pending seek is claimed can leave the user with two live games. The
  window is the claim-to-create write (one store round trip) and the outcome is
  two ordinary games.
- Cross-node (GS-8 stage 2): the check must read the user's games from the
  `user_live_games` rows and the streams they name. Not built here.
- A seek that is replaced or whose connection closed after a partner already
  claimed it can still become a game: `Cancel` removes the seek and its claim but
  does not stop the pairer's `createGame`. The player then finds the game on
  reconnect (GS-8 4.4).
- The guard sees the games this node holds in `userGames`: those it paired
  (`deliverMatched`) and those restored at login (`resyncFromIndex`, at most
  `userLiveLimit` = 8). A game paired on another node, or one whose `startGame`
  failed after the opening was written, is not seen until the user logs in again.
  Single-node stage 1 has neither case; GS-8 stage 2 closes the first.
- A pending record outlives a match made on another node until the connection
  closes or the user SEEKs again; the later cancel is a no-op.
- Still atomic, and unchanged: no game seats one user twice (#227; `sameUser`,
  `matchmaking/matchmaking.go:137`, and the memory pool).

**Rated and second connections.** Same rule for rated and unrated (Q-MM7). A SEEK
is judged per user, never per connection. Every connection of the user receives
the user's frames (Q-MM8, built; below).

**Scope.** Live (clocked, real-time) formats only. Daily play and simuls need many
concurrent games per user and are out of scope until built (#178).

**Tests required.** (1) A user on the move who SEEKs again is refused, nothing
enqueued. (2) The same user, opponent on the move and last move 16 s ago (injected
clock): accepted. (3) Same, last move 14 s ago: refused. (4) Two SEEKs from one
user (also from two connections): exactly one pending seek remains, and only the
second can pair. (5) A closed connection cancels its pending seek, on the memory
pool and on Redis (CI). (6) No game seats one user twice with both seeks live.

## 4. Interfaces & contracts

- Matchmaker exposes `Seek(ctx, Seeker) (Match, error)` and
  `Cancel(ctx, seekID) error`; `Match = {GameID, StreamID, StartState, Seats}`.
  No wire frames here — GS-6 maps `ClientMsg::Seek` → `Seek` and `Match` →
  `ServerMsg::Matched`.
- Writes the opening stream through the **existing** `game.EventStore`
  (`AppendBatch` at seq 0) — no new store surface; GS-4's typed `ErrSeqConflict`
  cannot arise at seq 0 for a fresh UUID game, but is handled (a UUID collision or
  a double-create is reconciled by abandoning the duplicate, never overwriting).
- No §4A byte change; no new event types (`GameCreated`/`PlayerJoined` are frozen).
- The Redis seek-pool store is behind a `SeekPool` interface, so the pure
  matchmaker is tested with an in-memory fake and the Redis impl is swappable.

## 5. Edge cases & failure modes

| Case | Behavior |
|---|---|
| No compatible waiting seeker | the seeker is enqueued; `Seek` returns "no match yet" (not an error); a later counter-seek pairs it. |
| Two nodes claim the same waiting seeker | the atomic `TryClaim` (Lua/`MULTI`) lets exactly one win; the loser retries pairing against the updated set — no double-match, no lost seeker. |
| Seeker disconnects while waiting | `Cancel` (or the hash TTL) removes it; no stale pairing. |
| SEEK while engaged in a live game (§3.5) | refused with `ERROR{PROTOCOL_VIOLATION}` "already in a game"; nothing enqueued. |
| SEEK while the user already has a pending seek (§3.5) | the old seek is cancelled and the new one enqueued; one pending seek per user. |
| Crash BETWEEN the atomic claim and the opening AppendBatch | the claim is held but no game exists; the claim TTL lapses and both seekers re-seek. No game lost (none created). |
| Crash BETWEEN the opening AppendBatch and the Redis Remove | the game IS created (durable truth) and reachable; the stale claims lapse via TTL. The safe direction — claim→append→remove (Q-MM6). |
| Opening AppendBatch fails | `Release` both claims (they become pairable again); surface the error. Nothing created, nothing lost. |
| Opening AppendBatch conflict at seq 0 | only possible on a game_id reuse (UUID collision, ~never) — abandon and re-allocate; never overwrite an existing stream. |
| Redis unavailable | `New` fail-fasts; an in-flight `Seek` returns an error and the client retries — no game is lost (none created yet). |
| Rated seeker vs unrated pool | impossible by pool_id construction; asserted, not filtered. |

## 6. Non-functional handling

- **6.1 pairing latency.** A seek is a bounded ZRANGEBYSCORE around the seeker's
  rating + an atomic claim — O(log n) Redis ops, no scan. Measured at G-E.
- **6.2 no game loss (NFR-2).** Matchmaking is Redis-ephemeral; the created game
  is durable the instant the opening batch commits. A node loss drops only
  unmatched seekers.
- **6.3 scale (G-E).** Pools shard by `pool_id` across the Redis cluster; the
  pairing core is per-pool and lock-free beyond the atomic claim. Concrete
  sharding is Q-GS2 / G-E.

## 7. Security & abuse

- Redis credentials via env/secret, never in code; least-privilege.
- A seeker is bound to an authenticated `user_id` (GS-6 supplies it from the
  authed connection); the matchmaker never trusts a client-supplied rating — it
  reads the rating from X-4/accounts (for F-01 bring-up, a seed rating until X-4
  lands, flagged Q-MM2).
- Seek-flood / rapid re-seek rate-limiting is a GS-6/transport concern (Redis
  rate-limit counters, ADR-10); noted, not implemented here.

## 8. Test plan

- **Pairing core (pure, no Redis):** closest-rating match within the window;
  widening over the oldest seeker's age; no self-pair, by seek or by user (#227: one user's two seeks never pair); rated/unrated invariant;
  deterministic tie-break — table-driven against fixed waiting sets.
- **Atomic claim (Redis):** two concurrent `TryClaim` for the same waiting seeker
  → exactly one match, the other re-queued; asserted against a real Redis
  (Q-MM5 service container), not just the fake.
- **Game creation:** a pair writes exactly `GameCreated`+2×`PlayerJoined` at seqs
  0,1,2 via one `AppendBatch`; folding the stream (GS-3 `FoldWithEngine`) yields a
  LIVE game with the right seats/colors/time-control; `MATCHED.start_state` equals
  the opening `StateBody`.
- **Opening atomicity:** inject a mid-batch failure → neither opening event lands
  (no half-created game).
- **Cancel / TTL:** a cancelled or expired seeker is not paired.
- **Crash-ordering (Q-MM6):** the AppendBatch-before-Redis-remove ordering leaves
  a created game reachable even if the Redis remove is lost.
- `make test` green (existing suites not regressed), `gofmt`/`vet` clean; the
  Redis integration tier runs against a `redis` service container in CI.

## 9. Acceptance criteria (Definition of Done)

- [ ] `internal/matchmaking` with a pure pairing core + a `SeekPool` interface and
      a Redis implementation; `New` fail-fasts on unreachable Redis.
- [ ] A pair allocates a game_id, assigns seats/colors, and commits
      `GameCreated`+2×`PlayerJoined` atomically at seq 0 via the GS-4 store;
      the folded stream is a LIVE game with correct seats.
- [ ] The atomic claim prevents double-matching under concurrent seeks (proven
      against a REAL Redis in CI, not just a fake).
- [ ] Pure pairing/windowing unit tests + the Redis integration tier green;
      `make test` green; CI `services` green with a Redis service container.
- [ ] No chess logic in the matchmaker (reviewer greps); no new §4A shapes.
- [ ] Makes no lettered gate green — F-01 still needs the WS transport (GS-6) +
      rating + anti-cheat. Stated in the PR.
- [ ] Redis as the seek-pool product is recorded (ADR-10 already names Redis for
      ephemeral; GS-5 cites it — a new ADR only if an owner wants it formal).

## 10. Open questions

- **Q-MM1 — Redis client library.** `redis/go-redis/v9` (the de-facto standard,
  maintained, supports Lua + cluster). Alternative: `rueidis` (faster, heavier
  API). **Proposed: go-redis/v9** for F-01; revisit at G-E if latency demands.
- **Q-MM2 — seeker rating source before X-4.** The matchmaker needs a rating to
  order the pool, but the rating service (X-4) isn't built. **Proposed:** a seed
  rating (e.g. 1500) read behind a `RatingSource` interface, so X-4 swaps in later
  with no matchmaker change. Pairing still works (everyone near 1500 early on).
- **Q-MM3 — seat/color assignment.** **Proposed:** seat 0 = white, seat 1 =
  black; the two seekers are assigned by a coin-flip (deterministic in tests via
  an injected RNG) so color is fair. Alternative: alternate by rating — rejected
  (no fairness basis). Revisit for rematch (color-swap) in a later chunk.
- **Q-MM4 — opening-stream atomicity.** **Proposed:** one `AppendBatch` of all
  three opening events at seq 0 (reusing GS-4's `TransactWriteItems`), so a
  half-created game is impossible — symmetric with GS-4's atomic terminal.
  Alternative: three separate appends + recovery — rejected (reintroduces the
  half-state window GS-4 removed).
- **Q-MM5 — Redis in CI.** **Proposed:** a `redis` service container on the
  `services` job (like GS-4's DynamoDB Local), with the atomic-claim integration
  test gated on a `REDIS_ENDPOINT` env (skips locally, runs in CI).
- **Q-MM6 — pair/create ordering under crash.** **Proposed:** AppendBatch the
  opening stream on a reserved game_id FIRST, THEN remove the two seekers from
  Redis — so a crash between leaves a *created, reachable* game (truth) rather
  than two silently-consumed seekers with no game. The lingering Redis seeks
  self-expire via TTL. Flagged for review because it is the one ordering choice
  with a durability consequence.
- **Q-MM7 — rated seeks and the engaged window (#105). DECIDED (owner,
  2026-11-30): same rule for rated and unrated.** Lichess has no rated branch
  (`Setup.hook`, `boardApiHook`). Revisit at gate G-B, when the anti-cheat design
  can say whether simultaneous games need the stricter rule (refuse any SEEK while
  the user has any live game). The change is one extra condition in the §3.5
  check. Rated play is off (#179), so nothing ships on this rule before then.
- **Q-MM8 — a second connection for the same user (#105). DECIDED (owner,
  2026-11-30): fan frames out to every connection of the user, as Lichess does
  (`LobbySocket` `JoinSeek` -> `tellLobbyUsers`), in its own PR after the #105
  build.** Closing the older connection is rejected: the web client reconnects
  after any server close except UNSUPPORTED_VERSION (`GameSocket.ts` `onclose`,
  `scheduleReconnect`), so two tabs would close each other in turn. **Built in
  the fan-out PR:**
  - `userConns` and each seat in a game's `conns` hold a list of connections
    (`transport/fanout.go`). MATCHED goes to, and binds, every connection of each
    player; so do MOVE_ACCEPTED, draw and takeback notices to the opponent,
    STATE after a takeback, and GAME_END. A MOVE or ending from any seated
    connection is accepted; a duplicate is re-acknowledged by ply as before.
  - A login mid-game adds its connection to the seat. It no longer replaces the
    older one; a closing connection removes only itself.
  - **Connection bound, a decision made here and open to change: at most
    `maxConnsPerUser` (8) connections per user.** Each frame is written once per
    connection, so an unbounded count multiplies server work by what a client
    chooses to open. The newest login past the bound is refused with
    RATE_LIMITED ("too many connections") and closed; the open ones are
    untouched. Closing the oldest instead was rejected for the reason above (the
    web client reconnects, so tabs would close each other in turn).
  - Limits: a draw offer or takeback proposal is sent to the opponent's
    connections only, so the proposer's other tabs learn of it from the next STATE
    (RESYNC). A missed ending found at login is shown on the logging-in
    connection only. A connection on another node is not reached (GS-8 stage 2).
