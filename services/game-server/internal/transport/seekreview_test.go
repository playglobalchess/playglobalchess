package transport

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/matchmaking"
)

// Review findings on the #105 SEEK guard.

// B1: a replacement SEEK that raced the pairing is still pending when the match
// lands. The user now has a game, so that seek is withdrawn from the pool too.
func TestMatchWithdrawsANewerPendingSeekOfAMatchedUser(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	ctx := context.Background()
	newer := matchmaking.Seeker{SeekID: "s2", UserID: "alice", PoolID: "blitz", TimeControl: "blitz-5+3"}
	if err := h.pool.Enqueue(ctx, newer); err != nil {
		t.Fatal(err)
	}
	h.srv.swapPending("alice", pendingSeek{poolID: "blitz", seekID: "s2"})

	h.srv.clearMatched(matchmaking.Match{SeekIDs: map[string]string{"alice": "s1", "bob": "b1"}})

	if _, ok := pendingOf(h, "alice"); ok {
		t.Fatal("alice's pending record survived her match")
	}
	if poolHas(h, "s2") {
		t.Fatal("alice's newer seek is still in the pool after she was matched")
	}
}

// The matched seek's own record clears without a second cancel of anything else.
func TestMatchKeepsAnUnrelatedUsersSeek(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	ctx := context.Background()
	other := matchmaking.Seeker{SeekID: "c1", UserID: "carol", PoolID: "blitz", TimeControl: "blitz-5+3"}
	if err := h.pool.Enqueue(ctx, other); err != nil {
		t.Fatal(err)
	}
	h.srv.swapPending("carol", pendingSeek{poolID: "blitz", seekID: "c1"})
	h.srv.swapPending("alice", pendingSeek{poolID: "blitz", seekID: "s1"})

	h.srv.clearMatched(matchmaking.Match{SeekIDs: map[string]string{"alice": "s1", "bob": "b1"}})

	if _, ok := pendingOf(h, "alice"); ok {
		t.Fatal("alice's matched seek record was not cleared")
	}
	if _, ok := pendingOf(h, "carol"); !ok || !poolHas(h, "c1") {
		t.Fatal("a match cleared an unrelated user's seek")
	}
}

// S2: a session that has stopped but is not yet dropped is not a live game. It
// must not refuse the player with INTERNAL.
func TestSeekAllowedWhenTheSessionHasStopped(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	ca, cb, gameID, seatA, seatB := pair(t, h, context.Background(), "alice", "bob")
	white, _ := whiteBlack(ca, cb, seatA, seatB)
	sess, ok := h.srv.reg.Get(gameID)
	if !ok {
		t.Fatal("no live session")
	}
	sess.Close() // stopped, still registered: white is on the move
	white.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitUntil(t, 2*time.Second, "the SEEK to be enqueued", func() bool { return poolTotal(h) == 1 })
}
