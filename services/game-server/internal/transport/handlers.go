package transport

import (
	"context"
	"errors"
	"log"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/matchmaking"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/session"
)

// defaultJoinTTL is the window a MATCHED seat has to send its first frame before
// the game is aborted (closes the GS-5 ghost-claim residual: a game created from
// a just-expired seeker whose connection never joins). Config via Server.joinTTL.
const defaultJoinTTL = 30 * time.Second

// defaultFlagInterval is how often the per-game flag ticker charges idle time
// against the side to move (§3.4). 1s is well under any real time control's
// resolution for forfeit purposes while being cheap (one actor command/game/sec).
const defaultFlagInterval = 1 * time.Second

// defaultFlagBackoffMax caps the delay between flag-check retries while the
// store or engine is failing (#97). A flag that could not be written is retried
// at least this often.
const defaultFlagBackoffMax = 5 * time.Second

// tickFailLogEvery is how often a node logs its summary of failing flag
// checks (#97): one line per node, not one per game, so an outage across many
// games does not flood the log.
const tickFailLogEvery = 30 * time.Second

// tickBackoff is the backoff after errs consecutive failed checks: the tick
// interval, doubling per failure, capped at max (and never below the interval).
func tickBackoff(iv, max time.Duration, errs int) time.Duration {
	if max < iv {
		return iv
	}
	d := iv
	for i := 1; i < errs && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// retryTicks is how many ticks to skip after errs consecutive failed checks.
// The backoff is counted in ticks, so it does not drift against the ticker:
// one failure retries on the very next tick. Beyond that the wait is jittered
// over the upper half of the backoff (intn(n) is uniform in [0, n)), so games
// that all failed in one outage do not retry in lockstep.
func retryTicks(iv, max time.Duration, errs int, intn func(int) int) int {
	n := int(tickBackoff(iv, max, errs) / iv) // ticks of backoff, >= 1
	low := (n + 1) / 2
	wait := low + intn(n-low+1) // in [ceil(n/2), n]
	return wait - 1
}

// tickFailLog is a node's summary of games whose flag checks are failing (#97).
// It logs a "failing" line at most once per tickFailLogEvery. Once the failing
// set drains to zero (games recovered, or their tickers exited), it logs one
// closing line, but only if a "failing" line went out since the last closing
// line. So a flapping store gives at most two lines per tickFailLogEvery. The
// zero value is ready to use.
type tickFailLog struct {
	mu        sync.Mutex
	failing   int // games currently retrying
	last      time.Time
	announced bool // a "failing" line was logged and not yet closed
}

// fail records a failed check; first is true when the game was not already
// failing.
func (l *tickFailLog) fail(first bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if first {
		l.failing++
	}
	if now := time.Now(); now.Sub(l.last) >= tickFailLogEvery {
		l.last, l.announced = now, true
		log.Printf("transport: flag checks failing for %d game(s), retrying with backoff; latest error: %v", l.failing, err)
	}
}

// clear records that a failing game stopped failing: it recovered, or its
// ticker exited (the game ended or was dropped, or the server is shutting down).
func (l *tickFailLog) clear(recovered bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failing--
	if l.failing > 0 || !l.announced {
		return
	}
	l.announced = false
	if recovered {
		log.Printf("transport: flag checks recovered")
	} else {
		log.Printf("transport: no flag checks failing (the last failing game's ticker exited)")
	}
}

// endBroadcastTimeout bounds the reads behind one GAME_END broadcast (and one
// flag tick). They run on the server's context, not a connection's (#88).
const endBroadcastTimeout = 5 * time.Second

// --- SEEK -> matchmaking -> MATCHED ----------------------------------------

func (s *Server) handleSeek(ctx context.Context, c Conn, st *connState, p *codec.SeekPayload) bool {
	if p == nil {
		s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "empty SEEK"))
		return true
	}
	// Rated play is a server policy, never the client's choice (#179): with the
	// switch off, a rated SEEK is refused before any pool lookup and nothing is
	// enqueued, so a client cannot start a rated game by setting a bit.
	if p.Rated && !s.ratedEnabled.Load() {
		log.Printf("transport: SEEK refused for user %s: rated play is not enabled", st.userID)
		s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "rated play is not available"))
		return true
	}
	// No proof, no new game: the only creation path is gated here, before any
	// pool lookup. ERROR{SERVER_BUSY} (wire v1.4): nothing was enqueued.
	if s.proofLapsed() {
		s.send(ctx, c, errorMsg(codec.ECServerBusy, "server busy"))
		return true
	}
	// The pool decides the clock, not the client (#93): refuse an unknown pool or
	// a time_control other than the pool's, and check the control resolves,
	// all BEFORE enqueue, so a bad value can never create a durable game.
	tcID, known := s.pools[p.PoolID]
	if !known {
		log.Printf("transport: SEEK refused for user %s: unknown pool %q", st.userID, p.PoolID)
		s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "unknown pool"))
		return true
	}
	if p.TimeControl != tcID {
		log.Printf("transport: SEEK refused for user %s: time_control %q does not match pool %q (%q)", st.userID, p.TimeControl, p.PoolID, tcID)
		s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "time_control does not match the pool"))
		return true
	}
	if _, err := s.reg.resolver.Resolve(tcID); err != nil {
		// The client sent exactly the pool's control, so a catalogue entry the
		// resolver rejects is a SERVER misconfiguration, not a client error:
		// INTERNAL to the client, and a log line for on-call.
		log.Printf("transport: pool catalogue misconfigured: pool %q time control %q: %v", p.PoolID, tcID, err)
		s.send(ctx, c, errorMsg(codec.ECInternal, "pool time control is invalid"))
		return true
	}
	// One live game per user (GS-5 3.5, #105): refuse while the user is engaged
	// in a live game. A game that cannot be read fails closed.
	if gid, engaged, err := s.engagedGame(ctx, st.userID); err != nil {
		log.Printf("transport: SEEK of user %s: reading game %s: %v", st.userID, gid, err)
		s.send(ctx, c, errorMsg(codec.ECInternal, "could not check your games"))
		return true
	} else if engaged {
		log.Printf("transport: SEEK refused for user %s: already in game %s", st.userID, gid)
		s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "already in a game"))
		return true
	}
	// One pending seek per user: this SEEK replaces the previous one, from any
	// connection.
	seeker := matchmaking.Seeker{
		SeekID:      uuid.NewString(),
		UserID:      st.userID,
		PoolID:      p.PoolID,
		TimeControl: tcID,
		Rated:       p.Rated,
	}
	mine := pendingSeek{poolID: seeker.PoolID, seekID: seeker.SeekID, st: st}
	if old, had := s.swapPending(st.userID, mine); had {
		_ = s.cancelSeek(old)
	}
	match, paired, err := s.mm.Seek(ctx, seeker)
	if err != nil {
		// It may have been enqueued before the error. Keep the record if the
		// cancel fails, so the next replacement or the close retries it.
		if s.cancelSeek(mine) == nil {
			s.clearPending(st.userID, seeker.SeekID)
		}
		s.send(ctx, c, errorMsg(codec.ECInternal, "seek failed"))
		return true
	}
	if !paired {
		// Enqueued, waiting for a partner. No reply frame — the client waits for
		// MATCHED (sent when a counter-seek pairs it; see below). If a newer SEEK
		// replaced this one while it was being enqueued, withdraw it now.
		if !s.isPending(st.userID, seeker.SeekID) {
			_ = s.cancelSeek(mine)
		}
		return true
	}
	// Paired: this connection is one seat; the other seat's connection (if its
	// owner is connected to THIS node) gets MATCHED too. Deliver to both. The
	// seats are bound (so the guard sees the game) BEFORE the records clear.
	func() {
		s.markMatching(match) // the guard sees these users until their game is bound
		defer s.unmarkMatching(match)
		s.deliverMatched(ctx, c, st, match)
	}()
	s.clearMatched(match)
	return true
}

