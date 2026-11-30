package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/engine"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
)

// service.Node is the production ProofSource.
var _ ProofSource = (*service.Node)(nil)

// fakeSvc is a ProofSource whose proof the test controls.
type fakeSvc struct {
	mu         sync.Mutex
	fc         *fakeClock
	ready      bool
	gaps       []game.Gap
	calls      int
	lapseAfter int // when > 0, Snapshot reports a lapsed proof after this many calls
	restored   chan struct{}
}

func newFakeSvc(fc *fakeClock, ready bool) *fakeSvc {
	return &fakeSvc{fc: fc, ready: ready, restored: make(chan struct{})}
}

func (f *fakeSvc) StaleMs() int64 { return service.DefaultStaleMs }

func (f *fakeSvc) Restored() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.restored
}

func (f *fakeSvc) Snapshot() *service.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	ready := f.ready
	if f.lapseAfter > 0 && f.calls > f.lapseAfter {
		ready = false
	}
	return &service.Snapshot{
		RenewedMs: f.fc.now().UnixMilli(), Ready: ready, Gaps: f.gaps,
		EnabledAtMs: 1, Enabled: true,
	}
}

func (f *fakeSvc) set(ready bool) {
	f.mu.Lock()
	f.ready, f.lapseAfter = ready, 0
	f.mu.Unlock()
}

func (f *fakeSvc) lapseAfterCalls(n int) {
	f.mu.Lock()
	f.lapseAfter = f.calls + n
	f.mu.Unlock()
}

func runWith(t *testing.T, store game.EventStore, svc ProofSource, now func() time.Time) (*Session, func()) {
	t.Helper()
	o, err := engine.New()
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSession(context.Background(), Config{GameID: gameID, Store: store, Oracle: o, Opts: conflictOpts, Now: now, Service: svc})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go s.Run(ctx)
	return s, cancel
}

func TestNoProofIsAnOutcomeAndTheClockStartsLater(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	store := openingStore(t)
	svc := newFakeSvc(fc, false) // not Ready: adopting, no proof
	s, cancel := runWith(t, store, svc, fc.now)
	defer cancel()
	ctx := context.Background()

	// NewSession accepted ErrNoProof: a session with no clock.
	snap, _ := s.StateSnapshot(ctx)
	if snap.ClockStartedSet || mustFoldCount(t, store, game.EvClockStarted) != 0 {
		t.Fatal("a clock started without a proof")
	}
	// A move is refused with ErrNoProof, and it is not a write failure.
	if _, err := s.SubmitMove(ctx, 0, 1, "e2e4", 0); !errors.Is(err, game.ErrNoProof) {
		t.Fatalf("move = %v, want ErrNoProof", err)
	}
	if err := s.EnsureClockStarted(ctx); !errors.Is(err, game.ErrNoProof) {
		t.Fatalf("EnsureClockStarted with no proof = %v", err)
	}
	if s.stale || s.needReload {
		t.Fatal("ErrNoProof marked the session stale")
	}
	if mustFoldCount(t, store, game.EvMovePlayed) != 0 {
		t.Fatal("a refused move was written")
	}

	// The proof returns: the clock starts once, a second call is a no-op.
	svc.set(true)
	for i := 0; i < 2; i++ {
		if err := s.EnsureClockStarted(ctx); err != nil {
			t.Fatalf("EnsureClockStarted %d: %v", i, err)
		}
	}
	if n := mustFoldCount(t, store, game.EvClockStarted); n != 1 {
		t.Fatalf("%d ClockStarted, want 1", n)
	}
	if out, err := s.SubmitMove(ctx, 0, 1, "e2e4", 0); err != nil || !out.Accepted {
		t.Fatalf("move with a proof: %+v %v", out, err)
	}
}

// A proof that lapses between Decide and the write drops the decision.
func TestTheProofIsCheckedAgainJustBeforeTheWrite(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	store := openingStore(t)
	svc := newFakeSvc(fc, true)
	s, cancel := runWith(t, store, svc, fc.now)
	defer cancel()
	ctx := context.Background()

	svc.lapseAfterCalls(1) // fresh for Decide, lapsed at the re-check
	if _, err := s.SubmitMove(ctx, 0, 1, "e2e4", 0); !errors.Is(err, game.ErrNoProof) {
		t.Fatalf("move = %v, want ErrNoProof from the re-check", err)
	}
	if n := mustFoldCount(t, store, game.EvMovePlayed); n != 0 {
		t.Fatalf("%d MovePlayed written after the proof lapsed", n)
	}
	svc.set(true)
	if out, err := s.SubmitMove(ctx, 0, 1, "e2e4", 0); err != nil || !out.Accepted {
		t.Fatalf("the same move with a proof: %+v %v", out, err)
	}
}

