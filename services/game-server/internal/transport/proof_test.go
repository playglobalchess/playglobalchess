package transport

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/session"
)

// fakeProof is a session.ProofSource whose proof the test controls.
type fakeProof struct {
	mu       sync.Mutex
	now      func() time.Time
	ready    bool
	restored chan struct{}
	long     int64 // LongRealStartMs reported in the snapshot
	// lapsedAt is the wall ms the proof was lost; RenewedMs stays there until a
	// restoration, like a node whose renewals stopped.
	lapsedAt int64
}

func newFakeProof(now func() time.Time, ready bool) *fakeProof {
	return &fakeProof{now: now, ready: ready, restored: make(chan struct{})}
}

func (f *fakeProof) StaleMs() int64 { return service.DefaultStaleMs }

func (f *fakeProof) Restored() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.restored
}

func (f *fakeProof) Snapshot() *service.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	renewed := f.now().UnixMilli()
	if !f.ready && f.lapsedAt != 0 {
		renewed = f.lapsedAt
	}
	return &service.Snapshot{RenewedMs: renewed, Ready: f.ready, EnabledAtMs: 1, Enabled: true, LongRealStartMs: f.long}
}

func (f *fakeProof) lapse() {
	f.mu.Lock()
	f.ready = false
	f.lapsedAt = f.now().UnixMilli()
	f.mu.Unlock()
}

// restore brings the proof back and closes the restoration channel: the new
// channel is stored before the old one closes, as service.Node does.
func (f *fakeProof) restore() {
	f.mu.Lock()
	f.ready = true
	old := f.restored
	f.restored = make(chan struct{})
	f.mu.Unlock()
	close(old)
}

// restoreQuiet makes the proof fresh again WITHOUT closing Restored(): a
// restoration whose wake the ticker never saw.
func (f *fakeProof) restoreQuiet() {
	f.mu.Lock()
	f.ready = true
	f.mu.Unlock()
}

func (h *harness) withProof(ready bool) *fakeProof {
	svc := newFakeProof(h.srv.reg.clockNow, ready)
	h.srv.SetService(svc)
	return svc
}

func TestASeekIsRefusedWhileThereIsNoProof(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	svc := h.withProof(false)
	ctx := context.Background()
	ca := newFakeConn()
	h.handle(ctx, ca)
	authAndSeek(t, ca, "alice", "blitz")
	er := ca.waitForServer(t, codec.SMError, 2*time.Second)
	if er.Error.Code != codec.ECServerBusy {
		t.Fatalf("error = %+v, want SERVER_BUSY", er.Error)
	}
	if n := poolTotal(h); n != 0 {
		t.Fatalf("%d seeks were enqueued without a proof", n)
	}
	svc.restore()
	ca.feedClient(t, codec.ClientMsg{Type: codec.CMSeek, Seek: &codec.SeekPayload{PoolID: "blitz", TimeControl: "blitz-5+3"}})
	waitUntil(t, 2*time.Second, "the seek to be enqueued", func() bool { return poolTotal(h) == 1 })
}

func TestAMoveWithNoProofIsNotApplied(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	svc := h.withProof(true)
	ctx := context.Background()
	ca, cb, gameID, seatA, seatB := pair(t, h, ctx, "alice", "bob")
	white, black := whiteBlack(ca, cb, seatA, seatB)
	svc.lapse()
	move(t, white, gameID, 1, "e2e4")
	// MOVE_REJECTED{SERVER_BUSY} carries the game's CURRENT ply (0 here), not the
	// ply the client sent (1).
	mr := white.waitForServer(t, codec.SMMoveRejected, 2*time.Second)
	if mr.MoveRejected.Reason != codec.ReasonServerBusy || mr.MoveRejected.PlyExpected != 0 || mr.MoveRejected.GameID != gameID {
		t.Fatalf("rejected = %+v, want SERVER_BUSY at ply 0", mr.MoveRejected)
	}
	if n := count(t, black, codec.SMMoveAccepted); n != 0 {
		t.Fatalf("the opponent was told of a move that was not applied")
	}
	svc.restore()
	moveAndAwaitBoth(t, white, black, gameID, 1, "e2e4")
}

