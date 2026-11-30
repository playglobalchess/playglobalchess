package transport

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
)

// GS-5 Q-MM8 (#105): every connection of a user receives that user's frames.

func waitConns(t *testing.T, h *harness, user string, n int) {
	t.Helper()
	waitUntil(t, 2*time.Second, "the user's connections to register", func() bool {
		return len(h.srv.userConnsOf(user)) == n
	})
}

// pairTabs pairs alice (two tabs, tab 1 seeks) with bob. Returns both alice tabs,
// bob, the game id and alice's seat.
func pairTabs(t *testing.T, h *harness) (a1, a2, b *fakeConn, gid string, seatA uint8) {
	t.Helper()
	a1, a2 = authOnly(t, h, "alice"), authOnly(t, h, "alice")
	waitConns(t, h, "alice", 2)
	a1.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitUntil(t, 2*time.Second, "alice's seek to be enqueued", func() bool { return poolTotal(h) == 1 })
	b = newFakeConn()
	h.handle(context.Background(), b)
	authAndSeek(t, b, "bob", "blitz")
	m1 := a1.waitForServer(t, codec.SMMatched, 2*time.Second)
	m2 := a2.waitForServer(t, codec.SMMatched, 2*time.Second)
	b.waitForServer(t, codec.SMMatched, 2*time.Second)
	if m1.Matched.GameID != m2.Matched.GameID || m1.Matched.SeatIdx != m2.Matched.SeatIdx {
		t.Fatalf("the two tabs got different games or seats: %+v vs %+v", m1.Matched, m2.Matched)
	}
	return a1, a2, b, m1.Matched.GameID, m1.Matched.SeatIdx
}

// A pairing reaches every tab of the user, including one that never sent a SEEK.
func TestMatchedReachesEveryTab(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	pairTabs(t, h)
}

// A move from the second tab is accepted, and its ack and the opponent's reply
// reach both tabs.
func TestMovesFanOutToEveryTab(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	a1, a2, b, gid, seatA := pairTabs(t, h)
	white, black := a2, b
	if seatA != 0 {
		white, black = b, a2
	}
	moveAndAwaitBoth(t, white, black, gid, 1, "e2e4")
	moveAndAwaitBoth(t, black, white, gid, 2, "e7e5")
	for name, c := range map[string]*fakeConn{"tab1": a1, "tab2": a2} {
		if n := count(t, c, codec.SMMoveAccepted); n != 2 {
			t.Fatalf("%s got %d MOVE_ACCEPTED, want 2", name, n)
		}
	}
}

// GAME_END reaches both tabs once each.
func TestGameEndFansOutToEveryTab(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	a1, a2, b, gid, _ := pairTabs(t, h)
	b.feedClient(t, codec.ClientMsg{Type: codec.CMResign, GameID: gid})
	a1.waitForServer(t, codec.SMGameEnd, 2*time.Second)
	a2.waitForServer(t, codec.SMGameEnd, 2*time.Second)
	time.Sleep(100 * time.Millisecond)
	for name, c := range map[string]*fakeConn{"tab1": a1, "tab2": a2} {
		if n := count(t, c, codec.SMGameEnd); n != 1 {
			t.Fatalf("%s got %d GAME_END, want 1", name, n)
		}
	}
}

// Closing one tab leaves the other seated and receiving.
func TestClosingOneTabKeepsTheOther(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	a1, a2, b, gid, seatA := pairTabs(t, h)
	a1.Close()
	waitConns(t, h, "alice", 1)
	white, black := a2, b
	if seatA != 0 {
		white, black = b, a2
	}
	moveAndAwaitBoth(t, white, black, gid, 1, "e2e4")
	if _, ok := h.srv.seatOf(h.srv.userConnsOf("alice")[0], gid); !ok {
		t.Fatal("the remaining tab lost its seat")
	}
}

// A tab opened mid-game is restored and, unlike before, the first tab keeps
// receiving too.
func TestSecondLoginMidGameKeepsTheFirstTab(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	ctx := context.Background()
	ca, cb, gid, seatA, _ := pair(t, h, ctx, "alice", "bob")
	tab2 := reconnect(t, h, ctx, "alice")
	tab2.waitForServer(t, codec.SMState, 2*time.Second)
	waitConns(t, h, "alice", 2)
	white, black := ca, cb
	if seatA != 0 {
		white, black = cb, ca
	}
	moveAndAwaitBoth(t, white, black, gid, 1, "e2e4")
	tab2.waitForServer(t, codec.SMMoveAccepted, 2*time.Second)
	if n := count(t, ca, codec.SMMoveAccepted); n != 1 {
		t.Fatalf("the first tab got %d MOVE_ACCEPTED, want 1", n)
	}
}

// Past maxConnsPerUser the newest login is refused with RATE_LIMITED and closed;
// the open connections are untouched, and a slot freed by a close is usable.
func TestConnectionCapRefusesTheNewest(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	var open []*fakeConn
	for i := 0; i < maxConnsPerUser; i++ {
		open = append(open, authOnly(t, h, "alice"))
	}
	waitConns(t, h, "alice", maxConnsPerUser)

	extra := authOnly(t, h, "alice")
	e := extra.waitForServer(t, codec.SMError, 2*time.Second)
	if e.Error.Code != codec.ECRateLimited {
		t.Fatalf("error code = 0x%02x, want RATE_LIMITED", e.Error.Code)
	}
	waitUntil(t, 2*time.Second, "the refused connection to close", extra.isClosed)
	if got := len(h.srv.userConnsOf("alice")); got != maxConnsPerUser {
		t.Fatalf("%d connections registered, want %d", got, maxConnsPerUser)
	}
	for i, c := range open {
		if c.isClosed() {
			t.Fatalf("open connection %d was closed by the refusal", i)
		}
	}

	open[0].Close()
	waitConns(t, h, "alice", maxConnsPerUser-1)
	authOnly(t, h, "alice")
	waitConns(t, h, "alice", maxConnsPerUser)
}

// registerConn is atomic: concurrent registrations never pass the bound.
func TestRegisterConnBoundHoldsUnderRace(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	var wg sync.WaitGroup
	var admitted atomic.Int32
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if h.srv.registerConn("alice", newFakeConn()) {
				admitted.Add(1)
			}
		}()
	}
	wg.Wait()
	if admitted.Load() != maxConnsPerUser || len(h.srv.userConnsOf("alice")) != maxConnsPerUser {
		t.Fatalf("admitted %d, registered %d, want %d", admitted.Load(), len(h.srv.userConnsOf("alice")), maxConnsPerUser)
	}
}

// A slice taken before a removal is not changed by it (senders iterate without a lock).
func TestRemoveConnNeverMutatesTheOldSlice(t *testing.T) {
	a, b, c := newFakeConn(), newFakeConn(), newFakeConn()
	old := []Conn{a, b, c}
	got := removeConn(old, b)
	if len(got) != 2 || got[0] != Conn(a) || got[1] != Conn(c) {
		t.Fatalf("removeConn = %v", got)
	}
	if old[0] != Conn(a) || old[1] != Conn(b) || old[2] != Conn(c) {
		t.Fatal("removeConn changed the slice it was given")
	}
}
