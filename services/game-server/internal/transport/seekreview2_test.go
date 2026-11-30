package transport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/matchmaking"
)

// Second review round on the #105 SEEK guard.

// SF2: while a pairing's session is being built the game is not in userGames yet.
// A SEEK in that window is refused, and accepted once the pairing is done.
func TestSeekRefusedWhileAPairingIsBeingBuilt(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	m := matchmaking.Match{SeekIDs: map[string]string{"alice": "s1", "bob": "b1"}}
	c := authOnly(t, h, "alice")
	h.srv.markMatching(m)
	c.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitRefusedAlreadyInGame(t, c)
	if n := poolTotal(h); n != 0 {
		t.Fatalf("%d seekers enqueued while matching, want 0", n)
	}
	h.srv.unmarkMatching(m)
	c.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitUntil(t, 2*time.Second, "the SEEK after the pairing to be enqueued", func() bool { return poolTotal(h) == 1 })
	h.srv.userMu.Lock()
	left := len(h.srv.matching)
	h.srv.userMu.Unlock()
	if left != 0 {
		t.Fatalf("%d matching marks left behind", left)
	}
}

// SF1: when the cancel of a raced replacement seek fails, its record stays, so a
// later close or replacement can retry it.
func TestFailedCancelOnMatchKeepsTheRecord(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	newer := matchmaking.Seeker{SeekID: "s2", UserID: "alice", PoolID: "blitz", TimeControl: "blitz-5+3"}
	if err := h.pool.Enqueue(context.Background(), newer); err != nil {
		t.Fatal(err)
	}
	h.srv.swapPending("alice", pendingSeek{poolID: "blitz", seekID: "s2"})
	h.pool.mu.Lock()
	h.pool.cancelErr = errors.New("pool down")
	h.pool.mu.Unlock()

	h.srv.clearMatched(matchmaking.Match{SeekIDs: map[string]string{"alice": "s1", "bob": "b1"}})

	if p, ok := pendingOf(h, "alice"); !ok || p.seekID != "s2" {
		t.Fatalf("the record of a seek that is still in the pool was dropped: %+v ok=%v", p, ok)
	}
}

// SF3: a stopped session whose game was rebuilt under a new session is still a
// live game. The guard follows the registry to the new session.
func TestEngagedFollowsARebuiltSession(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	ctx := context.Background()
	ca, cb, gameID, seatA, seatB := pair(t, h, ctx, "alice", "bob")
	white, _ := whiteBlack(ca, cb, seatA, seatB)
	_ = white
	whiteSeat := seatA
	if seatB == 0 {
		whiteSeat = seatB
	}
	old, ok := h.srv.reg.Get(gameID)
	if !ok {
		t.Fatal("no live session")
	}
	h.srv.reg.Drop(gameID)
	if _, err := h.srv.reg.GetOrCreate(gameID, "blitz-5+3"); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	old.Close()

	engaged, err := h.srv.sessionEngaged(ctx, gameID, whiteSeat, old)
	if err != nil || !engaged {
		t.Fatalf("engaged = %v, err = %v; want true (white is on the move in the rebuilt game)", engaged, err)
	}
}