// deliverMatched builds the live session, binds each seat to its player's
// connection, sends MATCHED to each connected seat, and arms the join-timeout.
// It is called from the handler of whichever seeker WON the pairing; the OTHER
// seeker's handler already returned (enqueued), so this reaches that waiting
// connection via userConns (by its user id from match.Players) rather than
// through its own handler.
func (s *Server) deliverMatched(ctx context.Context, _ Conn, _ *connState, match matchmaking.Match) {
	// Build (or find) the live session from the just-written opening stream.
	sess, err := s.startGame(ctx, match.GameID, match.TimeControl, match.Players)
	if err != nil {
		// S1 fix: the game exists durably but we could not stand up a session on
		// this node (bad time-control id, fold failure). Fail LOUDLY to each
		// connected player rather than leaving both hanging with no MATCHED.
		for _, uid := range match.Players {
			s.sendUser(ctx, uid, errorMsg(codec.ECInternal, "could not start game"))
		}
		return
	}
	snap, err := sess.StateSnapshot(ctx)
	if err != nil {
		for _, uid := range match.Players {
			s.sendUser(ctx, uid, errorMsg(codec.ECInternal, "could not read game state"))
		}
		return
	}
	// Register the join signal BEFORE binding, so the binds below (which close it)
	// are observed by the timer armed afterward (C1 fix).
	s.registerJoin(match.GameID)
	// Deliver MATCHED to each seat whose player's connection is on this node.
	for seat, uid := range match.Players {
		// Every connection of that player gets the game (Q-MM8). One that is not on
		// this node will STATE-resync on reconnect.
		for _, cc := range s.userConnsOf(uid) {
			// Bind the seat to that connection; this also closes the join
			// signal (markJoinedLocked), so the timer knows a seat really joined.
			s.bindSeatForUser(cc, uid, match.GameID, seat)
			s.send(ctx, cc, codec.ServerMsg{Type: codec.SMMatched, Matched: &codec.MatchedPayload{
				GameID: match.GameID, SeatIdx: seat, Opponent: opponentUser(match, seat),
				StartState: snapshotToStateBody(snap, seat),
			}})
		}
	}
	s.armJoinTimeout(match.GameID)
}

