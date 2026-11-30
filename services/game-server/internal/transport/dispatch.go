package transport

import (
	"context"
	"log"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/matchmaking"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/session"
)

// Server wires a connection's message flow to the matchmaker + session registry.
// It owns the seat→connection map so a MATCHED can be delivered to BOTH seats'
// connections. One Server per node; one Handle goroutine per connection.
type Server struct {
	auth    Authenticator
	mm      *matchmaking.Matchmaker
	reg     *Registry
	now     func() time.Time
	joinTTL time.Duration // join-timeout window (GS-5 ghost-claim close); 0 = default
	// flagInterval is how often the per-game flag ticker calls TickFlagCheck (the
	// idle/disconnect forfeit path §3.4 — GS-3 delegates the ticker to the caller,
	// "the session does not own a ticker"). 0 = default.
	flagInterval time.Duration
	// flagBackoffMax caps the flag ticker's retry delay after failed checks
	// (#97). 0 = defaultFlagBackoffMax.
	flagBackoffMax time.Duration
	// tickLog is the node's rate-limited summary of failing flag checks (#97).
	tickLog tickFailLog
	// tickerExited, if set (tests only), is called when a game's flag ticker
	// goroutine returns, so a leak test can see the ticker is gone (#88).
	tickerExited func(gameID string)
	// tickChecked, if set (tests only), is called before each flag check.
	tickChecked func(gameID string)
	// endReadTimeout overrides endBroadcastTimeout (tests only; 0 = default).
	endReadTimeout time.Duration

	// abortRate is R, outage-abort sweep writes per second (0: default 200).
	// noWakeJitter (tests only) skips the wake delay. bucket paces the sweeps.
	abortRate    float64
	noWakeJitter bool
	wakeDelayFn  func(window time.Duration) time.Duration // tests: a fixed delay
	bucketOnce   sync.Once
	bucket       *abortBucket

	// notice is the pause notice (notice.go): what the clients were told.
	// noticeEvery is P, the watcher's poll period (0: default). noticeAfterStates
	// (tests only) runs after a restoration's STATE pushes, before paused:false.
	notice            noticeState
	noticeOnce        sync.Once
	noticeEvery       time.Duration
	noticeAfterStates func()
	// noticeAfterPass (tests only) runs after each pass of a restoration's STATE
	// pushes. noticeBudget bounds the pushes (0: defaultNoticeBudget).
	noticeAfterPass func(pass int)
	// noticeSkipped (tests only) runs when a restoration skips a game whose STATE
	// could not be read. afterRegister (tests only) runs in authenticate right after
	// the connection registered, before its pause notice.
	noticeSkipped func(gameID string)
	afterRegister func(uid string)
	noticeBudget  time.Duration
	// setServiceOnce makes SetService a once-only call.
	setServiceOnce sync.Once

	// tickers holds the games whose flag ticker goroutine is running, so a game
	// has at most one, and a rebuild after a drop gets one again (GS-8 4.2).
	tickerMu sync.Mutex
	tickers  map[string]struct{}

	// afterBuild, if set (tests only), runs in startGame after the session is
	// built and before the seat map is filled.
	afterBuild func(gameID string)
	// afterLookup, if set (tests only), runs in authenticate after the index
	// lookup and before the connection is registered.
	afterLookup func(uid string)
	// beforeBind, if set (tests only), runs in resyncFromIndex just before a
	// live game is bound to the logging-in connection.
	beforeBind func(gameID string)

	// idxCfg is the live-game index config, set by SetIndex (nil = index off).
	idxCfg *game.IndexConfig

	// gt is the per-game state, sharded by game id (gamestate.go, #174).
	gt gameTable

	// userMu guards the user-keyed state below. It is never held across a send,
	// a store call or an engine call.
	userMu sync.Mutex
	// userConns maps an authenticated user id to all of their connections on this
	// node, at most maxConnsPerUser (fanout.go; a slice is never changed in place,
	// so a sender may range over one it took under userMu). Bound
	// at AUTHENTICATE (before SEEK), so when a LATER seeker pairs with an
	// already-waiting one, the pairing handler can reach the waiting seeker's
	// connection by its user id (match.Players) to deliver MATCHED -- the waiting
	// seeker's own handler already returned (enqueued) and will not run again.
	userConns map[string][]Conn
	// userGames maps a user id to the live games they are seated in (populated at
	// MATCHED). On reconnect (a fresh AUTHENTICATE for the same user) the server
	// consults this to push STATE and rebind the seat -- reconnection is
	// server-initiated because §4A has no client resync frame (Option A).
	userGames map[string]map[string]uint8 // userID -> (gameID -> seat)
	// pendingSeeks is each user's one waiting seek (seekguard.go, #105), guarded by
	// userMu.
	pendingSeeks map[string]pendingSeek
	// matching counts, per user, pairings whose session is still being built, so
	// the SEEK guard sees them (seekguard.go). Guarded by userMu.
	matching map[string]int
	// Write pump bounds (#91): frames queued per connection, and one frame's
	// write deadline. Past either, the connection is closed.
	outboundQueue int
	writeDeadline time.Duration
	// pools is the SEEK allow-list: pool id -> its time-control id (#93).
	pools PoolCatalog
	// ratedEnabled lets SEEK carry rated=true (#179). Off by default: nothing
	// ships to a rated environment until G-A, G-B and G-C are green (MASTER-PLAN
	// Part V), so the server, not the client, refuses a rated SEEK.
	ratedEnabled atomic.Bool
	// missedEnds: user -> game -> the seat that did not get GAME_END live, pushed
	// on the next AUTHENTICATE (#102, ended.go). missedOrder is its expiry FIFO.
	missedEnds  map[string]map[string]missedEnd
	missedOrder []missedKey
}

