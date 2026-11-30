# Game-server GS-6 — WebSocket transport & connection lifecycle (implementation spec slice)

| Field | Value |
|---|---|
| Spec ID | SPEC-S2-GAME-SERVER-GS6 (implementation slice of SPEC-S2-GAME-SERVER §3.5/§3.6/§3.1) |
| Owner | S2 Real-time |
| Status | RATIFIED |
| Version | 0.1 |
| Last updated | 2026-10-15 |
| Implements (master IDs) | X-2, F-01 (Play Online end-to-end), F-01.5 (reconnection), NFR-7 (persist-before-ack), NFR-5, ADR-12, ADR-14/15 (codec over cgo) |
| Depends on | GS-1/2/3 (session + pipeline + engine legality), GS-4 (durable store), GS-5 (matchmaking), GS-3b (resign/abort/draw session commands), the codec seam incl. the GS-6a message seam. **All merged** (GS-6a = PR #51; GS-3b = PR #53). |
| Gates it feeds | **The first chunk after which a move travels browser→server→browser** — the F-01 vertical slice's transport. Does NOT by itself make a lettered gate green (a *rated* game still needs G-B anti-cheat + G-C rating). |

> **The milestone chunk — but it carries a codec-seam prerequisite (GS-6a).**
> GS-6 is the WebSocket edge that finally connects the merged pieces (engine,
> codec, session, store, matchmaking) to a real client socket. Like GS-4 needed
> GS-4a (a `game.Event ⇄ §4A bytes` seam), GS-6 needs a **client/server MESSAGE
> seam**: the Go codec today exposes only frame→frame reencode
> (`ReencodeClient/Server`) and the event seam — it has NO way to decode a
> `ClientMsg` to typed Go fields (to read `Move{game_id, ply_expected, uci}`) or
> encode a `ServerMsg` from Go fields (to build `MoveAccepted{…}`). That seam
> (**GS-6a**) must land first, keeping §4A encoding in Rust (NFR-5). This slice
> specifies BOTH the seam prerequisite (§3.0) and the transport (§3.1+).

## 1. Purpose & scope

Accept WebSocket connections, authenticate them, and wire the frozen
SPEC-S2-PROTOCOL message flow to the already-built server behavior: `SEEK` →
GS-5 matchmaking → `MATCHED`; `MOVE` → GS-1 pipeline/GS-3 session → `MOVE_ACCEPTED`
/`MOVE_REJECTED`; `STATE` resync on reconnect; `PING`/`PONG` heartbeat; the clock
`TickFlagCheck` driven on a timer; and graceful teardown. The server stays the
sole authority — clients send intents, never truth (§3.1 of the parent spec).

**In scope (GS-6):**
- **GS-6a — the client/server message seam** (prerequisite, §3.0): `DecodeClient`
  (frame → typed `ClientMsg` fields) and `EncodeServer` (typed `ServerMsg` fields
  → frame) across the `codec-cgo` C-ABI, mirroring the GS-4a event seam, with its
  own golden-vector parity + ABI-fuzz tests. §4A stays in Rust (NFR-5).
- A `services/game-server/internal/transport` (or `cmd/`) package: a WS server
  (proposed `nhooyr.io/websocket` — Q-GS6a, behind a `Conn` interface so the
  choice is reversible) with one goroutine per connection (ADR-12),
  `AUTHENTICATE` handshake, and a connection↔(game, seat) registry.
- **Message dispatch:** decode each inbound frame via the seam, route by type to
  the matchmaker (`SEEK`) or the seat's live session (`MOVE`, `RESIGN`, `ABORT`,
  `OFFER_DRAW`, `TAKEBACK`), encode and send the authoritative `S→C` reply.
- **MATCHED delivery:** on a GS-5 pair, send `MATCHED{start_state}` to BOTH seats'
  connections (the transport owns the seat→connection map; the matchmaker returns
  the `Match`).
- **Reconnection (§3.5):** a dropped client re-opens, re-`AUTHENTICATE`s, sends
  its last `ply`; the server replies `STATE{fen,turn,clocks}` folded from the
  durable stream (any node can serve it — GS-3 rebuilds from GS-4). The
  disconnected seat's clock keeps running; `TickFlagCheck` ends the game `FLAG`
  if it flags before the seat reconnects.
- **The ghost-claim / join-timeout (GS-5 follow-up):** a seat that is `MATCHED`
  but whose connection never joins within a window is aborted — this is where the
  GS-5 "a game created from a just-expired seeker" residual is resolved.