// armFlagTicker starts the per-game idle/disconnect FORFEIT driver (§3.4). GS-3's
// session does not own a ticker — "the transport/scheduler calls TickFlagCheck on
// a timer" — so the transport must drive it, or a disconnected/stalled player's
// clock runs forever and the game hangs (and its session/goroutines leak).
//
// It sleeps until the session's published deadline (session.NextTick: the
// instant the side to move flags, or the first-move timeout) and checks then,
// so a flag lands at the instant the clock runs out and no per-game work runs
// while no clock is near zero (#182). Every committed command republishes the
// deadline and wakes the timer, so a move that hands the clock to a side with
// less time re-arms it earlier. The flag ends the game (FLAG /
// TIMEOUT_VS_INSUFFICIENT) and we broadcast GAME_END + drop.
//
// It is the game's only forfeit driver, so it exits ONLY when the game is gone
// (ended and dropped by any path) or the server shuts down. A failed check (a
// store or engine outage, or a flag write that failed) is retried with capped
// backoff for as long as it takes (#97, GS-6 §3.5): the session adopts no state
// from a failed write, so the next check re-decides the flag from scratch. An
// ended game is checked one interval after it ends, to repair a GAME_END
// broadcast another path could not send (#88), and then every interval until
// it is broadcast or the drop bound is reached.
func (s *Server) armFlagTicker(gameID string) {
	iv := s.flagInterval
	if iv == 0 {
		iv = defaultFlagInterval
	}
	backoffMax := s.flagBackoffMax
	if backoffMax == 0 {
		backoffMax = defaultFlagBackoffMax
	}
	sess, ok := s.reg.Get(gameID)
	if !ok {
		return
	}
	// At most one ticker per game: it follows a replacement session itself.
	s.tickerMu.Lock()
	if _, running := s.tickers[gameID]; running {
		s.tickerMu.Unlock()
		return
	}
	if s.tickers == nil {
		s.tickers = make(map[string]struct{})
	}
	s.tickers[gameID] = struct{}{}
	s.tickerMu.Unlock()
	go func() {
		t := time.NewTimer(time.Hour)
		defer t.Stop()
		// Leave the running set on exit. A session registered for the game
		// meanwhile (a rebuild that saw this ticker still running and so armed
		// none) gets a ticker now, so a live game is never left without one.
		defer func() {
			s.tickerMu.Lock()
			delete(s.tickers, gameID)
			s.tickerMu.Unlock()
			if s.reg.rootCtx.Err() == nil {
				if next, ok := s.reg.Get(gameID); ok && next != sess {
					s.armFlagTicker(gameID)
				}
			}
		}()
		if s.tickerExited != nil {
			defer s.tickerExited(gameID)
		}
		tickErrs := 0  // consecutive failed checks
		startErrs := 0 // consecutive failed clock starts
		defer func() {
			if tickErrs > 0 {
				s.tickLog.clear(false) // exiting while failing: no longer counted
			}
			if startErrs > 0 {
				s.tickLog.clear(false)
			}
		}()
		// endFails counts GAME_END broadcasts that did not go out. A failed
		// check in between does not reset it (an ended game's checks do not
		// touch the store, so this needs a flapping store), so it counts failed
		// broadcasts, not consecutive checks. dropBound is when the ticker gives
		// up on an ended game it cannot broadcast: 10 failed broadcasts, and
		// never fewer than two read timeouts' worth, each at least one interval
		// apart (see the endHeld note below).
		endFails := 0
		dropBound := 10
		if n := int(2*s.endTimeout()/iv) + 1; n > dropBound {
			dropBound = n
		}
		// retryAt, when non-zero, is a check already scheduled on the wall
		// clock (a backoff after a failure, or an ended game's repair); a wake
		// does not move it.
		var retryAt time.Time
		for {
			// Taken BEFORE the deadline is read and the check runs: a restoration
			// that lands after this read closes r, so the ticker cannot sleep
			// through it (GS-9 section 6). Nil with the switch off.
			r := s.restored()
			wait, armed := time.Duration(0), true
			tk := sess.NextTick()
			if tk.NoClock && retryAt.IsZero() {
				// A live game with no clock (built while the proof was lapsed):
				// try to start it on every pass, so a restoration that landed
				// before r was taken, or a failed start, cannot strand it. The
				// timer below is the fallback, so this is one try per interval.
				if err := s.ensureClock(sess, gameID); err != nil {
					// A failing store: back off like a failed check, never retry
					// at once (the failed write marks the session stale, which
					// republishes the tick and wakes this loop).
					// Counted in tickLog, which caps the lines at about two per
					// interval however many games fail (review round 3).
					s.tickLog.fail(startErrs == 0, err)
					startErrs++
					retryAt = time.Now().Add(time.Duration(retryTicks(iv, backoffMax, startErrs, rand.IntN)+1) * iv)
				}
				tk = sess.NextTick()
			}
			if startErrs > 0 && !tk.NoClock {
				// The clock started (here, by a command, or by a restoration):
				// the next outage for this game is a new episode.
				s.tickLog.clear(true)
				startErrs = 0
			}
			switch {
			case !retryAt.IsZero():
				wait = time.Until(retryAt)
			case tk.Ended:
				retryAt = time.Now().Add(iv)
				wait = iv
			case tk.Due:
				wait = time.UnixMilli(int64(tk.AtMs)).Sub(s.now())
			case tk.NoClock:
				wait = iv // still no clock: retry in one interval, never sleep unarmed
			default:
				armed = false // no clock can run out: sleep until a wake
			}
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
			if armed {
				if wait < 0 {
					wait = 0
				}
				t.Reset(wait)
			}
			select {
			case <-s.reg.rootCtx.Done():
				return // server shutdown
			case <-sess.Closed():
				// The session stopped (dropped). Follow a replacement opened
				// for the same game, as the per-tick lookup used to.
				if next, ok := s.reg.Get(gameID); ok && next != sess {
					sess = next
					continue
				}
				return
			case <-sess.TickChanged():
				if _, ok := s.reg.Get(gameID); !ok {
					return
				}
				continue // re-read the deadline
			case <-r:
				// A restoration: start a clock that could not start while the proof
				// was lapsed, then fall through to the check as the timer does. The
				// start can still say ErrNoProof; the check handles that.
				if _, ok := s.reg.Get(gameID); !ok {
					return
				}
				// A wake does not move a scheduled backoff or repair (retryAt).
				if !retryAt.IsZero() && time.Now().Before(retryAt) {
					continue
				}
				// Bounded wake (GS-9 section 6): a random delay first, so one
				// restoration does not wake every game at once, then a slot when
				// the check may write an outage abort. An interrupted wait goes
				// back to the top, which sees the shutdown or the closed session.
				if !s.wakeDelay(sess.Closed()) {
					continue
				}
				_ = s.ensureClock(sess, gameID) // a failure is retried by the loop top
				if !s.sweepToken(s.reg.rootCtx, sess.Closed()) {
					continue
				}
			case <-t.C:
			}
			if _, ok := s.reg.Get(gameID); !ok {
				return // game ended/dropped by some path — stop the ticker.
			}
			retryAt = time.Time{}
			if s.tickChecked != nil {
				s.tickChecked(gameID)
			}
			ctx, cancel := context.WithTimeout(s.reg.rootCtx, s.endTimeout())
			over, err := sess.TickGameOver(ctx)
			cancel()
			if errors.Is(err, game.ErrNoProof) {
				// An outcome, not a failure: no log, no backoff count. Park on the r
				// taken BEFORE the check (a restoration since then has closed it and
				// wakes us at once), with one interval as the fallback, so a due,
				// past deadline never spins into a hot loop for the whole pause.
				//
				// TickChanged is deliberately not a case here. While the proof is
				// lapsed only resign and the draw commands can change the game; a
				// resign that ends it is broadcast by its own handler, and the
				// loop top gives an ended game one interval before its first
				// check anyway, so waking early gains nothing. It would also
				// risk a spin: a stale session republishes a new deadline on
				// every check (publishTick sets at = now + staleRecheck), so
				// every ErrNoProof would signal TickChanged again.
				pt := time.NewTimer(iv)
				select {
				case <-s.reg.rootCtx.Done():
					pt.Stop()
					return
				case <-sess.Closed():
				case <-r:
				case <-pt.C:
				}
				pt.Stop()
				continue
			}
			if err != nil {
				if s.reg.rootCtx.Err() != nil {
					return // shutting down: the error is the cancelled context
				}
				if _, ok := s.reg.Get(gameID); !ok {
					return // dropped mid-check (a normal end): not a failure
				}
				s.tickLog.fail(tickErrs == 0, err)
				tickErrs++
				retryAt = time.Now().Add(time.Duration(retryTicks(iv, backoffMax, tickErrs, rand.IntN)+1) * iv)
				continue
			}
			if tickErrs > 0 {
				s.tickLog.clear(true)
				tickErrs = 0
			}
			if over {
				// Ended by this check, or by another path whose GAME_END broadcast
				// did not go out (#88): (re)try it. The ticker stops once the game
				// is dropped. If it keeps failing, drop the game anyway after the
				// bound: its result stays in the stream (RESYNC serves it, #102),
				// and the session and this goroutine are reclaimed rather than
				// leaked.
				if r := s.broadcastGameEnd(gameID); r == endSent || r == endGone {
					return // broadcast, here or by another path that also dropped it
				}
				// endHeld counts too: a holder finishes within one read timeout
				// (then the game is gone, or the claim is released), and the bound
				// spans at least two read timeouts of intervals, so a forced drop
				// can never cut a live broadcast short whatever the interval.
				endFails++
				if endFails >= dropBound {
					log.Printf("transport: GAME_END for %s never broadcast; dropping the ended game", gameID)
					// No seat got GAME_END: record both as missed, so each one's
					// next AUTHENTICATE pushes the ended STATE (#102), before the
					// drop clears the index that names them.
					if _, indexed := s.indexStore(); !indexed { // with the index, the recent rows are the record
						for seat, uid := range s.seatUsers(gameID) {
							s.recordMissedEnd(uid, gameID, seat)
						}
					}
					s.dropGame(gameID)
					return
				}
				retryAt = time.Now().Add(iv)
				continue
			}
			endFails = 0
			if tk := sess.NextTick(); tk.Due && !time.UnixMilli(int64(tk.AtMs)).After(s.now()) {
				// The check did nothing although the deadline has passed (the
				// two disagree): never spin, look again one interval later.
				retryAt = time.Now().Add(iv)
			}
		}
	}()
}

