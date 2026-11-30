package service

import (
	"context"
	"testing"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// A gap judged suspect by one attempt stays suspect when a later attempt extends
// it, even if that attempt alone would call it real.
func TestASuspectGapStaysSuspectWhenExtended(t *testing.T) {
	r := ready(t)
	last := r.lease().RenewedMs
	r.clock.step(60000) // wall jumps, monotonic does not: suspect
	r.store.renew = func(game.Renewal) (bool, error) { return false, errBoom }
	if err := r.step(); err != nil { // the attempt fails
		t.Fatal(err)
	}
	r.store.renew = nil
	r.clock.mono += 60000 // the monotonic clock catches up (a wall step back and forward)
	r.clock.pass(500)
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	g := r.gaps()
	if len(g) != 1 || g[0].StartMs != last || !g[0].Suspect {
		t.Fatalf("gaps = %+v, want the one gap from %d still suspect", g, last)
	}
}

func TestPausedRearmsForASecondPause(t *testing.T) {
	r := ready(t)
	for round := 0; round < 2; round++ {
		paused, restored := r.node.Paused(), r.node.Restored()
		r.clock.pass(DefaultStaleMs + 1000) // no renewal: the proof lapses
		if err := r.step(); err != nil {    // this step renews and records the gap
			t.Fatal(err)
		}
		if !isClosed(paused) {
			t.Fatalf("round %d: no pause announced", round)
		}
		if !isClosed(restored) {
			t.Fatalf("round %d: no restoration announced", round)
		}
	}
}

func TestAStrangersClaimIsClaimedOverWithANewNonce(t *testing.T) {
	ctx := context.Background()
	store, clock := newStore(), &fakeClock{wall: 10000, mono: 1}
	a := newRig(t, "n1", store, clock)
	a.started()
	a.node.SetReady()
	clock.pass(500)
	a.step()
	before := a.lease()
	clock.pass(2000)
	b := newRig(t, "n2", store, clock) // a second process starts while n1 is alive
	b.node.TryStart(ctx)
	b.node.TryStart(ctx)
	if l := b.lease(); l.Incarnation != before.Incarnation+1 || l.NodeID != "n2" || l.Nonce == before.Nonce {
		t.Fatalf("lease = %+v after a takeover of %+v", l, before)
	}
	clock.pass(500)
	if err := a.step(); err != ErrSuperseded {
		t.Fatalf("the live old holder = %v, want ErrSuperseded", err)
	}
}

func TestAnUnreadableLiveGamesCheckBlocksAFirstStartWithAnAlarm(t *testing.T) {
	r := newRig(t, "n1", newStore(), &fakeClock{wall: 10000, mono: 1})
	r.node.cfg.LiveGamesEmpty = func(context.Context) (bool, error) { return false, errBoom }
	for i := 0; i < 3; i++ {
		if err := r.node.TryStart(context.Background()); err != nil {
			t.Fatal(err)
		}
		r.clock.pass(1)
	}
	if r.node.started || !r.hasAlarm("live_games_unreadable") {
		t.Fatalf("started %v alarms %v", r.node.started, r.alarm)
	}
	if _, found, _ := r.store.LeaseStore.ReadLease(context.Background(), cluster); found {
		t.Fatal("a lease was seeded without knowing the live games")
	}
}

// A failed lease reread is not retried on every renewal.
func TestAFailedRereadWaitsForTheNextInterval(t *testing.T) {
	r := ready(t)
	r.store.readFail = errBoom
	reads := 0
	counting := &countingReads{LeaseStore: r.store, n: &reads}
	r.node.cfg.Store = counting
	r.clock.pass(10000)       // the first reread is due
	for i := 0; i < 20; i++ { // then 10 s of renewals
		r.clock.pass(500)
		if err := r.step(); err != nil {
			t.Fatal(err)
		}
	}
	if reads > 2 {
		t.Fatalf("%d lease reads in 10 s with the store failing, want at most 2", reads)
	}
}

type countingReads struct {
	game.LeaseStore
	n *int
}

func (c *countingReads) ReadLease(ctx context.Context, cl string) (game.Lease, bool, error) {
	*c.n++
	return c.LeaseStore.ReadLease(ctx, cl)
}