- **Heartbeat + teardown:** `PING`/`PONG` liveness; on close, unbind the seat
  (the game persists in the store; the seat may reconnect).
- Config: listen addr, auth, reconnect/abort windows, heartbeat interval — all
  config, not hard-coded (§3.5).

**Out of scope (later chunks — do NOT start):**
- Rating (X-4, G-C) and anti-cheat (X-5, G-B) — a *rated* game needs these; GS-6
  carries unrated/rated frames but the rating event is appended by X-4.
- The web **client** (S4 `clients/web`) — GS-6 is the server edge; a minimal
  client to exercise it end-to-end is Q-GS6d (scope in or defer).
- Sharding/routing across nodes (§6.3, Q-GS2) — G-E.
- Rematch flow, spectating.

## 2. Requirements traced

| Requirement | Where |
|---|---|
| §3.1 connection + session lifecycle | §3.1 — WS accept, AUTHENTICATE, bind, teardown. |
| §3.6 persist-before-ack (NFR-7) | §3.3 — MOVE is acked only after the pipeline's durable append returns. |
| §3.5 reconnection + clock-aware forfeit (F-01.5, NFR-2) | §3.4 — STATE resync from the durable fold; clock runs while disconnected. |
| NFR-5 (one rules engine / one codec) | §3.0 — the message seam keeps §4A in Rust; the session owns legality via the engine. |
| F-01 end-to-end | §3.1-3.4 — SEEK→MATCHED→MOVE→…→GAME_END over the socket. |

## 3. Design

### 3.0 GS-6a — client/server message seam (prerequisite)

