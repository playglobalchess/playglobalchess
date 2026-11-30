package session

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// The gaps reach the move's charge: time inside a gap is not think time.
func TestAMoveIsChargedOnlyOutsideGaps(t *testing.T) {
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
	l := int64(before.LastChangeTS)
	svc.mu.Lock()
	svc.gaps = []game.Gap{{StartMs: l + 2_000, EndMs: l + 12_000}}
	svc.mu.Unlock()
	fc.add(20 * time.Second)
	out, err := s.SubmitMove(ctx, 0, 3, "g1f3", 0)
	if err != nil || !out.Accepted {
		t.Fatalf("move: %+v %v", out, err)
	}
	// 20 s elapsed, 10 s of it a gap: 10 s charged, plus the 3 s increment.
	want := before.RemainingMs[0] - 10_000 + 3_000
	if int64(out.ClockAfterMs) != want {
		t.Fatalf("clock after = %d, want %d", out.ClockAfterMs, want)
	}
}