type gameSeAT struct {
	gameID string
	seat   uint8
}

// NewServer builds the transport server.
func NewServer(auth Authenticator, mm *matchmaking.Matchmaker, reg *Registry) *Server {
	return &Server{
		auth:          auth,
		mm:            mm,
		reg:           reg,
		now:           time.Now,
		userConns:     make(map[string][]Conn),
		userGames:     make(map[string]map[string]uint8),
		pendingSeeks:  make(map[string]pendingSeek),
		matching:      make(map[string]int),
		outboundQueue: defaultOutboundQueue,
		writeDeadline: defaultWriteDeadline,
		pools:         DefaultPools(),
		missedEnds:    make(map[string]map[string]missedEnd),
	}
}

// SetIndex turns on the live-game index for the matchmaker and the registry
// together, from one config, so they cannot disagree on shards or be half on.
// Call it once, before the server accepts connections.
func (s *Server) SetIndex(cfg game.IndexConfig) error {
	s.idxCfg = &cfg
	if err := s.reg.SetIndex(cfg); err != nil {
		return err
	}
	if err := s.mm.SetIndex(cfg); err != nil {
		s.reg.index = nil // never leave it half on
		return err
	}
	return nil
}

// SetService hands the server the GS-9 service record. Nil (the default) means
// the switch is off and nothing changes. A typed nil pointer is treated as nil.
// Call before serving.
func (s *Server) SetService(src session.ProofSource) {
	if v := reflect.ValueOf(src); src != nil && v.Kind() == reflect.Pointer && v.IsNil() {
		src = nil
	}
	// The pause watcher reads reg.service without a lock for the life of the
	// server, so the source is set once, before serving (review of #255). A later
	// call would race the watcher and could strand clients as paused.
	first := false
	s.setServiceOnce.Do(func() {
		first = true
		s.reg.service = src
		if src != nil {
			s.startNotice()
		}
	})
	if !first {
		panic("transport: SetService called twice")
	}
}

// restored returns the service's restoration channel, or a nil channel (which
// never fires in a select) when the switch is off.
func (s *Server) restored() <-chan struct{} {
	if s.reg.service == nil {
		return nil
	}
	return s.reg.service.Restored()
}

// proofLapsed reports whether the switch is on and the cluster has no fresh
// proof now: a SEEK is refused then (GS-9 section 7).
func (s *Server) proofLapsed() bool {
	src := s.reg.service
	if src == nil {
		return false
	}
	snap := src.Snapshot()
	return snap.Required() && !snap.Fresh(s.reg.clockNow().UnixMilli(), src.StaleMs())
}