// A seq-conflict retry takes a NEW snapshot: a proof that lapsed during the
// conflict stops the second attempt.
func TestAProofThatLapsesDuringAConflictRetryNeverWrites(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	store := openingStore(t)
	svc := newFakeSvc(fc, true)
	s, cancel := runWith(t, store, svc, fc.now)
	defer cancel()
	ctx := context.Background()
	for i, u := range []string{"e2e4", "e7e5"} {
		if out, err := s.SubmitMove(ctx, uint8(i), uint32(i+1), u, 0); err != nil || !out.Accepted {
			t.Fatalf("setup %s: %+v %v", u, out, err)
		}
	}
	store.mu.Lock()
	store.before = func() {
		evs, _ := store.MemStore.Load(ctx, game.StreamIDFor(gameID))
		_ = store.MemStore.Append(ctx, game.StreamIDFor(gameID), uint32(len(evs)),
			game.Event{Type: game.EvDrawOffered, SeatAction: &game.SeatAction{SeatIdx: 1}})
	}
	store.mu.Unlock()
	svc.lapseAfterCalls(2) // attempt 1: snapshot + re-check pass; attempt 2: its snapshot is lapsed
	if _, err := s.SubmitMove(ctx, 0, 3, "g1f3", 0); !errors.Is(err, game.ErrNoProof) {
		t.Fatalf("move = %v, want ErrNoProof on the retry", err)
	}
	if n := mustFoldCount(t, store, game.EvMovePlayed); n != 2 {
		t.Fatalf("%d MovePlayed, want 2: the retry must not write without a proof", n)
	}
}

func TestAStateWithNoProofShowsTheClockFrozenAtTheLastProof(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	store := openingStore(t)
	svc := newFakeSvc(fc, true)
	s, cancel := runWith(t, store, svc, fc.now)
	defer cancel()
	ctx := context.Background()
	for i, u := range []string{"e2e4", "e7e5"} {
		s.SubmitMove(ctx, uint8(i), uint32(i+1), u, 0)
	}
	fc.add(10 * time.Second)
	live, _ := s.StateSnapshot(ctx)
	svc.mu.Lock()
	svc.ready = false // no proof now; RenewedMs is the (fake) present, so freeze at 3 s ago
	svc.mu.Unlock()
	svc.mu.Lock()
	svc.fc = &fakeClock{t: fc.now().Add(-3 * time.Second)}
	svc.mu.Unlock()
	frozen, _ := s.StateSnapshot(ctx)
	if !frozen.ServerT.Before(live.ServerT) || live.ServerT.Sub(frozen.ServerT) != 3*time.Second {
		t.Fatalf("server_t %v, want 3 s before %v", frozen.ServerT, live.ServerT)
	}
	if frozen.RemainingMs[0] <= live.RemainingMs[0] {
		t.Fatalf("white's clock %d, want more than the running one %d", frozen.RemainingMs[0], live.RemainingMs[0])
	}
}

// The service's gaps shift the published flag deadline and the clocks in STATE.
func TestGapsReachTheDeadlineAndTheClocks(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	store := openingStore(t)
	svc := newFakeSvc(fc, true)
	s, cancel := runWith(t, store, svc, fc.now)
	defer cancel()
	ctx := context.Background()
	for i, u := range []string{"e2e4", "e7e5"} {
		s.SubmitMove(ctx, uint8(i), uint32(i+1), u, 0)
	}
	before, _ := s.StateSnapshot(ctx)
	tick0 := s.NextTick()
	if !tick0.Due {
		t.Fatal("no deadline")
	}
	l := int64(before.LastChangeTS)
	svc.mu.Lock()
	svc.gaps = []game.Gap{{StartMs: l + 1_000, EndMs: l + 11_000}}
	svc.mu.Unlock()
	fc.add(20 * time.Second)
	s.StateSnapshot(ctx) // any command republishes the deadline
	if got := s.NextTick().AtMs - tick0.AtMs; got != 10_000 {
		t.Fatalf("the deadline moved %d ms, want 10000 (the gap)", got)
	}
	after, _ := s.StateSnapshot(ctx)
	svc.mu.Lock()
	svc.gaps = nil
	svc.mu.Unlock()
	nogap, _ := s.StateSnapshot(ctx)
	if after.RemainingMs[0]-nogap.RemainingMs[0] != 10_000 {
		t.Fatalf("white has %d ms with the gap, %d without: want 10000 ms back", after.RemainingMs[0], nogap.RemainingMs[0])
	}
}