// registerJoin creates the game's joined signal channel if absent (open =
// not-yet-joined). Idempotent.
func (s *Server) registerJoin(gameID string) {
	sh := s.gt.shard(gameID)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e := sh.entryLocked(gameID); e.joined == nil {
		e.joined = make(chan struct{})
	}
}

// bindSeatForUser records (gameID,seat)->conn and the userID->game index for a
// seat, independent of a specific connState (used by MATCHED delivery, which may
// bind the OTHER player's connection whose handler is elsewhere). The owning
// connection's own teardown reconciles the per-game state by identity.
func (s *Server) bindSeatForUser(c Conn, uid, gameID string, seat uint8) {
	s.bindLocked(c, uid, gameID, seat, true, false)
}

// markJoinedLocked closes the game's joined signal the first time any seat binds.
// The shard lock MUST be held. Safe to call repeatedly (closes once). With no
// timer armed for the game (e.g. a direct test bind) there is nothing to signal.
func (e *gameEntry) markJoinedLocked() {
	if e.joined == nil {
		return
	}
	select {
	case <-e.joined: // already closed
	default:
		close(e.joined)
	}
}

// armJoinTimeout aborts a game ONLY if no seat ever joined within the window —
// the true GS-5 ghost-claim case (a game created from a just-expired seeker
// whose connection never arrives). It waits on the join signal vs the TTL: if a
// seat joins (binds a connection) the signal closes and the timer exits without
// touching the game, so a LATER disconnect falls under the clock/forfeit path,
// NOT abort (C1 fix — the old version aborted a live game on a transient
// double-disconnect). On a true timeout it aborts, but only if the game has not
// progressed (ply 0, so Abort is valid) and only drops the session if the abort
// actually succeeded.
func (s *Server) armJoinTimeout(gameID string) {
	ttl := s.joinTTL
	if ttl == 0 {
		ttl = defaultJoinTTL
	}
	var joined chan struct{}
	sh := s.gt.shard(gameID)
	sh.mu.Lock()
	if e := sh.games[gameID]; e != nil {
		joined = e.joined
	}
	sh.mu.Unlock()
	if joined == nil {
		return // no signal registered (shouldn't happen; deliverMatched registers first).
	}
	go func() {
		t := time.NewTimer(ttl)
		defer t.Stop()
		select {
		case <-joined:
			return // a seat joined — normal play/forfeit rules apply, not abort.
		case <-t.C:
		}
		// Timed out with no seat ever joined: a genuine ghost game. Abort only if
		// the game never progressed (Abort requires ply < abortBeforePly); if the
		// abort succeeds, drop the session. If it did NOT abort (ErrAbortTooLate —
		// a move was somehow played by a since-gone connection), leave the game
		// for the clock/forfeit path rather than dropping a progressed game.
		sess, ok := s.reg.Get(gameID)
		if !ok {
			s.clearJoin(gameID)
			return
		}
		if err := sess.Abort(context.Background(), 0); err == nil {
			s.dropGame(gameID)
		} else {
			s.clearJoin(gameID)
		}
	}()
}