// SetRatedEnabled turns rated SEEKs on or off (#179). It is off after
// NewServer. It is safe to call at any time (atomic); a change applies to the
// next SEEK. Nothing in production enables it until G-B and G-C are green.
func (s *Server) SetRatedEnabled(on bool) { s.ratedEnabled.Store(on) }

// conn-local state for one authenticated connection.
type connState struct {
	userID string
	// The connection's budget for stream-backed lookups of games not live here
	// (RESYNC or MOVE of an ended game, ended.go): a window start and a count.
	// Touched only by this connection's own goroutine.
	lookupWindow time.Time
	lookups      int
	// recvAt is when the frame being routed finished reading from the socket
	// (#183): the instant a MOVE is charged to, so queue time behind a tick or
	// a store call is not think time. Set and read by this connection's own
	// goroutine only.
	recvAt time.Time
}

// Handle runs the per-connection loop for the lifetime of c (ADR-12: one
// goroutine per connection). The FIRST frame must be AUTHENTICATE; after that it
// routes each inbound frame until the connection closes or ctx is cancelled. On
// return it unbinds the connection's seats (the games persist in the store).
func (s *Server) Handle(ctx context.Context, c Conn) {
	// Every write to this connection, from any goroutine, goes through its own
	// bounded queue and single writer (#91): the seat map stores this wrapper, so
	// fan-outs and the flag ticker can never block on a peer that stops reading.
	// On return the queued frames are flushed, then the connection is closed.
	pc := newPumpedConn(c, s.outboundQueue, s.writeDeadline)
	c = pc
	defer pc.CloseAfterFlush()
	st := &connState{}
	defer s.cancelPendingOf(st)
	defer s.unbindAll(st, c)

	// (1) AUTHENTICATE handshake — no anonymous play (§3.1, §7).
	if !s.authenticate(ctx, c, st) {
		return
	}
	// (2) message loop.
	for {
		frame, err := c.Read(ctx)
		if err != nil {
			return // closed / failed; teardown via defers.
		}
		st.recvAt = s.now()
		msg, err := codec.DecodeClient(frame)
		if err != nil {
			// A malformed / wrong-direction frame → PROTOCOL_VIOLATION, keep the
			// connection (the client may recover) — a hard close on every bad
			// frame is a cheap DoS lever.
			s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "malformed frame"))
			continue
		}
		if !s.route(ctx, c, st, msg) {
			return // fatal protocol error already reported; close.
		}
	}
}

