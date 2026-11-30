package session

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

func setLong(svc *fakeSvc, v int64) {
	svc.mu.Lock()
	svc.long = v
	svc.mu.Unlock()
}

func wantVoided(t *testing.T, s *Session) {
	t.Helper()
	snap, err := s.StateSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Ended || snap.Terminal != game.TermAbortOutage {
		t.Fatalf("ended=%v termination=%d, want ABORT_OUTAGE", snap.Ended, snap.Terminal)
	}
	for _, r := range snap.ResultVector {
		if r != game.ResultDraw {
			t.Fatalf("result vector %v is not all draws", snap.ResultVector)
		}
	}
}

// A move on a voided game is answered Voided, is not played, and the game is
// ended in the store, with or without a proof.
func TestAMoveOnAVoidedGameIsAnsweredVoided(t *testing.T) {
	for _, ready := range []bool{true, false} {
		fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		store := openingStore(t)
		svc := newFakeSvc(fc, true)
		s, cancel := runWith(t, store, svc, fc.now)
		ctx := context.Background()
		if out, err := s.SubmitMove(ctx, 0, 1, "e2e4", 0); err != nil || !out.Accepted {
			t.Fatalf("first move: %+v %v", out, err)
		}
		setLong(svc, fc.now().UnixMilli()-1_000)
		svc.set(ready)
		out, err := s.SubmitMove(ctx, 1, 2, "e7e5", 0)
		if err != nil || !out.Voided || out.Accepted {
			t.Fatalf("ready=%v: out %+v err %v, want Voided", ready, out, err)
		}
		if mustFoldCount(t, store, game.EvMovePlayed) != 1 {
			t.Fatal("the move on a voided game was written")
		}
		wantVoided(t, s)
		cancel()
	}
}

// A resign on a voided game ends it unrated, never with a decisive result.
func TestAResignOnAVoidedGameIsUnrated(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	svc := newFakeSvc(fc, true)
	s, cancel := runWith(t, openingStore(t), svc, fc.now)
	defer cancel()
	s.SubmitMove(context.Background(), 0, 1, "e2e4", 0)
	s.SubmitMove(context.Background(), 1, 2, "e7e5", 0)
	setLong(svc, fc.now().UnixMilli()-1_000)
	if err := s.Resign(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	wantVoided(t, s)
}

// A rebuilt session ends a voided game inside NewSession, before any command,
// even with no proof.
func TestARebuiltSessionEndsAVoidedGame(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	store := openingStore(t)
	svc := newFakeSvc(fc, true)
	s, cancel := runWith(t, store, svc, fc.now)
	s.SubmitMove(context.Background(), 0, 1, "e2e4", 0)
	s.SubmitMove(context.Background(), 1, 2, "e7e5", 0)
	cancel()

	svc2 := newFakeSvc(fc, false) // a new node, still adopting: no proof
	setLong(svc2, fc.now().UnixMilli()-1_000)
	s2, cancel2 := runWith(t, store, svc2, fc.now)
	defer cancel2()
	wantVoided(t, s2)
	if n := mustFoldCount(t, store, game.EvGameEnded); n != 1 {
		t.Fatalf("%d GameEnded, want 1", n)
	}
}

// With the switch off the rule never fires.
func TestTheOutageRuleNeedsTheSwitch(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	s, cancel := runWith(t, openingStore(t), nil, fc.now)
	defer cancel()
	if out, err := s.SubmitMove(context.Background(), 0, 1, "e2e4", 0); err != nil || !out.Accepted {
		t.Fatalf("%+v %v", out, err)
	}
}

// A long gap that began before the switch was turned on never voids a game.
func TestAGapBeforeTheSwitchDoesNotVoid(t *testing.T) {
	fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	svc := newFakeSvc(fc, true)
	s, cancel := runWith(t, openingStore(t), svc, fc.now)
	defer cancel()
	ctx := context.Background()
	if out, err := s.SubmitMove(ctx, 0, 1, "e2e4", 0); err != nil || !out.Accepted {
		t.Fatalf("%+v %v", out, err)
	}
	// The fake reports EnabledAtMs 1; put the gap before a later switch time.
	svc.mu.Lock()
	svc.long, svc.enabledAt = 5_000, 10_000
	svc.mu.Unlock()
	if out, err := s.SubmitMove(ctx, 1, 2, "e7e5", 0); err != nil || !out.Accepted || out.Voided {
		t.Fatalf("a gap before the switch voided the game: %+v %v", out, err)
	}
}