// clearJoin removes a game's join signal (cleanup when the timer exits without
// dropping the game). Idempotent.
func (s *Server) clearJoin(gameID string) {
	sh := s.gt.shard(gameID)
	sh.mu.Lock()
	if e := sh.games[gameID]; e != nil {
		e.joined = nil
	}
	sh.mu.Unlock()
}

// --- MOVE -> session -> MOVE_ACCEPTED / MOVE_REJECTED / GAME_END ------------

func (s *Server) handleMove(ctx context.Context, c Conn, st *connState, p *codec.MovePayload) bool {
	if p == nil {
		s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "empty MOVE"))
		return true
	}
	seat, seated := s.seatOf(c, p.GameID)
	sess, live := s.reg.Get(p.GameID)
	if !seated || !live {
		// Not a live game this connection is seated in. If the game is not live
		// here it may be an ENDED game the user played, whose session was
		// dropped at GAME_END: apply the duplicate-MOVE rule to the folded
		// stream, so a resend of the move that ended the game is re-acked with
		// the result (#122). A game live here cannot have ended, so a stale
		// connection's MOVE for it skips the stream read and fold.
		if !live && s.moveOnEndedGame(ctx, c, st, p) {
			return true
		}
		reason := uint8(codec.ReasonUnknownGame)
		if !seated {
			reason = codec.ReasonNotYourSeat
		}
		s.send(ctx, c, rejectMove(p.GameID, p.PlyExpected, reason))
		return true
	}
	// The session does the durable append BEFORE returning (persist-before-ack,
	// NFR-7); we send the authoritative outcome only after it returns.
	recv := st.recvAt
	if recv.IsZero() {
		recv = s.now()
	}
	out, err := sess.SubmitMoveReceived(ctx, seat, p.PlyExpected, p.UCI, uint64(recv.UnixMilli()))
	if err != nil {
		// No ack (NFR-7). The session already re-read the stream to confirm an
		// ambiguous commit (#89), so this means the move is not known to have
		// happened, not that it certainly did not. A client should RESYNC.
		if errors.Is(err, game.ErrNoProof) {
			// No proof: nothing was decided and nothing written, so the move was
			// NOT applied. MOVE_REJECTED{SERVER_BUSY} carries the current ply
			// (GS-9 section 7). If the ply cannot be read, fall back to the ERROR
			// every client already answers with a RESYNC, never to SERVER_BUSY
			// with a made-up ply.
			sp, serr := sess.StateSnapshot(ctx)
			if serr != nil {
				s.send(ctx, c, errorMsg(codec.ECInternal, "move not confirmed"))
				return true
			}
			s.send(ctx, c, rejectMove(p.GameID, sp.Ply, codec.ReasonServerBusy))
			return true
		}
		s.send(ctx, c, errorMsg(codec.ECInternal, "move not confirmed"))
		return true
	}
	switch {
	case out.Rejected:
		s.send(ctx, c, rejectMove(p.GameID, out.PlyExpected, uint8(out.Reason)))
	case out.Voided:
		// A long outage voided the game (GS-9 section 8); the move was not processed.
		s.broadcastGameEnd(p.GameID)
	case out.Flagged:
		// The move arrived after the clock expired: the session appended the
		// ClockFlagged+GameEnded ending. Broadcast GAME_END to both seats.
		s.broadcastGameEnd(p.GameID)
	case out.Accepted && out.Reacked:
		// GS-7 §4: a re-ack is not news to the opponent, so MOVE_ACCEPTED goes
		// to the SENDER only.
		acc := codec.ServerMsg{Type: codec.SMMoveAccepted, MoveAccepted: &codec.MoveAcceptedPayload{
			GameID: p.GameID, Ply: out.Ply, UCI: out.UCI, ClockAfterMs: out.ClockAfterMs,
		}}
		s.send(ctx, c, acc)
		if out.EndedGame {
			// The re-acked move ended the game and the game is still live here,
			// so its first ack did not go out: the batch committed, the store
			// reported an error, and the session could not confirm the commit
			// at the time (#89; usually it does, see session.committedAnyway).
			// The opponent never heard of this move or the end. Tell them the
			// move (a duplicate, in a narrow race with the normal path, is a
			// no-op for the client), then broadcast GAME_END to both seats once
			// and drop the game.
			s.sendSeat(ctx, p.GameID, 1-seat, acc)
			if s.broadcastGameEnd(p.GameID) == endNotSent {
				// A read failed: nothing went out and the claim was released (#88).
				// The sender must still learn the result. Not on endHeld (the
				// holder is broadcasting to every bound seat, this sender
				// included) and not on endGone (another path already broadcast
				// and dropped the game): either would be a second GAME_END.
				if sp, err := sess.StateSnapshot(ctx); err == nil && sp.Ended {
					s.send(ctx, c, gameEndMsg(p.GameID, sp.ResultVector, sp.Terminal))
				}
			}
		}
	case out.Accepted:
		// §4A v1.2 (ADR-18): a new move goes to BOTH seats, carrying the
		// authoritative uci.
		acc := codec.ServerMsg{Type: codec.SMMoveAccepted, MoveAccepted: &codec.MoveAcceptedPayload{
			GameID: p.GameID, Ply: out.Ply, UCI: out.UCI, ClockAfterMs: out.ClockAfterMs,
		}}
		for seat := uint8(0); seat < 2; seat++ {
			s.sendSeat(ctx, p.GameID, seat, acc)
		}
		// The move and its GameEnded were one batch; announce the end.
		if out.EndedGame {
			s.broadcastGameEnd(p.GameID)
		}
	}
	return true
}