// authenticate reads and validates the first frame (must be AUTHENTICATE).
func (s *Server) authenticate(ctx context.Context, c Conn, st *connState) bool {
	frame, err := c.Read(ctx)
	if err != nil {
		return false
	}
	msg, err := codec.DecodeClient(frame)
	if err != nil || msg.Type != codec.CMAuthenticate || msg.Authenticate == nil {
		s.send(ctx, c, errorMsg(codec.ECUnauthenticated, "AUTHENTICATE required first"))
		return false
	}
	uid, err := s.auth.Authenticate(ctx, msg.Authenticate.Token)
	if err != nil {
		s.send(ctx, c, errorMsg(codec.ECUnauthenticated, "authentication failed"))
		return false
	}
	st.userID = uid
	if s.connsFull(uid) {
		s.send(ctx, c, errorMsg(codec.ECRateLimited, "too many connections"))
		return false
	}
	// With the index on, the user's games come from it (GS-8 4.4). Read it
	// (one connection's view: a game paired for this user on another of their
	// connections while this lookup runs reaches that connection, not this one)
	// before the connection counts as authenticated: if it fails, the user gets
	// a retryable INTERNAL and the connection closes, so a login never goes
	// through while a live game or a missed ending could not be read.
	var ix userIndex
	idx, indexed := s.indexStore()
	if indexed {
		if ix, err = s.lookupUser(ctx, idx, uid); err != nil {
			log.Printf("transport: AUTHENTICATE of %s: index lookup: %v", uid, err)
			s.send(ctx, c, errorMsg(codec.ECInternal, "could not look up your games, reconnect"))
			return false
		}
	}
	// Register this connection among the user's (used by MATCHED delivery to
	// reach an already-waiting seeker, and by reconnect rebinding). All of a
	// user's connections receive their frames (fan-out, Q-MM8), up to
	// maxConnsPerUser; past it the login is refused. The early check above
	// spares the lookups and binds; this one is the atomic one.
	register := func() bool {
		if s.registerConn(uid, c) {
			return true
		}
		s.send(ctx, c, errorMsg(codec.ECRateLimited, "too many connections"))
		return false
	}
	if s.afterLookup != nil {
		s.afterLookup(uid)
	}
	// Take the slot before anything is sent, bound or consumed: a login refused
	// here has touched nothing, so it cannot lose a missed ending (review of #242).
	// A failure further on leaves this connection registered only until its
	// teardown, which removes it by identity.
	if !register() {
		return false
	}
	// During a pause the connection learns it before anything else (GS-9 section
	// 7): paused:true goes out ahead of its STATE.
	if s.afterRegister != nil {
		s.afterRegister(uid)
	}
	s.noticeOnAuth(ctx, c)
	// Reconnection (Option A): §4A has no client resync frame, so on a successful
	// AUTHENTICATE the server itself restores any live game this user is seated
	// in — rebind the seat to THIS (new) connection and push STATE folded from the
	// durable stream. A fresh user with no live game simply proceeds to SEEK.
	if indexed {
		if err := s.resyncFromIndex(ctx, c, st, ix); err != nil {
			log.Printf("transport: AUTHENTICATE of %s: %v", uid, err)
			s.send(ctx, c, errorMsg(codec.ECInternal, "could not restore your game, reconnect"))
			return false // not registered; bound only in the one case resyncFromIndex names
		}
	} else {
		s.resyncUser(ctx, c, st)
	}
	return true
}

// resyncUser rebinds and pushes STATE for every live game the authenticated user
// is seated in (normally one in v1). Called right after AUTHENTICATE.
func (s *Server) resyncUser(ctx context.Context, c Conn, st *connState) {
	s.userMu.Lock()
	games := make(map[string]uint8, len(s.userGames[st.userID]))
	for gid, seat := range s.userGames[st.userID] {
		games[gid] = seat
	}
	s.userMu.Unlock()
	for gid, seat := range games {
		sess, ok := s.reg.Get(gid)
		if !ok {
			continue // game no longer live on this node.
		}
		snap, err := sess.StateSnapshot(ctx)
		if err != nil {
			continue
		}
		// Rebind the seat to this new connection (the old one may be dead).
		s.bindSeat(c, st, gid, seat)
		s.send(ctx, c, codec.ServerMsg{Type: codec.SMState, State: &codec.StatePayload{
			GameID: gid, State: snapshotToStateBody(snap, seat),
		}})
	}
	// Games that ended while this user was offline: their ended STATE, once (#102).
	s.pushMissedEnds(ctx, c, st.userID)
}

// route dispatches one authenticated client message. Returns false only on a
// fatal error that should close the connection.
func (s *Server) route(ctx context.Context, c Conn, st *connState, msg codec.ClientMsg) bool {
	switch msg.Type {
	case codec.CMAuthenticate:
		// A second AUTHENTICATE is a protocol error (already authenticated).
		s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "already authenticated"))
		return true
	case codec.CMSeek:
		return s.handleSeek(ctx, c, st, msg.Seek)
	case codec.CMMove:
		return s.handleMove(ctx, c, st, msg.Move)
	case codec.CMResign:
		return s.handleEnding(ctx, c, msg.GameID, endingResign, 0)
	case codec.CMAbort:
		return s.handleEnding(ctx, c, msg.GameID, endingAbort, 0)
	case codec.CMOfferDraw:
		return s.handleEnding(ctx, c, msg.GameID, endingOfferDraw, 0)
	case codec.CMDeclineDraw:
		return s.handleEnding(ctx, c, msg.GameID, endingDeclineDraw, 0)
	case codec.CMTakeback:
		return s.handleEnding(ctx, c, msg.GameID, endingTakeback, 0)
	case codec.CMTakebackAccept, codec.CMTakebackDecline:
		if msg.TakebackReply == nil {
			s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "empty takeback reply"))
			return true
		}
		kind := endingTakebackAccept
		if msg.Type == codec.CMTakebackDecline {
			kind = endingTakebackDecline
		}
		return s.handleEnding(ctx, c, msg.TakebackReply.GameID, kind, msg.TakebackReply.AtPly)
	case codec.CMRematch:
		// Rematch is a new-game flow (matchmaking concern) — out of scope for GS-6.
		s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "rematch not supported yet"))
		return true
	case codec.CMPing:
		s.send(ctx, c, codec.ServerMsg{Type: codec.SMPong, Pong: &codec.PongPayload{
			T: msg.Ping.T, ServerT: uint64(s.now().UnixMilli()),
		}})
		return true
	case codec.CMResync:
		return s.handleResync(ctx, c, st, msg.GameID)
	default:
		s.send(ctx, c, errorMsg(codec.ECProtocolViolation, "unknown message type"))
		return true
	}
}