// While the proof is lapsed a due deadline parks the ticker: it neither spins
// nor logs, and a restoration wakes it at once, long before the fallback
// interval, so the game then ends by flag.
func TestTheTickerParksWithoutProofAndWakesOnRestoration(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.useRealClock()
	h.srv.flagInterval = 500 * time.Millisecond // the fallback: far longer than the wake below
	var checks atomic.Int32
	h.srv.tickChecked = func(string) { checks.Add(1) }
	svc := h.withProof(true)
	ctx := context.Background()
	ca, cb := newFakeConn(), newFakeConn()
	h.handle(ctx, ca)
	h.handle(ctx, cb)
	seekTC(t, ca, "alice", "tiny")
	time.Sleep(20 * time.Millisecond)
	seekTC(t, cb, "bob", "tiny")
	m := ca.waitForServer(t, codec.SMMatched, 2*time.Second)
	cb.waitForServer(t, codec.SMMatched, 2*time.Second)
	openTiny(t, ca, cb, m)
	var logs syncBuf
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	svc.lapse() // the 80 ms clock now runs out with no proof

	time.Sleep(300 * time.Millisecond)
	if n := checks.Load(); n > 3 {
		t.Fatalf("%d flag checks in 300 ms without a proof: the ticker is spinning", n)
	}
	if n := count(t, ca, codec.SMGameEnd); n != 0 {
		t.Fatal("a game ended by flag without a proof")
	}
	if strings.Contains(logs.String(), "no fresh service proof") {
		t.Fatalf("the ticker logged a missing proof, which is an outcome and not a failure:\n%s", logs.String())
	}
	start := time.Now()
	svc.restore()
	ca.waitForServer(t, codec.SMGameEnd, 2*time.Second)
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Fatalf("the game ended %v after the restoration: the ticker waited for its fallback", took)
	}
}

// syncBuf is a log sink safe for the ticker goroutines.
type syncBuf struct {
	mu sync.Mutex
	b  []byte
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b = append(s.b, p...)
	return len(p), nil
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.b)
}

