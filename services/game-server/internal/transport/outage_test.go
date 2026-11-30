package transport

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// The wire cannot carry termination 0x0B until the ADR-20 bump (GS-9 step 4):
// the codec refuses to encode GAME_END for it, so these tests check the
// server's side of the ending: the game is ended in the store with ABORT_OUTAGE
// and unrecorded draws, and broadcastGameEnd ran (the game is dropped).
func wantVoidedAndDropped(t *testing.T, h *harness, gameID string) {
	t.Helper()
	waitUntil(t, 2*time.Second, "the voided game to be dropped", func() bool {
		_, ok := h.srv.reg.Get(gameID)
		return !ok
	})
	evs, err := h.store.Load(context.Background(), game.StreamIDFor(gameID))
	if err != nil {
		t.Fatal(err)
	}
	last := evs[len(evs)-1]
	if last.Type != game.EvGameEnded || last.GameEnded.Termination != game.TermAbortOutage {
		t.Fatalf("last event %+v, want GameEnded{ABORT_OUTAGE}", last)
	}
	for _, r := range last.GameEnded.ResultVector {
		if r != game.ResultDraw {
			t.Fatalf("result vector %v is not all draws", last.GameEnded.ResultVector)
		}
	}
}

// A MOVE on a game a long outage voided gets the game's end, not silence and
// not an error, and the opponent is told too (GS-9 section 6, MoveOutcome.Voided).
func TestAMoveOnAVoidedGameGetsGameEnd(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.useRealClock()
	h.srv.flagInterval = time.Hour // no ticker involvement: the MOVE alone must answer
	svc := h.withProof(true)
	ctx := context.Background()
	ca, cb, gameID, seatA, seatB := pair(t, h, ctx, "alice", "bob")
	white, black := whiteBlack(ca, cb, seatA, seatB)
	moveAndAwaitBoth(t, white, black, gameID, 1, "e2e4")
	time.Sleep(20 * time.Millisecond) // the gap starts after the game was created
	svc.setLong(h.srv.reg.clockNow().UnixMilli())
	move(t, black, gameID, 2, "e7e5")
	wantVoidedAndDropped(t, h, gameID)
	if n := count(t, black, codec.SMMoveAccepted); n != 1 {
		t.Fatalf("%d MOVE_ACCEPTED, want only the first move's", n)
	}
}

// A restoration that records a long gap ends every live game with nobody
// sending anything: the ticker wakes and sends the tick, whatever the proof.
func TestARestorationEndsAVoidedGameBySelf(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.useRealClock()
	h.srv.flagInterval = time.Hour
	svc := h.withProof(true)
	ctx := context.Background()
	ca, cb, gameID, seatA, seatB := pair(t, h, ctx, "alice", "bob")
	white, black := whiteBlack(ca, cb, seatA, seatB)
	moveAndAwaitBoth(t, white, black, gameID, 1, "e2e4")
	time.Sleep(20 * time.Millisecond) // the gap starts after the game was created
	svc.setLong(h.srv.reg.clockNow().UnixMilli())
	svc.restore()
	wantVoidedAndDropped(t, h, gameID)
}