// --- helpers ----------------------------------------------------------------

// seatOf returns the seat this connection's user occupies in gameID, or
// (0,false) if not seated there (routing/authz: a MOVE must come from a seated
// connection).
func (s *Server) seatOf(c Conn, gameID string) (uint8, bool) {
	sh := s.gt.shard(gameID)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e := sh.games[gameID]; e != nil {
		for seat, list := range e.conns {
			for _, cc := range list {
				if cc == c {
					return seat, true
				}
			}
		}
	}
	return 0, false
}

// bindSeat records that connection c occupies (gameID, seat) for user st.userID,
// updating both the per-game state and the userID->game index (the latter
// drives reconnection resync, Option A). It returns false, binding nothing, if
// the game was dropped meanwhile.
func (s *Server) bindSeat(c Conn, st *connState, gameID string, seat uint8) bool {
	return s.bindLocked(c, st.userID, gameID, seat, false, true)
}

// bindLocked binds (gameID, seat) to c for uid in both indices, atomically with
// respect to dropGame's cleanup of them. markJoined also closes the game's join
// signal. Lock order: userMu, then the game's shard. With requireLive, nothing
// is bound (false is returned) unless the game's session is still registered:
// dropGame unregisters the session before it clears the entry under the shard
// lock, so a bind either lands first and is cleaned by that drop, or sees the
// dropped session and leaves no orphan entry behind (#174 review).
func (s *Server) bindLocked(c Conn, uid, gameID string, seat uint8, markJoined, requireLive bool) bool {
	sh := s.gt.shard(gameID)
	s.userMu.Lock()
	defer s.userMu.Unlock()
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if requireLive {
		if _, live := s.reg.Get(gameID); !live {
			return false
		}
	}
	if s.userGames[uid] == nil {
		s.userGames[uid] = make(map[string]uint8)
	}
	s.userGames[uid][gameID] = seat
	e := sh.entryLocked(gameID)
	e.conns[seat] = addConn(e.conns[seat], c)
	e.users[seat] = uid
	if markJoined {
		e.markJoinedLocked()
	}
	return true
}

// unbindAll removes this connection's bindings on teardown. The game persists in
// the store and the seat may reconnect, so this only clears entries that still
// point at THIS connection (a reconnect may have rebound seat/userConn to a new
// one). It does NOT remove the userID->game index: that is what lets a reconnect
// find and resync the live game. It visits only the games this user is seated
// in, not every connection on the node (#174).
func (s *Server) unbindAll(st *connState, c Conn) {
	var games map[string]uint8
	s.userMu.Lock()
	if st.userID != "" {
		if rest := removeConn(s.userConns[st.userID], c); len(rest) == 0 {
			delete(s.userConns, st.userID)
		} else {
			s.userConns[st.userID] = rest
		}
		games = make(map[string]uint8, len(s.userGames[st.userID]))
		for gid, seat := range s.userGames[st.userID] {
			games[gid] = seat
		}
	}
	s.userMu.Unlock()
	for gid, seat := range games {
		sh := s.gt.shard(gid)
		sh.mu.Lock()
		if e := sh.games[gid]; e != nil {
			if rest := removeConn(e.conns[seat], c); len(rest) == 0 {
				delete(e.conns, seat)
			} else {
				e.conns[seat] = rest
			}
		}
		sh.mu.Unlock()
	}
}

