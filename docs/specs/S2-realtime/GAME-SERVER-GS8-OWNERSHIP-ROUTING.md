# Game-server GS-8 — game recovery and ownership across nodes (design spec)

| Field | Value |
|---|---|
| Spec ID | SPEC-S2-GAME-SERVER-GS8 (closes Q-GS2; amends GS-3 §3.5/§6, GS-6 §3.2/§3.4/§5/§6.3, GS-7 §3.5) |
| Owner | S2 Real-time |
| Status | DRAFT |
| Approvals | Stage 1 approved by the owner 2026-11-27 (D1 and Q1 as recommended) and built (#226, #230, #232, #233, #234, #236, #237). The owner decided D2 to D5 as recommended in the previous version of this spec on 2026-12-01; text since marked author-proposed is not part of that decision. Stage 2 is not built, and whether the first beta needs it is open. |
| Version | 0.5 (v0.4 plus the owner's D2 to D5 decisions, §8) |
| Last updated | 2026-12-01 |
| Fixes (issues) | #98 (stage 1 restart half, stage 2 failover half), #173 (stage 2); #203 is their acceptance test |
| Depends on | GS-3 (session), GS-4 (event store, seq-conditional append), GS-5 (Redis pool), GS-6 (transport), GS-7 (fold) |
| Gates it feeds | G-E (scale proven). XII.2 launch bar: chaos test with zero in-progress-game loss. |

> **Why this exists.** Today a live game exists only in the process that paired
> it. A restart orphans every in-flight game (#98): clients get nothing, no
> clock is enforced, and the stream is frozen. A second healthy node already
> breaks play (#173). MASTER-PLAN Part XIII decides the outcome ("a game is
> sharded to one node ... node death, the game rehydrates on another node from
> the stream; clients resync via STATE"). It does not decide the mechanism. This
> spec does, and closes Q-GS2.

**Two stages.** Stage 1 makes a game survive a restart of the one serving node.
It adds no new event, no claim and no peer traffic. Stage 2 adds more than one
serving node: ownership, fencing, routing and takeover. Stage 1 is designed so
stage 2 adds to it and rewrites none of it. Stage 2's decisions D2 to D5 are made (§8); stage 2 is not built.

**Review status.** v0.1 had one context-free design review (verdict "needs
another draft", five blockers, answered in §9). v0.2 had a second (verdict
"needs a short v0.3", three blockers and eight should-fix points, answered in
§12). Review is capped at two rounds. The owner approved D1 and Q1 as
recommended on 2026-11-27: ADR-16 is amended for the index tables, and stage 1
ships only while rated play is off until #207's credit lands. Stage 2 (§6) and
its decisions D2 to D5 were decided by the owner on 2026-12-01 (§8). Stage 2 is
not built; when it is built waits on the first-beta shape.

## 1. Scope

**Stage 1 (restart recovery, #98 restart half)**
- One constructor for every session, with the flag timer always armed.
- A durable index of live games, written in the same transaction as the
  game's first and last events.
- Adopting every live game at process start, and finding a user's live games on
  AUTHENTICATE.

**Stage 2 (more than one node, #173 and #98 failover half)**
- Who owns a game, how a stale owner is stopped, who takes over.
- Routing a connection on one node to a game owned by another.
- Draining a node for a deploy.

**Out of scope**
- The load balancer, TLS and the cloud product behind Redis and the peer link.
- Clock credit or abort after a store outage (#207). Stage 1 and stage 2 both
  depend on its decision for how downtime is charged (Q1).
- Matchmaking pool sharding (GS-5), spectators (X-10).

## 2. Requirements traced

| Req | How this spec meets it |
|---|---|
| NFR-2 zero in-progress-game loss | The stream is the truth, and every event is persisted before it is acknowledged (NFR-7). A rebuilt session folds the stream (stage 1: same node after restart; stage 2: any node). |
| NFR-3 linear horizontal scale | Per-move cost stays O(1) lookups (#174). Stage 2 adds no central router on the move path. |
| NFR-1 move latency | Stage 1 changes nothing on the move path. Stage 2 adds one in-region hop for a remote seat, budgeted in §6.5 and measured in G-E, not assumed. |
| Part XIII, ADR-10 | Redis holds only ephemeral hints. It is never the source of truth and never the fence. |
| ADR-19 (a) | A client never retransmits MOVE. Recovery never depends on a resend (§4.5). |
| XII.2 chaos gate | §4.6 and §6.7 map each failure to a #203 test. |

## 3. How Lichess handles it, and what we do differently

Lichess runs one round process that holds every live game in memory. Its
WebSocket servers only relay frames (lila-ws: `lila <-> redis <-> lila-ws <->
client`). Moves reach MongoDB in batches, so a crash can lose recent moves; a
planned stop saves every game and gives the player to move +20 s and the other
+10 s, and a WebSocket restart gives both players +20 s. Lichess does not refund
rating after a server-caused disconnect. It has no ownership transfer or
fencing, because it has one owner.

We keep two things from that: relays attach to the game's owner (stage 2 §6.5)
and a restart compensates the clock (Q1). We differ on durability: NFR-2 and
NFR-7 require each move to be saved before it is confirmed, and a game must
survive the loss of its node. That is why this spec has an index and, in stage
2, fencing. Chess.com is closed source; its published restart policy aborts
live games, and nothing public describes a crash.

## 4. Stage 1 — restart recovery on one node

### 4.1 Facts this relies on

- One process serves at a time. A deploy stops the old process serving before
  the new one starts adopting (drain, then start). The seq-conditional append
  (GS-4) prevents a forked history if two overlap, but two processes would each
  run timers and send frames, so overlap is an operational error to prevent.
- Every writer takes `NextSeq` from a folded, contiguous state. The Dynamo
  store checks only `attribute_not_exists(seq)` and MemStore rejects gaps, so a
  test must run the same contiguity cases against both stores.
- Each process has a stable `node_id` and a random `incarnation` generated at
  start. Both are written into `live_games` at the opening and used in the
  harness's author record `(node, incarnation, seq)`. Stage 2 relies on them to
  tell a restarted node from its zombie predecessor (§6.1).

### 4.2 One constructor

`Server.startGame(ctx, gameID, tcID, players)` (`transport/start.go:35`) is
the only way a session comes into being. A fresh pairing passes the time
control and players it already has; adoption and AUTHENTICATE pass neither, and
`startGame` reads them from the stream. It folds, repairs a half-terminal stream
(`CmdFinishHalfTerminal`) and **always** arms the deadline timer (#182), which
is what a rebuilt game lacked (#98, finding from #212). A game whose stream has
already ended is not started (`errGameEnded`).

The join timer is armed only by the pairing route (`deliverMatched`), never by
`startGame`. Its "joined" signal is process-local,
so re-arming it on a rebuild would abort a live game whose players are briefly
disconnected. A rebuilt game below two plies is bounded by the first-move
timeout (GS-7 §3.5), which is measured from the stored `ClockStarted`.

### 4.3 The live-game index

Three new DynamoDB tables, separate from `game_events` (whose sort key is the
number `seq`). Game ids become time-ordered UUIDv7 (today `uuid.NewString()` is
v4), so `game_id` alone sorts newest first and every key is derivable without
`started_at`, which the session cannot recover (the store stamps `committed_at`
at write time and `Load` drops it). Anything that parses a game id as v4 is
checked when this is built.

- `user_live_games`: partition `user_id`, sort `game_id`. Attribute: `seat`.
- `live_games`: partition `shard` (hash of `game_id` mod a configured count),
  sort `game_id`. Attributes: `owner_node` (the pairing node id, written at the
  opening, so stage 2's sweep also finds games that never failed over) and
  `owner_incarnation`.
- `user_recent_games`: partition `user_id`, sort `game_id`, attribute `ended_at`
  and a DynamoDB TTL at the retention of today's `missedEnds`.

`State` gains `Players []string` (the user ids from `PlayerJoined`, which the
fold drops today), so the session can name the keys at the ending. This is a
GS-7 amendment (§10).

**Index operations.** The index store is `game.IndexedStore`
(`game/index.go:85`): `AppendIndexed` commits events and index operations
(`Put`, `Delete`, `Update`; stage 2's claim needs `Update` of `owner_node`) in
one `TransactWriteItems`, and `RepairIndex` applies `Put` and `Delete` with no
event, for rows that disagree with the stream. `Append` and `AppendBatch` are
unchanged. The rule is: any write that contains `GameEnded` goes through
`AppendIndexed` with the ending operations, including the lone `GameEnded` that
`decideFinishHalfTerminal` emits. If the index refuses the operations for a
deterministic reason (`ErrBadIndexOp`, `ErrBadIndexConfig`), the game still
ends with the plain write, because a game must always be able to end and the
rows are hints. The index is off unless `Server.SetIndex` is called, which
configures the matchmaker and every session together.

- Opening (exactly 3 events, then `ClockStarted` is a separate write by
  `NewSession`; if the node dies between them, adoption stamps `ClockStarted`
  at adoption time, which is harmless): 3 events, 2 `user_live_games` puts and
  1 `live_games` put.
- Ending: the events, 2 `user_live_games` deletes, 1 `live_games` delete and
  2 `user_recent_games` puts. About 8 items, well under the 100-item and 4 MB
  limits.

`store.New` checks that all four tables exist (it checks `game_events` only
today), so a missing table fails at start, not on the first game. Index reads
use `ConsistentRead`. MemStore implements the same operations. Transactional
writes cost twice the write units; the real cost at launch load is measured in
G-E, and the shard count is chosen with headroom because it is hard to change.

**Recently ended.** A user who closes the tab mid-game, loses on time and
reopens it holds no game id (the web client keeps `liveGameId` in memory only).
`missedEnds` pushed the ended STATE on AUTHENTICATE. Stage 1 keeps that
behaviour durably: AUTHENTICATE reads `user_recent_games` (at most 32 rows),
pushes each ended STATE from the stream, and deletes the row once the STATE is
handed to the connection. To keep "shown once", a user who receives GAME_END
live has their row deleted right after it (one extra write per ended game), and
a RESYNC that shows an ended game deletes it too. A user with two connections
gets a missed ending on one of them, as before. "Handed" means queued: a
connection that dies right after loses that one push, as with `missedEnds`.
With the index off, the in-memory `missedEnds` path is unchanged.

Stale entries. Every consumer folds the stream before acting. Adoption deletes
the entries of any game whose stream is ended, and AUTHENTICATE does the same
for the user's own rows. A periodic reconciliation of the whole index is not
part of stage 1.

**Scope.** This writes outside the event stream, so it touches ADR-16
("DynamoDB, game-event store only"). See D1.

### 4.4 Adoption at start and on AUTHENTICATE

- **At start.** The node queries every `live_games` shard and calls
  `startGame` for each game, with bounded concurrency (configured,
  starting at 32) and a startup time budget, because folding goes through the
  engine once per ply. Deadline-first order is not available without folding, so
  the order is by id (oldest first); a fold that finds a due clock ends the game
  at its first tick. The node accepts connections immediately.
- **Transport state for an adopted game.** `startGame` lives in `Server`, not
  `Registry`, because it arms the ticker (`armFlagTicker` calls
  `broadcastGameEnd` and `dropGame`). It first reads the stream for the time
  control, then builds the session. It fills the per-game user map from the
  stream's `PlayerJoined` events, never from an index row, so a forged or stale
  row cannot seat anyone; AUTHENTICATE binds the seat, and MOVE does not answer
  NOT_YOUR_SEAT.
- **On AUTHENTICATE.** The edge queries `user_live_games` (newest first, limit
  8) and `user_recent_games`, and calls `startGame` for each live game
  not yet adopted. The registry shares one build per game (#174). A reconnect
  storm costs two Queries per user.
- **A failed lookup is defined.** If either Query fails, or a live game
  cannot be started or read for a reason that may pass (a store error, a
  timeout, a cancelled build), AUTHENTICATE fails with a retryable
  `ERROR{INTERNAL}` and the connection is not registered. Every step that can
  refuse runs before anything is bound, sent or deleted, so a refused login
  loses no missed ending and does not unseat the user's other connection. A row
  that is wrong for good (no stream, a stream that does not seat the user, an
  unknown time control, a stream the engine cannot fold) is deleted instead, so
  it cannot lock the user out. An event type this build does not know
  (`ErrUnknownEvent`, a newer build's stream) never deletes a row. The store
  returns `ErrUnknownEvent` for an event type code, a frame version or an
  `encoding_version` above its own, at decode time (#260), so the same rule holds for
  a stream a newer build wrote, not only for a fold error; a corrupt or older
  stream stays a plain error. Not built: a per-stream minimum-reader version, and
  routing a game away from a node that cannot read it (stage 2). Nothing here
  stops a logged-in user from SEEKing while a game is live; that guard is #105.
- **An ambiguous opening.** If `createGame` times out, the matchmaker re-reads
  the stream as `committedAnyway` does and treats a committed opening as paired,
  so the index never shows a game the client was never told about.
- A game found ended is not started; its live entries are deleted
  (`RepairIndex`), and its ending is pushed once to the user whose row it was.

### 4.5 Clients and the frozen rules

ADR-19 (a): a client never retransmits MOVE. A MOVE in flight when the node dies
gets no reply, and the closed connection is the signal. On reconnect the
client receives STATE from AUTHENTICATE or RESYNC and reconciles from it
(WEB-F01). If the move landed, STATE shows it; if not, the player moves again.
Recovery never depends on a resend.

**Clocks across a restart (Q1).** Nothing changes from today: a game's clocks
run from stored timestamps, so restart downtime is charged to the player on
move, and adoption flags any game whose mover ran out during the downtime. A
rebuilt game below two plies can abort on its first-move timeout. This is the
#207 problem at restart scale, and Lichess gives +20 s on a restart. So stage 1
ships only while rated play is disabled (`SetRatedEnabled`, off by default since
#179) until #207's credit lands, and only if the owner accepts this (Q1).

### 4.6 Failure modes and how #203 covers them (stage 1)

| Failure | Behaviour | Test (invariant harness, #203) |
|---|---|---|
| Process killed between two writes of one command | Restart adopts the game; the half-terminal repair finishes the ending; I1 to I8 hold | kill at write k, rebuild, resume the same seeded command stream |
| Killed after persist, before ack | No retransmit. The reconnect STATE shows the move; the rebuilt session adds no duplicate event | kill after write, before ack |
| Closed tab, lost on time, reopened | AUTHENTICATE pushes the ended STATE from `user_recent_games`, once | end a game with no client, reconnect |
| Ending written through the lone-`GameEnded` repair path | The index deletes and recent-game puts are written too | half-terminal fault store |
| AUTHENTICATE lookup fails | Retryable error; the login is not registered | fault store on the index |
| Killed with both players disconnected | Adoption arms the deadline timer; the clock runs out and the game ends | kill, adopt, advance time, expect GAME_END |
| Killed at ply 0 or 1 | No join timer on adopt; the first-move timeout bounds it | kill, adopt, advance past the timeout, expect abort |
| Index entry for an ended game | Adoption deletes it | seed a stale entry, start |
| Index write fails with the opening batch | The transaction fails as a whole, so no game exists | fault store |
| Store down at start | Adoption retries with backoff; connections are still served (#97 behaviour) | outage at start |

The harness gains a crash phase on one node (kill at random write points), and
an author record `(node, epoch, seq)` per event so stage 2's I9 is a direct
assertion over the committed log.

## 5. Stage 1 acceptance

Stage 1 is done when the §4.6 tests pass, the transactional index passes the
contiguity cases against MemStore and DynamoDB Local, and a restart of the game
server in the e2e environment leaves every live game playable.

**Status (2026-11-30): met.** The §4.6 rows are tested in the transport,
session and matchmaking suites and by the #203 crash phase (#236); the index
contract runs against DynamoDB Local in CI; `clients/web/e2e/restart.e2e.test.ts`
(#237) kills the e2e server mid-game with SIGKILL, restarts it on DynamoDB
Local, and both clients get the game back and play on. Stage 1 ships only while
rated play is off (Q1). It closes the
restart half of #98 only; #98 and #173 close when stage 2's #203 phase passes.

## 6. Stage 2 — more than one node (designed; D2 to D5 decided, the rest proposed; not built)

The owner decided D2 to D5 on 2026-12-01 (§8). This stage is built only after
stage 1 ships and the owner decides whether the first beta needs it.
It is written here so stage 1 does not close any door.

### 6.1 Ownership and the claim event

- **Owner** of a game: the one node running its session and timers. **Edge** of
  a user: the node holding the user's WebSocket. Any node can be an edge.
- **Safety and liveness are separate.** Safety (no divergent history, no write
  by a stale owner) comes only from the store. Liveness (who takes over, when)
  comes from membership and timing, and a wrong liveness view costs a retry, not
  a corrupt stream.
- **The claim is written at every adoption, never at the opening.** A game has
  no claim until some process adopts it, whether that is another node or a new
  incarnation of the same node after a restart (a zombie old incarnation cannot
  otherwise be told apart). No claim means epoch 0, owned by the pairing
  incarnation, so games that are never adopted stay on the stage 1 schema.
  `OwnerClaimed{node_id, epoch, server_ts, gap_ms}` (`gap_ms` is reserved and
  unused: GS-9's service-record gaps carry the credit, §6.4) is appended at the head the
  taker folded. If another claim landed first, the append conflicts and the
  taker defers.
- **Rollout.** The claim is safety-relevant, so a node must never skip it as an
  unknown event. Today every unknown event already fails the load, so a
  rolled-back node is locked out of such a game, not misled by it. #263 adds the
  classification of skippable events and the route-away that keeps the game
  playable elsewhere. A fail-closed rule for safety-relevant types lands first (#263; #187
  shipped only the typed error), no node writes a claim until every node reads it, and rollback below
  that point is a one-way door. It needs a new event code, a PROTOCOL §4A row
  under ADR-19, golden vectors and the TS, Swift and Kotlin decoders. Other
  stream readers (rating, archive, replay) get the same tolerance.

### 6.2 The ownership guard (invariant I9)

**I9.** After a claim with epoch `e` commits at seq `k`, no event written by an
owner with an epoch below `e` commits above `k`.

The seq condition alone does not give I9, because the session's write path
retries across a conflict: it reloads, re-decides the same command, and appends
at the new head (`exec`, `session.go`). A deposed owner would then append above
the claim. The guard: before every append, and after every reload, compare the
folded `OwnerEpoch` and `OwnerNode` with this session's own. If they differ,
return `ErrNotOwner`, close the session, and never re-decide. It covers
`committedAnyway`, the stale and `needReload` reloads, the flag timer and
session construction.

A per-stream owner item with a conditional check on every move would also fence,
but it costs a second conditional item in every move's write and serialises on
one hot item. The claim gives the same fence through the seq condition for free.

### 6.3 Liveness, partitions and Redis loss

- Each node holds `node/{id}` in Redis (6 s TTL, refreshed every 2 s) from a
  dedicated goroutine that adoption load cannot starve. It is refreshed only
  while the node's own store writes recently succeeded, so a store-only
  partition makes the node leave membership and be adopted.
- **A Redis outage does not fence anything.** Safety comes from the store, so
  games keep playing. Liveness is weaker: a node that dies during a Redis outage
  has its games frozen until membership returns. A whole-fleet store outage
  expires every membership at once, so takeover also waits for the store, and
  an idle node proves store health with a canary write. A node self-fences only on evidence: a
  conflict showing a newer claim, or loss of the store.
- **No claim storms.** An observer may take a game only if its own refreshes
  succeeded for at least one TTL and the owner has been absent for at least one
  TTL (defined in §6.4, "Absence"). A game has a minimum dwell between claims (from the claim's `server_ts`).
  When Redis is wiped, every node sees only itself, so the observer rule holds
  takeover until heartbeats converge.
- **Peers-only partition.** The owner is alive but unreachable from an edge.
  The edge closes the connection so the client reconnects elsewhere, and the
  seat is treated as disconnected by the owner.

### 6.4 Takeover and adoption

- **Detection** polls membership every 2 s. Keyspace events are not used.
- **Who adopts.** The successor is the live node with the highest rendezvous
  hash of `(game_id, node_id)`. `live_games` gets a GSI on `owner_node`, new in
  stage 2 (stage 1 stores `owner_node` as a plain attribute,
  `store/index.go:23`, and has no GSI; the table change needs IaC, #228). Stage 1
  already writes the attribute at the opening and each claim updates it; the sweep tolerates its
  eventual consistency by repeating until the departed node has no entries. On a
  membership change each node sweeps the
  GSI for the departed node, every 5 to 10 s while any remain. This replaces
  v0.1's Redis set and the 60 s audit: one durable source, no cleanup of a
  50k-member set. The auditor of each shard has a standby (the second hash).
- **The index hint is verified.** A game is skipped only if its owner node is
  in membership **and** that node confirms it runs the game, so a hint that
  names a live node that failed to start the game (or a lost hint update) does
  not strand it.
- **Clocks.** Failover time is not silently charged to the player on move: the
  credit comes from GS-9's service-record gaps (GS-9 §4), which supersede
  `OwnerClaimed.gap_ms`, so there is one rule. Those gaps are per cluster today;
  stage 2 must scope them by owner before a single-node death is credited
  (GS-9 §12). Elapsed time uses each node's wall clock, so GS-7 §3.5's
  100 ms node-skew bound applies and is tested.
- **Failover target.** The 20 s p99 figure was set by the owner on 2026-12-01.
  Everything below it in this bullet is author-proposed, not an owner decision. MASTER-PLAN IX.1 had no
  failover-time number, and NFR-7's 15 min RTO is for disaster recovery. The
  target is p99 20 s from the owner's death to the successor accepting commands
  for the game: the claim committed and STATE pushed to every seat attached at
  that moment. It is a server-side number. A seat whose edge was the dead node
  (1/N of seats) must also reconnect, and that client time is not in the 20 s.
  - **Absence (§6.3), defined.** "The owner has been absent for at least one
    TTL" (author-proposed, not an owner decision) means no `node/{id}` key has been seen since the last refresh the
    observer saw, which is the moment the key expires. It adds no TTL after
    expiry. This is a liveness rule only; safety still comes from the claim's
    seq condition, so a premature takeover costs a retry, not a fork.
  - **Arithmetic, owner dies just after a refresh.** The key expires 4 to 6 s
    after death; the 2 s poll detects it by 8 s; the first sweep runs at
    detection, and a game missed through index lag is found on the next sweep,
    5 to 10 s later, so by 18 s. The sweep interval inside that range is not
    fixed yet, and it decides whether the target passes. Adoption (load, fold, claim, STATE) must then
    finish within the remaining 2 s at p99, and in under 12 s for a game the
    first sweep finds.
  - **Not budgeted: finding the new owner.** The target counts STATE pushed to
    seats attached at that moment. Edges must learn the owner changed and
    re-attach (§6.5); the dead peer stream's keepalive timeout and the stale
    `game/{id}/owner` hint until the successor rewrites it are not in the
    8 + sweep + 2 s arithmetic. The target cannot be checked until that path
    has a budget.
  - **Mass adoption is the risk.** A dead node can hold tens of thousands of
    games. The adoption rate, adoption pool width and the claim dwell (a
    successor that dies inside the dwell holds its games for the dwell) are
    stage 2 build parameters, and each is set so the p99 above holds. If G-E
    shows it cannot hold, the sweep interval or the TTL is shortened, or the
    owner revisits the target. None of these is measured.
  - **First-move timeout.** The shortest is 15 s (`internal/clock/clock.go:148-153`,
    games under 30 s estimated, i.e. ultrabullet), and a 20 s bullet game's
    limit equals the target. A game with no move yet can therefore reach it
    during failover, and an ultrabullet game can reach it before the target. GS-9's
    service-record gaps (GS-9 §5, first-move deadline) credit that time once a dead-owner rule exists (they are per
    cluster today); GS-9 also aborts every game in an
    adoption longer than T (2 min). Stage 2 must scope those gaps by owner
    and add the dead-owner rule to GS-9.
- **Deploy drain (D5).** The owner stops accepting commands (`NOT_OWNER`),
  flushes, the successor claims at the quiesced head, and the draining node
  leaves membership so it is never "alive but not running". If the successor
  dies mid hand-off, ordinary takeover applies after membership expiry.

### 6.5 Routing between nodes (#173)

- **Attach, not presence.** An edge sends the owner `Attach{game, seat, user}`
  and `Detach`; the owner pushes frames to each seat's edge. No per-user key in
  Redis. When the owner changes, each edge re-attaches, and the new owner pushes
  STATE to both seats on attach. This is what lets a client with an unacked MOVE
  recover with no resend (ADR-19 (a)).
- **The edge never retries a command.** On a stream break or an owner change it
  answers every pending command with `ERROR{INTERNAL}`.
- **Finding the owner.** In-memory cache, then the Redis hint `game/{id}/owner`
  (TTL longer than the longest game), then the stream's last claim; a node that
  is not the owner replies `NOT_OWNER{hint}`.
- **Move path.** The edge stamps receipt (#183) and sends `age_ms`; the owner
  computes receipt time from its own clock minus `age_ms` minus an estimated
  edge to owner transit, so remote seats are not charged the hop (NFR-1's 50 ms
  clock drift). The proposed budget is p99 under 5 ms for one traversal of the
  link (edge to owner, or owner to edge), so a remote move spends up to 10 ms of
  the 150 ms p99 ack budget (MASTER-PLAN IX.1). The 10 ms is a sum of two
  budgets, not a measured p99. The edge-to-owner transit estimate used to stamp
  receipt time gets its own error bound in the stage 2 build, inside NFR-1's
  50 ms drift. It is a proposal with no
  measurement behind it. If nodes span data centres (availability zones),
  latency between them can be single-digit milliseconds, which can exceed it, so
  G-E measures same-zone and cross-zone placement separately.
- **Peer streams.** (N-1)/N of seats are remote at N nodes, so this path is the
  normal one. Streams are mutually authenticated (the mechanism, mTLS or
  tokens, is chosen in the stage 2 build), keepalive-checked, and carry a
  bounded queue per stream (as `pump.go`), so a slow peer never blocks a session
  actor.
- **Cross-node MATCHED.** The seek record gains `edge_node` and `conn`
  (`Seeker` and `Enqueue` change). The edge installs its route before it
  forwards MATCHED, so an early MOVE does not hit `NOT_OWNER`. A waiting seeker
  polls the index while its seek is pending, so a pairing node that dies after
  the opening batch does not leave the seeker waiting forever.

### 6.6 Q-GS2 alternatives considered

Consistent hashing by `game_id` (MASTER-PLAN IX.2 "sharded by game_id") moves
live games whenever membership changes. Claim-based ownership moves a game only
when its owner is gone, so a node joining never disturbs a live game. That is
why this spec uses claims.

### 6.7 Failure modes and tests (stage 2)

| Failure | Behaviour | Test (#203) |
|---|---|---|
| Stale owner after takeover | I9: `ErrNotOwner`, the session closes | two sessions on one store, the old one keeps writing, including across a conflict retry |
| Two nodes both try | One claim wins by seq; the other defers | two simultaneous adopts |
| Redis lost or wiped | Play continues; takeover waits for stable membership | Redis wiped mid-run |
| Store-only or peers-only partition | See §6.3 | partition injection (new harness piece) |
| Owner dies, nobody connected | The successor adopts, arms the timer, the flag ends the game (finding from #212) | kill a node, let the clock run out, expect GAME_END |
| Edge dies | The owner treats the seats as disconnected; the client reconnects anywhere | kill an edge |
| Adoption slower than a first-move timeout | GS-9's service-record gap credit, once a dead-owner rule exists (§6.4, D3) | slow adoption test |

The harness needs fake membership and partition injection first (plan step 3).

## 7. Plan, in order, one PR each, each with an independent review

**Stage 1**
1. **Store API.** `Append` and `AppendBatch` take index operations; three
   index tables; UUIDv7 game ids; `State.Players`; table checks in `store.New`;
   MemStore support; the contiguity tests against both stores.
2. **Recovery.** `startGame` (in `Server`) as the only constructor, the
   always-armed deadline timer, adoption at start, AUTHENTICATE lookup with
   `user_recent_games` replacing the in-memory `missedEnds`, half-terminal
   repair. The #203 single-node crash phase. Uses `relates to` for #98.
   Built as #230 (UUIDv7 ids, `State.Players`, no self-pairing), #232 (index
   writes), #233 (`startGame`, adoption), #234 (AUTHENTICATE from the index,
   `RepairIndex`), #236 (crash phase) and #237 (e2e restart check).

**Stage 2 (D2 to D5 decided 2026-12-01; built after stage 1 ships and the first-beta shape is decided)**
3. **#263, the claim event and the harness pieces.** Fail-closed unknown-event
   rule, a minimum-reader version with route-away for a node that cannot read a
   game (#187's unbuilt fix direction), the codec event, fake membership and partition injection.
4. **Ownership guard, membership and takeover.** I9 enabled.
5. **Routing (#173).** Peer streams, attach, `NOT_OWNER`, cross-node MATCHED.
6. **Adoption sweep, drain and the chaos test** of the XII.2 gate.

#98 and #173 close only when step 6's harness phase passes.

## 8. Decisions for the owner

**Needed before stage 1 code**
- **D1. Index tables and ADR-16.** Recommended: three small DynamoDB tables
  (live games per user, live games per shard, recently ended per user), written
  in the opening and ending transactions, recorded as an
  ADR-16 amendment limited to "live-game index hints" that ratifies nothing else
  about the platform. Alternatives: Redis only (not durable, so a Redis loss
  strands players and games, failing the zero-loss gate); a scan of
  `game_events` (cost grows with history).
- **Q1. Restart downtime on the clock.** Recommended: accept today's rule
  (downtime charged to the player on move) for stage 1, shipping only while
  rated play is off, and design the credit with #207 before stage 2. Alternative: land #207's credit first, so a restart
  never costs a player a game. Stage 1 ships earlier under the recommendation.

**Needed before stage 2 code. DECIDED by the owner on 2026-12-01, all four as recommended.** "Recommended" means the recommendation in the previous version of this section. Text marked author-proposed was added afterwards and is not part of what the owner decided.
- **D2. DECIDED.** Claim at every adoption, never at the opening. The
  alternative (a claim in every opening batch) makes every game need the claim
  event on a rollback, a one-way door at launch. The rollout needs a fail-closed rule for
  safety-relevant event types first (§6.1). Issue #187 is closed: only its typed
  `ErrUnknownEvent` part shipped (#260). The safety-relevant versus skippable
  split is not built and is tracked as #263; it needs its own owner decision.
- **D3. DECIDED.** Redis loss never stops play. The alternative (self-fence
  after a refresh gap) pauses every game on every Redis blip. The cost accepted:
  a node that dies during a Redis outage leaves its games frozen until
  membership returns. GS-9 does not define this case. Its gaps are per cluster (store
  outage, pause, restart or deploy of the whole service), so a dead owner among
  live nodes, or a Redis outage, is no gap, and nothing credits, caps or voids
  that time today. Stage 2 must add that rule to GS-9 (a new section; §12 only
  lists the changes) before build. The expected rule (credit up to T, void beyond) is author-proposed,
  not decided. A Redis outage together with a node death is a double failure,
  outside NFR-2's single-node guarantee.
- **D4. DECIDED.** Direct gRPC streams between nodes, for remote seats only.
  Recorded in MASTER-PLAN ADR-21, which says what it does not decide.
- **D5. DECIDED.** Deploy as an explicit hand-off (§6.4), not as a node loss.
  The hand-off writes a claim, so it needs every node to read claims first
  (§6.1, D2). The first deploy of the stage 2 binary therefore cannot hand off:
  it ships as a release that reads claims and writes none, deployed as a node
  loss, and hand-off is turned on only once every node runs it. The unbuilt fail-closed rule (see D2) is a
  prerequisite of D5 as well as D2. The staged first deploy is author-proposed,
  not part of the owner's decision.
  A node loss costs up to the 6 s membership TTL, plus the 2 s poll, plus the
  5 to 10 s sweep of the owner index (§6.4), plus the adoption itself: up to
  about 18 s before adoption starts (§6.4, failover target). These timings are proposals, not measurements (G-E).
  Author estimate, not part of the decision: at 200k live games every deploy
  would look like a crash, which is why hand-off is preferred.

These are the owner's decisions. Review by other streams is not recorded.

## 9. Review of v0.1: what changed

| v0.1 finding | Answer in v0.2 |
|---|---|
| B1 I9 false because `exec` retries across the claim | §6.2 guard before every append and reload |
| B2 Redis loss fences the fleet; claim storms | §6.3 no fencing on Redis loss, hysteresis, dwell, isolated heartbeat |
| B3 join timer aborts live games; slow adoption exceeds first-move timeout | §4.2 join timer only for `pair`; §6.4 GS-9 gap credit |
| B4 index key schema, API and stranding holes | §4.3 separate tables, time-ordered key, one transaction, live only; §6.4 verified hint |
| B5 failover story contradicts ADR-19 | §4.5, §6.5 no resend, STATE on attach |
| Rolling deploy and rollback | §6.1 takeover-only claim, fail-closed rule, one-way door |
| Clocks, partitions, drain, peer streams, plan order | §6.3 to §6.5, §7 |

## 10. Specs that change when this is accepted

GS-3 §3.5 and §6 (the ownership guard, stage 2); GS-7 `State.Players` and
UUIDv7 game ids (stage 1); GS-6 §3.2, §3.4, §5, §6.3
(AUTHENTICATE lookup in stage 1; reconnect to another node in stage 2); GS-7
§3.5 (the rebuilt game's timers); GAME-SERVER Q-GS2 (closed by this spec);
PROTOCOL §4A (the claim event, stage 2); ADR-16 (D1); MASTER-PLAN ADR-21 (D4, stage 2).

## 11. Not decided here

The load balancer and TLS termination; the cloud product behind Redis; the
final shard count and adoption concurrency (configured and measured in G-E);
clock credit after a store outage (#207).

## 12. Review of v0.2: what changed in v0.3

| v0.2 finding | Answer in v0.3 |
|---|---|
| The ending transaction could not name its index keys | §4.3 UUIDv7 game ids, `game_id` as the sort key, `State.Players` |
| Removing `missedEnds` regressed result delivery | §4.3 `user_recent_games`, same retention and consume-once behaviour as today |
| The `owner_node` GSI missed games that never failed over | §4.3 `owner_node` written at the opening; §6.4 eventual consistency |
| Other ending write paths, table checks, consistent reads | §4.3 rule for any write containing `GameEnded`, `store.New` checks, `ConsistentRead` |
| Transport state of adopted games, where `startGame` lives | §4.4 |
| A failed AUTHENTICATE lookup, an ambiguous opening | §4.4 |
| Restart downtime flags games on every deploy | §4.5 stage 1 ships only with rated play off, until #207 |
| Zombie old incarnation versus D2 | §4.1 incarnation id; §6.1 claim at every adoption |
| Stage 2 liveness gaps | §6.3 |
| Adoption order | §4.4 budget and bounded concurrency; deadline-first needs a fold, so not specified |

The periodic reconciliation of stale index rows and the shard count are left to
G-E (§11).

## 13. v0.4: drift corrections to the stage 1 build

v0.4 changes no decision. It corrects stage 1 text that the build (#230 to
#237) did differently, so this spec of record matches the code:

- §4.2: `startGame` takes the time control and players instead of a `role`;
  the join timer is armed by `deliverMatched`.
- §4.3: index writes go through `IndexedStore.AppendIndexed` and
  `RepairIndex`; `Append` and `AppendBatch` are unchanged. The plain-write
  fallback on a deterministic index refusal, and `Server.SetIndex`, are added.
- §4.3 "Recently ended": the consume-once rules as built (row deleted after a
  live GAME_END or a RESYNC; at most 32 rows per login).
- §4.4: the seat comes from the stream, not the index row (review N5 on #234);
  the refusal and row-deletion rules of #234; the claim that a refused login
  stops a second SEEK is removed (no such guard exists, #105).
- §5: acceptance status. §7: the PRs that built step 2.
