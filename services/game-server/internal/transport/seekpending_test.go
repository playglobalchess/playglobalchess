package transport

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
)

// GS-5 3.5 (#105): a user has one pending seek.

func authOnly(t *testing.T, h *harness, user string) *fakeConn {
	t.Helper()
	c := newFakeConn()
	h.handle(context.Background(), c)
	c.feedClient(t, codec.ClientMsg{Type: codec.CMAuthenticate, Authenticate: &codec.AuthenticatePayload{Token: user}})
	return c
}

func pendingOf(h *harness, user string) (pendingSeek, bool) {
	h.srv.userMu.Lock()
	defer h.srv.userMu.Unlock()
	p, ok := h.srv.pendingSeeks[user]
	return p, ok
}

func poolHas(h *harness, seekID string) bool {
	h.pool.mu.Lock()
	defer h.pool.mu.Unlock()
	_, ok := h.pool.waiting[seekID]
	return ok
}

// Two SEEKs from one user, on one connection or two, leave exactly one waiting
// seek: the second. A double click is one seek, not an error.
func TestSecondSeekReplacesThePendingOne(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	c1 := authOnly(t, h, "alice")
	c1.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitUntil(t, 2*time.Second, "the first seek to be enqueued", func() bool { return poolTotal(h) == 1 })
	first, _ := pendingOf(h, "alice")

	c2 := authOnly(t, h, "alice") // a second connection of the same user
	c2.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitUntil(t, 2*time.Second, "the first seek to be replaced", func() bool {
		p, ok := pendingOf(h, "alice")
		return ok && p.seekID != first.seekID && poolTotal(h) == 1 && !poolHas(h, first.seekID) && poolHas(h, p.seekID)
	})

	// The one seek pairs once, and both records clear.
	cb := newFakeConn()
	h.handle(context.Background(), cb)
	authAndSeek(t, cb, "bob", "blitz")
	cb.waitForServer(t, codec.SMMatched, 2*time.Second)
	waitUntil(t, 2*time.Second, "pending records to clear on MATCHED", func() bool {
		_, a := pendingOf(h, "alice")
		_, b := pendingOf(h, "bob")
		return !a && !b && poolTotal(h) == 0
	})
}

// A closing connection withdraws the seek it made.
func TestClosingConnectionCancelsItsSeek(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	c1 := authOnly(t, h, "alice")
	c1.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitUntil(t, 2*time.Second, "the seek to be enqueued", func() bool { return poolTotal(h) == 1 })
	c1.Close()
	waitUntil(t, 2*time.Second, "the closed connection's seek to be withdrawn", func() bool { return poolTotal(h) == 0 })
	if _, ok := pendingOf(h, "alice"); ok {
		t.Fatal("the pending record outlived its connection")
	}
}

// Closing an OLDER connection must not withdraw a newer connection's seek.
func TestClosingOlderConnectionKeepsTheNewerSeek(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	c2 := authOnly(t, h, "alice")
	c2.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitUntil(t, 2*time.Second, "c2's seek", func() bool { return poolTotal(h) == 1 })
	c2seek, _ := pendingOf(h, "alice")
	c3 := authOnly(t, h, "alice")
	c3.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitUntil(t, 2*time.Second, "c3's seek to replace c2's", func() bool {
		p, ok := pendingOf(h, "alice")
		return ok && p.seekID != c2seek.seekID && poolTotal(h) == 1 && poolHas(h, p.seekID)
	})
	want, _ := pendingOf(h, "alice")
	c2.Close()
	time.Sleep(150 * time.Millisecond)
	if p, ok := pendingOf(h, "alice"); !ok || p.seekID != want.seekID || !poolHas(h, want.seekID) {
		t.Fatalf("closing the older connection withdrew the newer seek: ok=%v got=%q want=%q inPool=%v", ok, p.seekID, want.seekID, poolHas(h, want.seekID))
	}
}