// send encodes and writes one authoritative server message, reporting whether
// the write was accepted (the connection's pump enqueued it). A write error is
// not fatal to the server (the connection's Read loop will see the close), so
// most callers ignore the result and one dead connection does not break a
// fan-out to the other seat; broadcastGameEnd uses it to note a missed ending.
func (s *Server) send(ctx context.Context, c Conn, msg codec.ServerMsg) bool {
	frame, err := codec.EncodeServer(msg)
	if err != nil {
		// Encoding our OWN message failed — a server bug (an out-of-domain
		// discriminant, or a STATE/MATCHED body that breaks a §4A.6 invariant).
		// Do not loop; drop it, but LOG it: the client never gets this frame and
		// would otherwise hang with nothing for on-call to find.
		log.Printf("transport: dropped unencodable server message (type %d): %v", msg.Type, err)
		return false
	}
	return c.Write(ctx, frame) == nil
}

// errorMsg builds an ERROR server message.
func errorMsg(code uint8, msg string) codec.ServerMsg {
	return codec.ServerMsg{Type: codec.SMError, Error: &codec.ErrorPayload{Code: code, Msg: msg}}
}

// rejectMove builds a MOVE_REJECTED for the given game/ply/reason.
func rejectMove(gameID string, plyExpected uint32, reason uint8) codec.ServerMsg {
	return codec.ServerMsg{Type: codec.SMMoveRejected, MoveRejected: &codec.MoveRejectedPayload{
		GameID: gameID, PlyExpected: plyExpected, Reason: reason,
	}}
}

// snapshotToStateBody is the one STATE builder (GS-7 §7.4 stateFor): it maps a
// session Snapshot to the v1.3 body for ONE recipient (youSeat is that
// connection's seat, codec.NoSeat if none). Clocks are charged up to server_t
// for the running seat (the session did that at snap.ServerT), so a client
// ticks running_seat down from server_t (#123).
func snapshotToStateBody(snap session.Snapshot, youSeat uint8) codec.StateBody {
	clocks := make([]uint32, len(snap.RemainingMs))
	for i, ms := range snap.RemainingMs {
		if ms < 0 {
			ms = 0
		}
		clocks[i] = uint32(ms)
	}
	seatByte := func(seat int) uint8 {
		if seat < 0 {
			return codec.NoSeat
		}
		return uint8(seat)
	}
	body := codec.StateBody{
		FEN:           snap.FEN,
		Turn:          snap.Turn,
		Clocks:        clocks,
		YouSeat:       youSeat,
		Ply:           snap.Ply,
		Status:        codec.StatusMatched,
		ResultVector:  []uint8{},
		LastMoveUCI:   snap.LastMoveUCI,
		PendingDrawBy: seatByte(snap.DrawOfferBy),
		TakebackBy:    seatByte(snap.TakebackBy),
		TakebackAtPly: snap.TakebackAtPly,
		RunningSeat:   seatByte(snap.RunningSeat),
		ServerT:       uint64(snap.ServerT.UnixMilli()),
	}
	switch {
	case snap.Ended:
		body.Status = codec.StatusEnded
		body.Termination = uint8(snap.Terminal)
		body.ResultVector = make([]uint8, len(snap.ResultVector))
		for i, r := range snap.ResultVector {
			body.ResultVector[i] = uint8(r)
		}
	case snap.Phase == game.PhaseLive:
		body.Status = codec.StatusLive
	}
	return body
}

// gameEndFromSnapshot builds a GAME_END from an ended session snapshot. The
// result vector is read from the stream's GameEnded (the authoritative result),
// which the transport fetches via the session's ended snapshot + the store.
func gameEndMsg(gameID string, rv []game.Result, term game.Termination) codec.ServerMsg {
	results := make([]uint8, len(rv))
	for i, r := range rv {
		results[i] = uint8(r)
	}
	return codec.ServerMsg{Type: codec.SMGameEnd, GameEnd: &codec.GameEndPayload{
		GameID: gameID, ResultVector: results, Termination: uint8(term),
		// rating_delta is X-4's; empty until rating integrates (§ out of scope).
		RatingDelta: nil,
	}}
}
