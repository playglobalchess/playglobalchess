package transport

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
)

// GS-9 2b review round 3, missing test: a takeback accept with no proof is
// answered with the interim ERROR{INTERNAL} "server busy" (mapSessionErr), the
// opponent hears nothing, and the same accept works once the proof is back.
func TestATakebackAcceptWithNoProofIsBusyAndNotApplied(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	svc := h.withProof(true)
	ctx := context.Background()
	ca, cb, gameID, seatA, seatB := pair(t, h, ctx, "alice", "bob")
	white, black := whiteBlack(ca, cb, seatA, seatB)
	playTwoPlies(t, white, black, gameID)

	black.feedClient(t, codec.ClientMsg{Type: codec.CMTakeback, GameID: gameID})
	off := white.waitForServer(t, codec.SMTakebackOffered, 2*time.Second)
	accept := codec.ClientMsg{Type: codec.CMTakebackAccept, TakebackReply: &codec.TakebackReplyPayload{GameID: gameID, AtPly: off.TakebackOffered.AtPly}}

	svc.lapse()
	white.feedClient(t, accept)
	er := white.waitForServer(t, codec.SMError, 2*time.Second)
	if er.Error.Code != codec.ECInternal || er.Error.Msg != "server busy" {
		t.Fatalf("error = %+v", er.Error)
	}
	time.Sleep(100 * time.Millisecond)
	if n := count(t, black, codec.SMState); n != 0 {
		t.Fatalf("the opponent got %d STATE frames for a takeback that was not applied", n)
	}

	svc.restore()
	white.feedClient(t, accept)
	st := black.waitForServer(t, codec.SMState, 2*time.Second)
	if st.State.State.Ply != 1 {
		t.Fatalf("after the accept, ply = %d, want 1", st.State.State.Ply)
	}
}

// Missing test (spec section 6): a restoration inside a scheduled backoff does
// not move it. The wake is not an immediate retry, and the start still happens
// when the backoff ends.
func TestARestorationDoesNotMoveAScheduledBackoff(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.useRealClock()
	h.srv.flagInterval = 300 * time.Millisecond
	svc := h.withProof(false)
	fs := &failAppendStore{EventStore: h.store}
	h.srv.reg.store = fs
	sess := openClocklessGame(t, h)
	started := func() bool {
		snap, err := sess.StateSnapshot(context.Background())
		return err == nil && snap.ClockStartedSet
	}

	svc.restoreQuiet() // proof is back, but no wake: the loop's own retry runs
	waitUntil(t, 3*time.Second, "the first failed start", func() bool { return fs.n.Load() >= 1 })
	fs.heal()
	svc.restore() // a wake inside the backoff (at least two intervals)
	time.Sleep(150 * time.Millisecond)
	if started() {
		t.Fatal("the restoration moved the scheduled backoff: the start ran at once")
	}
	waitUntil(t, 6*time.Second, "the start once the backoff ended", started)
}