// --- ending / draw / takeback commands -------------------------------------

type endingKind int

const (
	endingResign endingKind = iota
	endingAbort
	endingOfferDraw // also the accept: a second OFFER_DRAW by the other seat
	endingDeclineDraw
	endingTakeback // TAKEBACK: request only (v1.3)
	endingTakebackAccept
	endingTakebackDecline
)

// handleEnding routes the resign/abort/draw/takeback commands and sends what
// each outcome needs (GS-7 §5.2, §6.3): the notification to the other seat for
// a new prompt or a decline, STATE to both seats after a rewind, STATE to the
// sender for an ignored (stale or refused) action, GAME_END if it ended.
func (s *Server) handleEnding(ctx context.Context, c Conn, gameID string, kind endingKind, atPly uint32) bool {
	seat, seated := s.seatOf(c, gameID)
	if !seated {
		s.send(ctx, c, errorMsg(codec.ECUnknownGame, "not seated in this game"))
		return true
	}
	sess, ok := s.reg.Get(gameID)
	if !ok {
		s.send(ctx, c, errorMsg(codec.ECUnknownGame, "no such live game"))
		return true
	}
	var (
		err    error
		effect game.Effect
		snap   session.Snapshot
		at     uint32
	)
	switch kind {
	case endingResign:
		err = sess.Resign(ctx, seat)
	case endingAbort:
		err = sess.Abort(ctx, seat)
	case endingOfferDraw:
		var r session.DrawResult
		r, err = sess.OfferDrawResult(ctx, seat)
		effect, snap = r.Effect, r.Snap
	case endingDeclineDraw:
		var r session.DrawResult
		r, err = sess.DeclineDraw(ctx, seat)
		effect, snap = r.Effect, r.Snap
	case endingTakeback:
		var r session.TakebackResult
		r, err = sess.ProposeTakeback(ctx, seat)
		effect, snap, at = r.Effect, r.Snap, r.AtPly
	case endingTakebackAccept:
		var r session.TakebackResult
		r, err = sess.AcceptTakeback(ctx, seat, atPly)
		effect, snap = r.Effect, r.Snap
	case endingTakebackDecline:
		var r session.TakebackResult
		r, err = sess.DeclineTakeback(ctx, seat, atPly)
		effect, snap = r.Effect, r.Snap
	}
	if err != nil {
		s.send(ctx, c, mapSessionErr(gameID, err))
		return true
	}
	if kind == endingResign || kind == endingAbort {
		if sp, serr := sess.StateSnapshot(ctx); serr == nil {
			snap = sp
		}
	}
	if snap.Ended {
		s.broadcastGameEnd(gameID)
		return true
	}
	other := uint8(1) - seat
	toOther := func(msg codec.ServerMsg) {
		s.sendSeat(ctx, gameID, other, msg)
	}
	switch effect {
	case game.EffectDrawOffered:
		toOther(codec.ServerMsg{Type: codec.SMDrawOffered, DrawOffered: &codec.DrawOfferedPayload{GameID: gameID, By: seat}})
	case game.EffectDrawDeclined:
		toOther(codec.ServerMsg{Type: codec.SMDrawDeclined, SeatNotice: &codec.SeatNoticePayload{GameID: gameID, SeatIdx: seat}})
	case game.EffectTakebackProposed:
		toOther(codec.ServerMsg{Type: codec.SMTakebackOffered, TakebackOffered: &codec.TakebackOfferedPayload{GameID: gameID, SeatIdx: seat, AtPly: at}})
	case game.EffectTakebackDeclined:
		toOther(codec.ServerMsg{Type: codec.SMTakebackDeclined, SeatNotice: &codec.SeatNoticePayload{GameID: gameID, SeatIdx: seat}})
	case game.EffectTakebackRewound:
		s.broadcastState(ctx, gameID, snap) // each seat its own you_seat
	case game.EffectIgnored:
		// Nothing changed, but the sender's UI is out of step: resync it.
		s.send(ctx, c, codec.ServerMsg{Type: codec.SMState, State: &codec.StatePayload{
			GameID: gameID, State: snapshotToStateBody(snap, seat),
		}})
	}
	return true
}