Add to `codec-cgo` (mirroring GS-4a's `pgc_encode_event`/`pgc_decode_event`):
- `pgc_decode_client(frame) → postcard(ClientMsg intermediate)` — the Go side
  reads typed fields (Seek pool/time-control/rated; Move game_id/ply/uci; etc.).
- `pgc_encode_server(postcard(ServerMsg intermediate)) → frame` — the Go side
  builds Matched/MoveAccepted/MoveRejected/State/GameEnd/Pong/Error.
The intermediate reuses the postcard-of-struct approach proven in GS-4a (derive
`Serialize/Deserialize` on `ClientMsg`/`ServerMsg`, which the Go mirror matches,
pinned by golden vectors). §4A frame bytes are unchanged (freeze test). Go gains
`codec.DecodeClient`/`codec.EncodeServer`. (Could be its own PR like GS-4a; see
Q-GS6b.)

### 3.1 Connection lifecycle

Accept WS → first frame MUST be `AUTHENTICATE{token}` (X-3 validates; a seed/stub
auth until X-3, Q-GS6c, behind an `Authenticator` interface like GS-5's
`RatingSource`). On success the connection is a known `user_id`; it may then
`SEEK` or (reconnect) resync. One goroutine per connection reads frames; a
per-connection write pump serializes outbound frames (no concurrent writes to one
WS). Teardown unbinds the seat; the game is untouched (it lives in the store).

**Write pump (#91).** `Handle` wraps every connection in a `pumpedConn`
(`pump.go`), and the seat/user maps store that wrapper, so every outbound frame,
from the connection's own handler, the other seat's fan-out, or the flag ticker,
goes through it. `Write` only enqueues on a bounded queue (64 frames) and never
blocks; one writer goroutine per connection drains it in order, each frame under
a 5 s write deadline. A slow consumer is disconnected, not waited on: a full
queue, or a write that fails or passes its deadline, closes the connection. The
game keeps running under the clock and the player reconnects (STATE resyncs), so
a peer that stops reading can never stall the opponent's handler or the flag
ticker. Closing never blocks the caller: the connection is marked closed at
once and the socket's closing handshake runs on its own goroutine. On `Handle`
return the queue is flushed before the close, so a final frame such as the
auth-failure `ERROR` still reaches the client; the frame in flight keeps its own
deadline and the rest of the flush shares one, so a stalled peer's teardown
takes at most two deadlines.

### 3.2 Dispatch & matchmaking

- **Rated play is a server switch (#179), off by default** (`Server.SetRatedEnabled`). While it is off, a `SEEK` with `rated=true` is refused with `ERROR{PROTOCOL_VIOLATION}` ("rated play is not available"), logged, before the pool lookup, with nothing enqueued and no game created. The connection stays open. MASTER-PLAN Part V: nothing ships to a rated environment until G-A, G-B and G-C are green, so the server, not the web client, enforces it. Nothing enables it yet; the operator setting arrives with the rating service (X-3).
- `SEEK` is validated BEFORE enqueue (#93): `pool_id` must be in the pool
  catalogue (interim: `transport.DefaultPools`, until `GET /v1/pools`, X-13; see
  GS5 §3.1) and `time_control` must equal that pool's, else
  `ERROR{PROTOCOL_VIOLATION}`. The pool's control must also resolve; a catalogue
  entry that does not is a server misconfiguration, so it is `ERROR{INTERNAL}`
  plus a log line. Every refusal is logged, and nothing is enqueued, so a client can
  never impose a clock on a waiting opponent, and a bad control can never create a
  durable game that fails to start. The resolver bounds every component (base
  ≤ 3 h, increment ≤ 3 min, daily ≤ 14 days, each checked before scaling to ms,
  so no overflow) and runs `clock.TimeControl.Validate`.
- `SEEK` admission (#105, GS5 §3.5): after those checks and before enqueue, a SEEK is
  refused with `ERROR{PROTOCOL_VIOLATION}` "already in a game" while the user has an
  engaged live game (their turn, or a move in the last 15 s), as Lichess does. A
  user has one pending seek: a new SEEK cancels the old one, and a closing
  connection cancels its own.
- `SEEK` → `matchmaker.Seek(ctx, seeker)`. On a `Match`, the transport delivers
  `MATCHED{start_state}` to BOTH seats by looking up each player's connection in
  a `userID → conn` map (bound at AUTHENTICATE) — NOT a seat→conn map, because
  the already-waiting seeker's handler has already returned (enqueued), so it must
  be reached by user id, not through its own goroutine. The transport then
  `GetOrCreate`s the game's live `Session` via the **`Registry`** (the node's live
  set of sessions keyed by game id; builds from the durable stream on first touch,
  §6.3 no node affinity).
- `MOVE` → the seat's `Session.SubmitMove`; the session's outcome
  (`MoveAccepted`/`MoveRejected`/flag→`GameEnd`) is encoded and sent. Persist
  happens inside the pipeline BEFORE the ack (NFR-7) — the transport sends only
  after `SubmitMove` returns success.
- `RESIGN`/`ABORT`/`OFFER_DRAW`/`TAKEBACK` → the matching **GS-3/GS-3b `Session`
  command** (`Resign`/`Abort`/`OfferDraw`/`Takeback`; `AcceptDraw` is reached via
  a second `OFFER_DRAW` from the other seat — §4A has no distinct accept code, so
  the session's mutual-offer path turns it into the agreement). A command's
  typed error (`ErrAbortTooLate`/`ErrNoDrawToAccept`/`ErrGameNotLive`) maps to a
  `MOVE_REJECTED`/`ERROR` reply.

### 3.3 Move hot path & persist-before-ack

The transport does NO game logic (NFR-5): it decodes the intent, calls the
session, encodes the authoritative result. The pipeline already guarantees
persist-before-ack and seq-conflict recovery (GS-4); the transport must not ack a
MOVE until `SubmitMove` returns, and must send the EXACT authoritative fields the
session returns (never a client-asserted clock/result).

**Transport state and locking (#174).** No per-move or per-ending path may take a
node-wide lock or iterate a map sized by the node's games or connections.
- *Per-game state* (the seat-to-connection bindings, the seat-to-user index, the
  join signal and the GAME_END claim) lives in one entry per game in a table
  sharded by game id. MOVE, a game ending and `dropGame` each take one shard's
  lock and do O(seats) work. `seatOf` checks the two seats of the one game.
- *User-keyed state* (the user's current connection, the games they are seated
  in, missed endings) is under one separate lock. It is touched at AUTHENTICATE,
  MATCHED, disconnect and game end, never by MOVE. A disconnect visits only the
  games its user is seated in, and `dropGame` finds a game's users from the
  game's own entry.
- *Lock order* is the user lock, then a shard lock. No path holds a shard lock
  while taking the user lock, and no lock is held across a send, a store call or
  an engine call.
- *The `Registry`* lock guards only its maps. A session build (store read,
  engine fold, first appends) runs outside it, once per game (concurrent callers
  share the build), and is bounded by a 10 s deadline. A `Drop` or `CloseAll`
  during a build discards the result, so a dropped game never reappears live.
  A panic in a build fails its waiters with an error and leaves the game
  buildable again. A reconnect resync binds a seat only while the game's session
  is still registered, so a bind that loses the race with `dropGame` leaves no
  entry behind.
- `BenchmarkMoveLookup` and `BenchmarkEndAndDisconnect` show the per-operation
  cost is flat from 100 to 200,000 unrelated games.

### 3.4 Reconnection & clock-aware forfeit (§3.5) — server-push, Option A

§4A has NO client resync/state-request message (`STATE` is server→client only),
so reconnection is **server-initiated**: on a successful (re-)`AUTHENTICATE`, the
server looks up any live game the user is seated in (a `userID → game` index,
populated at MATCHED), rebinds that seat to the NEW connection, and pushes
`STATE{fen,turn,clocks}` folded from the durable stream (authoritative; any node,
GS-3 folds from GS-4). The client sends nothing to trigger this — the earlier
"sends its last ply" wording was vestigial and is corrected here. The
disconnected seat's clock keeps running; the timer-driven `TickFlagCheck` ends the
game `FLAG` (or `TIMEOUT_VS_INSUFFICIENT`) if it flags first. The
MATCHED-but-never-joined case (GS-5 ghost-claim residual) uses the join-timeout →
abort path.

**Ended games (#102).** `GAME_END` reaches only the connections bound when the
game ends, and the live session is then dropped, so two paths keep the result
reachable. Both answer with the existing v1.3 `STATE` (`status` ENDED,
`result_vector`, `termination`, no running clock), rebuilt from the durable
stream without a live session (no wire change):
- **Missed ending, pushed on AUTHENTICATE.** A seat that did not get `GAME_END`
  live (offline, or its write refused) is recorded per user. Its next
  `AUTHENTICATE` on this node pushes that ended `STATE` once; a push that fails
  (store error, refused write) is recorded again for the next `AUTHENTICATE`. A
  seat whose `GAME_END` write was accepted is not pushed the ending again (it may
  already be seeking a new game). Accepted means queued, not delivered: a
  `GAME_END` queued to a half-open socket just before it drops is lost, which is
  why the client RESYNCs its game after every reconnect (WEB-F01 §3.4).
  Retention: 24 h, at most 100 000 records (oldest dropped first), expired in
  insertion order. The record is node-local, like the reconnect index: a
  reconnect to another node gets no push, but its RESYNC is served there once
  the game has ended.
- **RESYNC{game_id} of an ended game** the user was seated in (checked against
  the stream's `PlayerJoined`, before any engine replay) returns the ended
  `STATE` at any time, with no retention window: the stream is the record. Every
  RESYNC the caller may not see (a live game it is not seated in, an ended game
  it did not play, an unknown id) gets the same `ERROR{UNKNOWN_GAME, "no such
  game"}`, so RESYNC cannot tell other players' games apart. A store failure is
  `ERROR{INTERNAL}` and logged, never "no such game". After the push window,
  RESYNC is the way back, on any node, for an ENDED game. Lookups of games not
  live on this node (RESYNC, or MOVE, of an ended game) read the stream, so each
  connection may make 20 per minute; past that it gets `ERROR{RATE_LIMITED}`
  without a store read (connection-wide limits are #104). A game still LIVE on
  another node answers `UNKNOWN_GAME` here: there is no node routing yet (G-E),
  so resuming it needs the reconnect to reach the node that holds it.

### 3.5 Heartbeat, flag-forfeit & teardown

The transport drives the idle/disconnect **forfeit** path, which GS-3 delegates
to the caller ("the session does not own a ticker", Q-GS3C): a per-game flag
timer (still called "the ticker" below) checks the game when its clock can run
out, charging elapsed-since-last-move against the side to move; if that flags,
the session ends the game (`FLAG` / `TIMEOUT_VS_INSUFFICIENT`) and the transport
broadcasts `GAME_END` to both seats.

**It sleeps until the deadline, it does not poll (#182).** After every command
the session publishes `NextTick`: the first instant a check can end the game
(`game.NextTickMs`: `LastChangeTS + remaining + PerMoveMs + 1` for the side to
move, or `LastChangeTS + firstMoveTimeout + 1` before both seats have moved),
and signals the timer when it changes. The timer sleeps until that instant and
re-arms on each signal, so a move that hands the clock to a side with less time
moves the check earlier. A flag therefore lands at the instant the clock runs
out (within timer and scheduling latency; the test bound is 50 ms), and a game
whose clocks are far from zero costs no check, snapshot or wakeup. A game with
no deadline (clock not running) sleeps until a command changes that. A session whose projection may be behind the store (unconfirmed write, or after a panicked command) publishes a deadline 1 s away instead, so the next check reloads it first.
`flagInterval` (config, default 1 s) is now only the base for retries and for
the repair of an ended game below. The ticker is armed at MATCHED and exits
when the game is gone (ended by any path, or its session stopped and no
replacement was opened), so there is exactly one driver per
live game and it stops with the game — this is also what reclaims a game whose
players both disconnect (the session + goroutines + indices are freed, not
leaked). Without this driver a disconnected or stalled player's clock would run
forever and the game would hang; it is NOT a deferred limitation.

**The ticker never gives up on a live game (#97).** Because it is the game's
only forfeit driver, it exits only when the game is gone or the server shuts
down (its root context is cancelled). A failed check (a store or engine
outage, or a flag write that failed) changes nothing in the session: the
session adopts state only after a successful write, so the next check decides
the flag again from the unchanged state. A check that fails because the game
was dropped mid-check is a normal end, not a failure. Failed checks are retried
with backoff counted in whole `flagInterval`s: one failure retries one interval
later; after that the backoff doubles per consecutive failure up to
`flagBackoffMax` (config, default 5 s, rounded down to whole intervals), and
each wait is jittered over the upper half of the backoff so games that failed
together do not retry together. A retry already scheduled is not moved by a
deadline signal. A flag therefore lands at most `flagBackoffMax` plus one
interval after the store comes back, plus any check still in flight, which is bounded by the
5 s read bound. A node logs one "failing" summary line at most every 30 s
while any game's checks are failing (how many games, the latest error). When
the failing set drains to zero, because games recovered or their tickers
exited, it logs one closing line, but only after a "failing" line, so a
flapping store gives at most two lines per 30 s. A
failed write that did commit is handled by the session's re-read (§5, #89,
#95). A check that keeps failing for a non-store reason (a corrupt stream, an
engine error) is retried the same way until shutdown, at one check per 5 s.

**Known limitation: clocks keep running through a store outage.** While the
store is down no move can be persisted, so the side to move cannot stop its
clock, and when the store returns the ticker flags every game whose clock ran
out meanwhile. Each failed check also holds that game's session actor for up
to the 5 s read bound. Whether clocks should pause, or flags get a grace
period, during a detected server outage is an open product decision (§10).

**The end broadcast cannot latch (#88).** One end path claims the right to
broadcast `GAME_END` and drop the game, so a client never gets two. That
broadcast reads on a server-owned context with a 5 s bound, never on the
triggering connection's, so a mover who disconnects right after the ending
cannot cancel the opponent's `GAME_END`. The frame's result comes from the
session snapshot, and the seat users from the in-memory user index, so no store
read can blank or degrade it. A call that does not broadcast releases the
claim. A caller that finds the claim held, or the game already dropped, sends
nothing itself: the holder is broadcasting to every bound seat, or already has.
So no client gets two `GAME_END`s. The ticker also asks whether the game is
OVER, not only whether this tick ended it. The session's end also republishes `NextTick`
(as ended), which wakes the timer: one `flagInterval` later it checks, so an
ended game whose broadcast did not go out is broadcast then, and dropped, and
it retries every interval after that. If that keeps
failing, the ticker drops the ended game after 10 failed broadcasts (counted
across any failed checks in between), and never
sooner than two broadcast read bounds' worth of intervals, so it cannot cut a
live broadcast short at any interval. It first records both seats as having
missed the ending, so each one's next `AUTHENTICATE` pushes the ended `STATE`
(§3.4). In every case the session, the seat and user indices, the claim, the
join signal and the ticker goroutine are reclaimed.

`PING{t}` → `PONG{t, server_t}` (liveness + RTT). On close, the connection's
seat is unbound (via `unbindAll`, which only drops bindings still pointing at
that connection, so a reconnect's rebind survives) but the game persists and its
clock keeps running under the flag ticker (reconnect window applies).

### 3.6 Client-mirror codec seam (added in this slice)

The GS-6a seam gave Go `DecodeClient`/`EncodeServer` (the server's directions).
This slice adds the mirror — `codec.EncodeClient` / `codec.DecodeServer`, backed
by new cgo `pgc_encode_client` / `pgc_decode_server` — which the SERVER never
uses (it only receives client frames and sends server frames) but a CLIENT and
the transport's own end-to-end test (which acts as a client) do. Additive C-ABI,
§4A bytes unchanged.

### 3.8 Observability (deferred to X-14) & dependency notes

The transport has no metrics yet, and logs only a few plain lines (the node's
rate-limited summary of failing flag checks, #97, and a forced drop of an ended
game, #88). The server-side failure points — `deliverMatched` session-build
failure, `handleMove` persist failure, `send`'s write error, the flag ticker's
`TickGameOver` error (retried with capped backoff, §3.5), and `dropGame` — have
no metric or alert today. These are the X-14 punch-list: wire a
log/metric at each when the observability stack lands, rather than scattering
ad-hoc logging now that X-14 would have to unify. Named here so the list is not
lost.

WS library: `github.com/coder/websocket` (the maintained successor to the
archived `nhooyr.io/websocket` — same codebase, API-compatible; migrated in this
slice while the import is isolated to one file behind the `Conn` interface,
Q-GS6a).

### 3.7 Known v1 limitations — RESOLVED by §4A v1.1 (ADR-17)

> **Update (§4A v1.1, ADR-17, SPEC-S2-PROTOCOL-V1.1):** both gaps below were
> closed by the owner-approved additive amendment — `RESYNC` (client 0x0A) makes
> reconnection client-requestable, and `DRAW_OFFERED` (server 0x87) push-notifies
> a pending offer. The transport now routes `RESYNC`→`STATE` and pushes
> `DRAW_OFFERED` to the opponent on a first offer. The text below is retained as
> the original v1.0 record of why the amendment was made.

Two gaps fell out of the frozen §4A v1.0 message set, recorded honestly rather
than worked around with an invented frame; both were slated for (and are now
closed by) the §4A v1.1 amendment:

- **Reconnection was server-push-on-auth, not client-requestable** (§3.4): §4A
  v1.0 had no `RESYNC` client code. (Closed: RESYNC 0x0A.)
- **A pending (non-ending) draw OFFER was not push-notified**: §4A v1.0 had no
  `DRAW_OFFERED` server code, so when a first `OFFER_DRAW` did not immediately
  end the game, the opponent was not proactively told. The offer WAS recorded
  (GS-3b `drawOfferBy` + the `DrawOffered` event) and acceptable — only the
  notification lacked a v1.0 frame. (Closed: DRAW_OFFERED 0x87.)

## 4. Interfaces & contracts

- GS-6a adds `codec.DecodeClient`/`codec.EncodeServer` (additive C-ABI, no §4A
  byte change). The transport consumes them + the existing `Session`/`Matchmaker`
  Go APIs — no change to those contracts.
- No new §4A shapes; no chess logic in the transport.
- The WS library choice (Q-GS6a) is isolated behind a small `Conn` interface so
  the dispatch logic is testable without a real socket.

## 5. Edge cases & failure modes

| Case | Behavior |
|---|---|
| First frame is not AUTHENTICATE | reject + close (no anonymous play). |
| MOVE on a game this conn is not seated in | `MOVE_REJECTED{NOT_YOUR_SEAT}` (the session/pipeline already enforces; the transport routes by its seat map). |
| Persist fails (pipeline error) | A store error does not prove the write failed (#89, #95): the session re-reads the stream (strongly consistent, up to 3 tries), and if its events are there the command happened and is acked normally (both seats, and `GAME_END` if it ended the game). Otherwise NO ack; `ERROR{INTERNAL}`, and the session adopts the store's state. If the re-read itself fails and a later resend of that move is re-acked while the game is still live, the opponent is sent the `MOVE_ACCEPTED` and `GAME_END` is broadcast to both seats once, then the game is dropped. (Clients must not resend `MOVE`, PROTOCOL §5; a client that gets `INTERNAL` should `RESYNC`.) |
| `MOVE` on an ended game (session dropped) | for a player seated in it, the duplicate-MOVE rule against the game rebuilt from the stream: a resend of a committed ply is re-acked, plus `GAME_END` (sender only) if that move ended the game; a new ply is `GAME_OVER`. Others keep `NOT_YOUR_SEAT` (#122). |
| Disconnect mid-game | seat unbound, clock keeps running; reconnect → `STATE`; flag if the clock expires first. |
| Store outage when a clock expires | the flag check fails and the session is unchanged; the ticker retries with capped backoff (default cap 5 s) for as long as the outage lasts, then flags the game and broadcasts `GAME_END` (§3.5, #97). |
| Game ends while a seat is offline | that seat's next `AUTHENTICATE` (within 24 h, same node) pushes `STATE{status=ENDED, result}` once; `RESYNC` returns it at any time (§3.4, #102). |
| MATCHED seat never joins (ghost-claim) | join-timeout → abort the game (resolves the GS-5 residual). |
| SEEK into an unknown pool, or with another pool's time control | `ERROR{PROTOCOL_VIOLATION}`, logged, no enqueue, no game (#93). |
| Catalogue pool whose time control does not resolve (misconfiguration) | `ERROR{INTERNAL}`, logged, no enqueue, no game (#93). |
| SEEK while engaged in a live game (#105) | `ERROR{PROTOCOL_VIOLATION}` "already in a game", logged, no enqueue (GS5 §3.5). |
| Concurrent writes to one WS | serialized by the per-conn write pump. |
| Peer stops reading (slow consumer) | its writes never block other handlers or the flag ticker: queue full (64) or one write past 5 s → that connection is closed; reconnect → `STATE` (#91). |
| Reconnect to a different node | works — the Session folds from the durable stream (no node affinity). |
| Oversized / malformed frame | the codec seam rejects it (typed error) → `ERROR{...}`, connection may be closed; never a panic (the seam's catch_unwind). |

## 6. Non-functional handling

- **6.1 move latency (NFR-1):** decode → session (which does the durable append)
  → encode; the append dominates (GS-4). One goroutine per conn, a write pump; no
  extra copies on the hot path.
- **6.2 no game loss (NFR-2):** truth is the store; a dropped socket or node loss
  loses only the ephemeral connection — the game resumes on reconnect from the
  fold.
- **6.3 scale (G-E):** goroutine-per-conn (ADR-12); sharding/routing by game_id is
  G-E (Q-GS2).

## 7. Security & abuse

- `AUTHENTICATE` first, always; the token is validated by X-3 (stub until then,
  Q-GS6c). A client field never carries truth (no client clock/result — the wire
  gives it none, T-1/T-2).
- Seek-flood / move-flood rate-limiting (Redis counters, ADR-10) — noted; a basic
  per-conn rate limit is in scope, tuning is later.
- WS origin check / TLS termination — config/infra; the server binds per ADR-12.

## 8. Test plan

- **GS-6a seam:** golden-vector parity (every `ClientMsg`/`ServerMsg` variant
  round-trips byte-identically through Go via the seam), ABI-fuzz, §4A-frame
  freeze — the GS-4a pattern.
- **Dispatch (no real socket):** a fake `Conn` feeds frames; assert SEEK→MATCHED
  to both seats, MOVE→MoveAccepted with the session's authoritative fields,
  illegal MOVE→MoveRejected, persist-fail→Error-no-ack.
- **Reconnection:** drop a conn mid-game, reconnect, assert `STATE` matches the
  folded truth; assert a seat that stays gone past its clock flags `FLAG`.
- **Join-timeout:** a MATCHED seat that never joins → the game aborts.
- **Heartbeat:** PING→PONG; silent conn past the window is closed.
- **End-to-end (the F-01 proof):** two in-process fake clients SEEK, get MATCHED,
  play a short game to a real GAME_END — all over the transport + the real
  session/store (DynamoDB Local) + matchmaking (Redis), gated like the other
  real-dependency tiers.
- **Hostile clients (#204, `hostile_test.go`):** against a live game, the black
  seat or an outsider sends truncated, empty, 1 MiB, unknown-code and
  garbage-UCI frames, moves out of turn or with a wrong `ply_expected`, commands
  for games that do not exist or belong to others, a second AUTHENTICATE, SEEK
  while seated, early draw offers and takebacks, floods of RESYNC and
  OFFER_DRAW, a cut-off frame then a drop, replays of valid frames, a client
  that stops reading, and every command after GAME_END. Each case asserts the
  victim's next move is still accepted, the stream holds exactly the honest
  moves with no ending event, every frame the victim received decodes, nobody
  gets GAME_END twice, and no goroutine outlives the game. `FuzzDispatch` feeds
  arbitrary bytes, or a valid message of any type aimed at the real game with a
  fuzzed ply and UCI, then requires a RESYNC from the victim to still get a
  STATE. Committed seeds replay in `make test`; CI fuzzes for 30 s per commit
  and 10 min nightly. Not covered here: connection caps, rate limits and the
  auth and idle timeouts (#104; they are not built), and a real socket (the
  tests use the fake `Conn`).
- `make test` green; the seam + e2e run in CI with the redis/dynamodb containers.

## 9. Acceptance criteria (Definition of Done)

- [ ] GS-6a message seam lands (DecodeClient/EncodeServer) with golden + fuzz +
      freeze tests green (may be its own PR — Q-GS6b).
- [ ] WS server: AUTHENTICATE handshake, goroutine-per-conn + write pump,
      seat↔conn registry, teardown.
- [ ] SEEK→MATCHED (both seats), MOVE→MoveAccepted/Rejected with the session's
      authoritative fields, persist-before-ack honored, RESIGN/ABORT/DRAW/TAKEBACK
      routed to the session.
- [ ] Reconnection: STATE resync from the durable fold; clock-aware forfeit;
      MATCHED-never-joined → abort (GS-5 ghost-claim residual closed).
- [ ] No chess logic in the transport (reviewer greps); no new §4A shapes.
- [ ] The end-to-end test (fake clients, real session/store/matchmaking) plays a
      full game SEEK→…→GAME_END over the transport, green in CI.
- [ ] `make test` green; CI services job green with redis + dynamodb containers.
- [ ] Makes no lettered gate green; it is the F-01 transport. A *rated* game still
      needs G-B (anti-cheat) + G-C (rating). Stated in the PR.

## 10. Open questions

> **Resolution status (this slice is RATIFIED + implemented):** Q-GS6a =
> nhooyr.io/websocket behind the `Conn` interface. Q-GS6b = GS-6a landed as its
> own PR (#51). Q-GS6c = `Authenticator` seam + `DevAuthenticator`. Q-GS6d =
> web client DEFERRED to S4 (GS-6 e2e uses in-process fake clients). Q-GS6e =
> reconnect/abort windows are config (`Server.joinTTL`, session `AbortBeforePly`).
> NEW seam added: a `TimeControlResolver` (dev `ConventionResolver` parses
> `blitz-5+3`/`custom-…`/`daily-…`) stands in until the REST `GET /v1/pools`
> expansion (X-13) lands — same placeholder-behind-a-seam pattern as the others.
>
> **QUEUED next: §4A v1.1 amendment slice.** The two v1 limitations in §3.7 (no
> client `RESYNC`, no server `DRAW_OFFERED`) are closed by a deliberate,
> owner-approved §4A amendment (new ADR, two message codes, codec + GS-6a-style
> seam + golden/parity) — timed BEFORE the web client freezes behavior against
> v1, so the freeze window (open while there are zero deployed clients) is used
> once and deliberately rather than eroded.


- **Q-GS6f — clocks during a store outage (OPEN, owner decision; #97).** While
  the store is down no move can be persisted, yet clocks keep running, so when it
  returns the ticker flags every game whose clock ran out in the meantime, and
  those players lose on time through no fault of their own. Options: (a) leave
  as is; (b) a grace period, so no flag lands within N seconds of the store
  recovering, where N is at least the outage length; (c) pause every live clock
  while the node detects a store outage, and resume on recovery. **Decided by the
  owner 2026-11-26: credit time for short outages, abort after long ones (#207).
  The design is SPEC-S2-GAME-SERVER-GS9 (DRAFT); until it is built, today's
  behaviour is (a).**
- **Q-GS6a — WS library.** `nhooyr.io/websocket` (modern, context-aware, smaller)
  vs `gorilla/websocket` (ubiquitous, battle-tested). **Proposed:
  nhooyr.io/websocket** (context.Context-native, cleaner read/write API fitting
  the goroutine-per-conn + write-pump model). Isolated behind a `Conn` interface
  so the choice is reversible and dispatch is socket-free testable.
- **Q-GS6b — GS-6a as its own PR?** The message seam is a `protocol/codec-cgo`
  change with its own fuzz/golden gate, like GS-4a. **Proposed: land GS-6a as a
  separate PR first** (reviewed as a codec change), then GS-6 the transport builds
  on it — keeps the codec change isolated and the transport PR focused.
- **Q-GS6c — auth before X-3.** The transport needs an authenticated `user_id`,
  but accounts/auth (X-3) is not built. **Proposed:** an `Authenticator` interface
  with a seed/dev impl (accepts a signed dev token → user_id) until X-3, mirroring
  GS-5's `RatingSource` seam. No transport change when X-3 lands.
- **Q-GS6d — minimal web client?** To exercise the transport end-to-end a human
  can *see*, a tiny web client (board + WS) helps. **Proposed: DEFER to an S4
  `clients/web` slice**; GS-6's own e2e proof uses in-process fake clients (no
  browser needed to prove the server edge). Flag because "first-playable by a
  human in a browser" needs this client, so it is the very next thing after GS-6
  if the goal is a visible demo.
- **Q-GS6e — reconnect/abort window durations.** Config, not frozen (§3.5).
  **Proposed:** sensible F-01 defaults (e.g. a short pre-first-move abort window;
  post-start, the clock itself is the forfeit timer) in config, tunable later.