// A session built while the proof was lapsed has no clock and so no deadline: an
// unarmed ticker. A restoration alone wakes it, and it starts the clock.
func TestARestorationStartsTheClockOfAGameBuiltWithoutOne(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.useRealClock()
	h.srv.flagInterval = 5 * time.Second // no timer can do this within the test
	svc := h.withProof(false)
	ctx := context.Background()
	gameID, err := game.NewGameID()
	if err != nil {
		t.Fatal(err)
	}
	sid := game.StreamIDFor(gameID)
	for i, ev := range []game.Event{
		{Type: game.EvGameCreated, GameCreated: &game.GameCreated{
			PoolID: "tiny", Seats: []game.Seat{{SeatIdx: 0, Color: 0}, {SeatIdx: 1, Color: 1}},
			StartFEN: "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1", TimeControl: "custom-80+0",
		}},
		{Type: game.EvPlayerJoined, PlayerJoined: &game.PlayerJoined{SeatIdx: 0, UserID: "alice"}},
		{Type: game.EvPlayerJoined, PlayerJoined: &game.PlayerJoined{SeatIdx: 1, UserID: "bob"}},
	} {
		if err := h.store.Append(ctx, sid, uint32(i), ev); err != nil {
			t.Fatal(err)
		}
	}
	sess, err := h.srv.startGame(ctx, gameID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(game.GameCreatedMs(gameID)); want == 0 || sess.CreatedMs() != want {
		t.Fatalf("CreatedMs = %d, want %d from the UUIDv7 id", sess.CreatedMs(), want)
	}
	started := func() bool {
		snap, err := sess.StateSnapshot(ctx)
		return err == nil && snap.ClockStartedSet
	}
	time.Sleep(100 * time.Millisecond)
	if started() {
		t.Fatal("a clock started without a proof")
	}
	svc.restore()
	waitUntil(t, 2*time.Second, "the restoration to start the clock", started)
}

// openClocklessGame stores a live game and starts it while the proof is lapsed.
func openClocklessGame(t *testing.T, h *harness) *session.Session {
	t.Helper()
	ctx := context.Background()
	gameID, err := game.NewGameID()
	if err != nil {
		t.Fatal(err)
	}
	sid := game.StreamIDFor(gameID)
	for i, ev := range []game.Event{
		{Type: game.EvGameCreated, GameCreated: &game.GameCreated{
			PoolID: "tiny", Seats: []game.Seat{{SeatIdx: 0, Color: 0}, {SeatIdx: 1, Color: 1}},
			StartFEN: "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1", TimeControl: "custom-80+0",
		}},
		{Type: game.EvPlayerJoined, PlayerJoined: &game.PlayerJoined{SeatIdx: 0, UserID: "alice"}},
		{Type: game.EvPlayerJoined, PlayerJoined: &game.PlayerJoined{SeatIdx: 1, UserID: "bob"}},
	} {
		if err := h.store.Append(ctx, sid, uint32(i), ev); err != nil {
			t.Fatal(err)
		}
	}
	sess, err := h.srv.startGame(ctx, gameID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// B1 (review): a restoration whose wake was missed must not strand a game
// without a clock. The ticker retries the start on its own timer.
func TestAMissedRestorationStillStartsTheClock(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.useRealClock()
	h.srv.flagInterval = 100 * time.Millisecond
	svc := h.withProof(false)
	sess := openClocklessGame(t, h)
	if !sess.NextTick().NoClock {
		t.Fatal("the session should report a live game with no clock")
	}
	svc.restoreQuiet()
	waitUntil(t, 3*time.Second, "the timer to start the clock", func() bool {
		snap, err := sess.StateSnapshot(context.Background())
		return err == nil && snap.ClockStartedSet
	})
}

// S4 (review): a typed nil service is the switch being off, not a panic.
func TestATypedNilServiceIsTheSwitchOff(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	var n *fakeProof
	h.srv.SetService(n)
	if h.srv.reg.service != nil {
		t.Fatal("a typed nil service was kept")
	}
	if h.srv.proofLapsed() || h.srv.restored() != nil {
		t.Fatal("the switch should be off")
	}
}

// failAppendStore refuses every append and counts the attempts, until heal.
type failAppendStore struct {
	game.EventStore
	n      atomic.Int64
	healed atomic.Bool
}

func (f *failAppendStore) heal() { f.healed.Store(true) }

func (f *failAppendStore) Append(ctx context.Context, sid string, seq uint32, ev game.Event) error {
	if f.healed.Load() {
		return f.EventStore.Append(ctx, sid, seq, ev)
	}
	f.n.Add(1)
	return errors.New("store: unavailable")
}

func (f *failAppendStore) AppendBatch(ctx context.Context, sid string, seq uint32, evs []game.Event) error {
	if f.healed.Load() {
		return f.EventStore.AppendBatch(ctx, sid, seq, evs)
	}
	f.n.Add(1)
	return errors.New("store: unavailable")
}

// A failed clock write marks the session stale and republishes the tick; that
// wake must not become an immediate retry.
func TestAFailingStartBacksOffInsteadOfSpinning(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.useRealClock()
	h.srv.flagInterval = 100 * time.Millisecond
	svc := h.withProof(false)
	fs := &failAppendStore{EventStore: h.store}
	h.srv.reg.store = fs // the session captures it at start
	openClocklessGame(t, h)
	svc.restoreQuiet()
	time.Sleep(1500 * time.Millisecond)
	if n := fs.n.Load(); n == 0 || n > 5 {
		t.Fatalf("%d start attempts in 1.5 s, want a few", n)
	}
}

// setLong makes a long real gap start at ms, and wakes the tickers as a renewal
// that records one does.
func (f *fakeProof) setLong(ms int64) {
	f.mu.Lock()
	f.long = ms
	f.mu.Unlock()
}