// handleResync serves an on-demand STATE resync (§4A v1.1 RESYNC, ADR-17): if the
// connection is seated in the game, reply with the authoritative STATE folded
// from the durable stream (same path as the auth-time server push); else
// ERROR{UNKNOWN_GAME}. The complement to the Option-A auto-push.
func (s *Server) handleResync(ctx context.Context, c Conn, st *connState, gameID string) bool {
	sess, live := s.reg.Get(gameID)
	if !live {
		// Not live here: an ended game (its session was dropped at GAME_END) is
		// rebuilt from the stream for a player who was seated in it (#102).
		s.resyncEnded(ctx, c, st, gameID)
		return true
	}
	seat, seated := s.seatOf(c, gameID)
	if !seated {
		s.send(ctx, c, errorMsg(codec.ECUnknownGame, errNoSuchGame))
		return true
	}
	snap, err := sess.StateSnapshot(ctx)
	if err != nil {
		s.send(ctx, c, errorMsg(codec.ECInternal, "could not read game state"))
		return true
	}
	s.send(ctx, c, codec.ServerMsg{Type: codec.SMState, State: &codec.StatePayload{
		GameID: gameID, State: snapshotToStateBody(snap, seat),
	}})
	return true
}

// broadcastState pushes a STATE frame to both seats' connections (used after a
// takeback, which has no dedicated §4A frame). STATE is per recipient (v1.3
// you_seat), so each seat gets its own body.
func (s *Server) broadcastState(ctx context.Context, gameID string, snap session.Snapshot) {
	for seat := uint8(0); seat < 2; seat++ {
		s.sendSeat(ctx, gameID, seat, codec.ServerMsg{Type: codec.SMState, State: &codec.StatePayload{
			GameID: gameID, State: snapshotToStateBody(snap, seat),
		}})
	}
}

// mapSessionErr maps a session command sentinel to the authoritative wire reply.
func mapSessionErr(gameID string, err error) codec.ServerMsg {
	switch {
	case errors.Is(err, game.ErrNoProof):
		return errorMsg(codec.ECServerBusy, "server busy")
	case errors.Is(err, session.ErrAbortTooLate):
		return errorMsg(codec.ECProtocolViolation, "too late to abort — resign instead")
	case errors.Is(err, session.ErrNoDrawToAccept):
		return errorMsg(codec.ECProtocolViolation, "no draw offer to accept")
	case errors.Is(err, session.ErrGameNotLive):
		return errorMsg(codec.ECProtocolViolation, "game is not live")
	case errors.Is(err, session.ErrTakebackNotAllowed):
		// GS-7 §5.2.1: rated game or seat count != 2.
		return errorMsg(codec.ECProtocolViolation, "takeback is not allowed in this game")
	case errors.Is(err, session.ErrUnsupportedSeatCount):
		return errorMsg(codec.ECInternal, "unsupported game shape")
	default:
		return errorMsg(codec.ECInternal, "command failed")
	}
}

// broadcastGameEnd loads the ended stream's result + termination and sends
// GAME_END to both seats' connections. It CLAIMS the end-broadcast atomically
// (claimGameEnd) so that when a terminal move and the flag tick (or two ending
// paths) resolve near-simultaneously, exactly ONE goroutine broadcasts + drops —
// a client never receives two GAME_END frames for one game (reviewer finding).
// It reports what happened (endOutcome): sent by THIS call, held by another
// path that is broadcasting now, or not sent (the game is gone or not ended,
// or a read failed; the claim was released).
//
// #88: the reads run on a server-owned context bounded by endBroadcastTimeout,
// never on the triggering connection's (a mover who disconnects right after
// the ending must not cancel the opponent's GAME_END), and a call that does not
// broadcast RELEASES the claim, so the ending can be retried (the flag ticker
// does, see armFlagTicker) instead of being latched and leaked for good. The
// result comes from the session snapshot and the seat users from the
// in-memory user index, so a store read can never degrade the frame.
func (s *Server) broadcastGameEnd(gameID string) endOutcome {
	if !s.claimGameEnd(gameID) {
		return endHeld // another goroutine holds the claim (broadcasting now).
	}
	ctx, cancel := context.WithTimeout(s.reg.rootCtx, s.endTimeout())
	defer cancel()
	snap, ok := s.reg.Get(gameID)
	if !ok {
		// Gone: usually another path already broadcast and dropped it.
		s.releaseGameEnd(gameID)
		return endGone
	}
	sp, err := snap.StateSnapshot(ctx)
	if err != nil || !sp.Ended {
		if err != nil {
			log.Printf("transport: GAME_END for %s not broadcast (will retry): %v", gameID, err)
		}
		s.releaseGameEnd(gameID)
		return endNotSent
	}
	users := s.seatUsers(gameID)
	msg := gameEndMsg(gameID, sp.ResultVector, sp.Terminal)
	_, indexed := s.indexStore()
	var delivered []string
	for seat := uint8(0); seat < 2; seat++ {
		if s.sendSeat(ctx, gameID, seat, msg) {
			if uid := users[seat]; uid != "" {
				delivered = append(delivered, uid)
			}
			continue
		}
		// This seat did not get GAME_END (offline, or its write was refused): its
		// next AUTHENTICATE pushes the ended STATE once (#102). With the index
		// on, the ending's user_recent_games row is that record; otherwise it
		// is noted in memory. A seat that got GAME_END live is never sent the
		// ending again unasked.
		if uid := users[seat]; uid != "" && !indexed {
			s.recordMissedEnd(uid, gameID, seat)
		}
	}

	// The game is over; drop the live session so the node reclaims it. The stream
	// persists in the store, and endedState rebuilds a read-only ended view from
	// it for a late reconnect (missed ending) or a RESYNC (#102).
	s.dropGame(gameID)
	// With the index on, a seat that saw GAME_END consumes its recent row. It
	// runs after the drop, so a slow store holds neither the claim nor the game.
	s.consumeRecent(ctx, gameID, delivered)
	return endSent
}

