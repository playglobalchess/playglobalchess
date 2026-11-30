package transport

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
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

// A draw offer reaches every tab of the opponent.
func TestDrawOfferFansOutToEveryTab(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	a1, a2, b, gid, seatA := pairTabs(t, h)
	white, black := a1, b
	if seatA != 0 {
		white, black = b, a1
	}
	moveAndAwaitBoth(t, white, black, gid, 1, "e2e4")
	moveAndAwaitBoth(t, black, white, gid, 2, "e7e5")
	b.feedClient(t, codec.ClientMsg{Type: codec.CMOfferDraw, GameID: gid})
	a1.waitForServer(t, codec.SMDrawOffered, 2*time.Second)
	a2.waitForServer(t, codec.SMDrawOffered, 2*time.Second)
}

// STATE after a takeback goes to every connection of both seats, one body per seat.
func TestBroadcastStateReachesEveryConnectionOfBothSeats(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	ctx := context.Background()
	a1, a2, b, gid, _ := pairTabs(t, h)
	snap, err := h.srv.reg.sessions[gid].s.StateSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h.srv.broadcastState(ctx, gid, snap)
	for name, c := range map[string]*fakeConn{"alice tab1": a1, "alice tab2": a2, "bob": b} {
		c.waitForServer(t, codec.SMState, 2*time.Second)
		if n := count(t, c, codec.SMState); n != 1 {
			t.Fatalf("%s: %d STATE frames, want 1", name, n)
		}
	}
}

// addConn adds once and never changes the slice it was given.
func TestAddConnNeverMutatesTheOldSlice(t *testing.T) {
	a, b := newFakeConn(), newFakeConn()
	backing := make([]Conn, 1, 8) // spare capacity: an in-place append would write into it
	backing[0] = a
	got := addConn(backing, b)
	if len(got) != 2 || got[1] != Conn(b) {
		t.Fatalf("addConn = %v", got)
	}
	if len(backing) != 1 || backing[:2][1] != nil {
		t.Fatal("addConn wrote into the slice it was given")
	}
	if again := addConn(got, b); len(again) != 2 {
		t.Fatal("addConn added a duplicate")
	}
}

// Review of #242: a login refused at the connection bound, after the index
// lookup, must not consume the user's missed ending. The bound is taken before
// anything is sent or deleted.
func TestRefusedLoginAtTheBoundKeepsTheMissedEnding(t *testing.T) {
	h, st := indexedHarness(t)
	defer h.cancel()
	ctx := context.Background()
	_, _, gameID, _, _ := pair(t, h, ctx, "alice", "bob")
	h.srv.dropGame(gameID) // as after a restart: nothing live on this node
	sid := game.StreamIDFor(gameID)
	evs, err := st.Load(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	end := game.Event{Type: game.EvGameEnded, GameEnded: &game.GameEnded{ResultVector: []game.Result{game.ResultDraw, game.ResultDraw}, Termination: game.TermAbort}}
	if err := st.AppendBatch(ctx, sid, uint32(len(evs)), []game.Event{end}); err != nil {
		t.Fatal(err)
	}
	liveBefore, _ := st.UserLiveGames(ctx, "bob", 5)
	recentBefore, _ := st.UserRecentGames(ctx, "bob", 5)
	if len(liveBefore)+len(recentBefore) == 0 {
		t.Fatal("setup: bob has no index rows to lose")
	}
	// Bob's own first connection is still registered. Fill the bound between the
	// lookup and the registration, as concurrent logins would.
	h.srv.afterLookup = func(uid string) {
		for len(h.srv.userConnsOf(uid)) < maxConnsPerUser {
			h.srv.registerConn(uid, newFakeConn())
		}
	}
	c := reconnect(t, h, ctx, "bob")
	if e := c.waitForServer(t, codec.SMError, 2*time.Second); e.Error.Code != codec.ECRateLimited {
		t.Fatalf("error code = 0x%02x, want RATE_LIMITED", e.Error.Code)
	}
	waitUntil(t, 2*time.Second, "the refused connection to close", c.isClosed)
	if n := count(t, c, codec.SMState); n != 0 {
		t.Fatalf("the refused connection was sent %d STATE frames", n)
	}
	liveAfter, _ := st.UserLiveGames(ctx, "bob", 5)
	recentAfter, _ := st.UserRecentGames(ctx, "bob", 5)
	if len(liveAfter) != len(liveBefore) || len(recentAfter) != len(recentBefore) {
		t.Fatalf("the refused login changed bob's rows: live %d->%d, recent %d->%d",
			len(liveBefore), len(liveAfter), len(recentBefore), len(recentAfter))
	}
}