// endOutcome is what one broadcastGameEnd call did.
type endOutcome int

const (
	endSent    endOutcome = iota // this call broadcast GAME_END and dropped the game
	endHeld                      // another path holds the claim and is broadcasting
	endNotSent                   // a read failed: nothing sent, claim released
	endGone                      // the game is not live here (already dropped)
)

// endTimeout bounds the reads behind one GAME_END broadcast and one flag tick.
func (s *Server) endTimeout() time.Duration {
	if s.endReadTimeout > 0 {
		return s.endReadTimeout
	}
	return endBroadcastTimeout
}

// seatUsers maps each seat of gameID to its user (a copy of the game's user
// index, bound at MATCHED, kept until dropGame). O(seats).
func (s *Server) seatUsers(gameID string) map[uint8]string {
	sh := s.gt.shard(gameID)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	out := make(map[uint8]string, 2)
	if e := sh.games[gameID]; e != nil {
		for seat, uid := range e.users {
			out[seat] = uid
		}
	}
	return out
}

// releaseGameEnd gives back a claim whose holder did not broadcast (#88).
func (s *Server) releaseGameEnd(gameID string) {
	sh := s.gt.shard(gameID)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e := sh.games[gameID]; e != nil {
		e.endClaimed = false
		// A claim on a game this node never tracked created the entry; do not
		// leave it behind.
		if len(e.conns) == 0 && len(e.users) == 0 && e.joined == nil {
			delete(sh.games, gameID)
		}
	}
}

// claimGameEnd returns true to exactly ONE caller per game -- the one that should
// broadcast GAME_END and drop. Subsequent callers (the racing end path) get
// false and no-op.
func (s *Server) claimGameEnd(gameID string) bool {
	sh := s.gt.shard(gameID)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	e := sh.entryLocked(gameID)
	if e.endClaimed {
		return false
	}
	e.endClaimed = true
	return true
}

// dropGame removes a finished game's live session and ALL its transport state:
// the seat->conn bindings and the userID->game reconnection index (so a later
// AUTHENTICATE does not try to resync an ended game). Idempotent. Work is
// O(seats): the game's own entry names its users, so no map sized by the node's
// users or connections is scanned (#174).
func (s *Server) dropGame(gameID string) {
	// Unregister the session FIRST, then clear the indices and the end claim. In
	// the other order, a late end path (the ticker's retry, #88) could re-claim
	// the cleared claim while the ended session is still registered, find no seat
	// bindings, and record both players as having missed an ending they saw.
	s.reg.Drop(gameID)
	sh := s.gt.shard(gameID)
	sh.mu.Lock()
	e := sh.games[gameID]
	delete(sh.games, gameID)
	sh.mu.Unlock()
	if e == nil {
		return
	}
	// The shard lock is released before userMu is taken (lock order, gamestate.go).
	s.userMu.Lock()
	for _, uid := range e.users {
		if games := s.userGames[uid]; games != nil {
			delete(games, gameID)
			if len(games) == 0 {
				delete(s.userGames, uid)
			}
		}
	}
	s.userMu.Unlock()
}

// --- small helpers on Match -------------------------------------------------

func opponentUser(match matchmaking.Match, seat uint8) string {
	for s2, uid := range match.Players {
		if s2 != seat {
			return uid
		}
	}
	return ""
}

// ensureClock starts the clock of a game built without proof. It returns nil
// for ErrNoProof (an outcome) and for a session or game that is gone; any other
// error is the caller's to back off on.
func (s *Server) ensureClock(sess *session.Session, gameID string) error {
	ctx, cancel := context.WithTimeout(s.reg.rootCtx, s.endTimeout())
	defer cancel()
	err := sess.EnsureClockStarted(ctx)
	if err == nil || errors.Is(err, game.ErrNoProof) || s.reg.rootCtx.Err() != nil {
		return nil
	}
	select {
	case <-sess.Closed():
		return nil
	default:
	}
	if _, ok := s.reg.Get(gameID); !ok {
		return nil
	}
	return err
}
