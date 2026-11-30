package service

import (
	"context"
	"testing"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

func TestFirstStartRecordsNoGap(t *testing.T) {
	r := newRig(t, "n1", newStore(), &fakeClock{wall: 10000, mono: 1})
	r.started()
	if g := r.gaps(); len(g) != 0 {
		t.Fatalf("a first start recorded gaps: %+v", g)
	}
	l := r.lease()
	if l.Incarnation != 1 || l.NodeID != "n1" || l.Nonce == game.SeedNonce {
		t.Fatalf("lease after a first start = %+v", l)
	}
	s := r.node.Snapshot()
	if s.Ready || s.Superseded || s.RenewedMs != l.RenewedMs {
		t.Fatalf("snapshot = %+v", s)
	}
	// Not Ready yet: no proof, and a renewal carries no start gap on a first start.
	r.clock.pass(500)
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	if g := r.gaps(); len(g) != 0 {
		t.Fatalf("a first start carried a start gap: %+v", g)
	}
}

func TestRestartUnderAnotherNodeRecordsTheDowntimeAsOneRealGap(t *testing.T) {
	store, clock := newStore(), &fakeClock{wall: 10000, mono: 1}
	a := newRig(t, "n1", store, clock)
	a.started()
	a.node.SetReady()
	clock.pass(500)
	if err := a.step(); err != nil {
		t.Fatal(err)
	}
	last := a.lease().RenewedMs

	clock.pass(20000) // the old process died; 20 s of downtime
	b := newRig(t, "n2", store, clock)
	ctx := context.Background()
	if err := b.node.TryStart(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.node.TryStart(ctx); err != nil { // loads the gaps
		t.Fatal(err)
	}
	if !b.node.started {
		t.Fatal("the restarted node did not start")
	}
	gaps := a.gaps()
	if len(gaps) != 1 || gaps[0].StartMs != last || gaps[0].EndMs != clock.wall || gaps[0].Suspect || gaps[0].NodeID != "n2" || gaps[0].Incarnation != 2 {
		t.Fatalf("gaps = %+v, want one real gap [%d, %d) by n2 incarnation 2", gaps, last, clock.wall)
	}
	// The old process is fenced.
	if err := a.step(); err == nil {
		clock.pass(500)
		if err := a.step(); err != ErrSuperseded {
			t.Fatalf("the old node's step = %v, want ErrSuperseded", err)
		}
	}
	if !a.node.Snapshot().Superseded || !a.hasAlarm("superseded") {
		t.Fatalf("old node: snapshot %+v alarms %v", a.node.Snapshot(), a.alarm)
	}
}

func TestMissingLeaseWithGapsOrLiveGamesRefusesToServe(t *testing.T) {
	ctx := context.Background()
	// live games exist
	r := newRig(t, "n1", newStore(), &fakeClock{wall: 10000, mono: 1})
	r.live = false
	for i := 0; i < 3; i++ {
		if err := r.node.TryStart(ctx); err != nil {
			t.Fatal(err)
		}
		r.clock.pass(1)
	}
	if r.node.started || !r.hasAlarm("first_start_refused") {
		t.Fatalf("started %v alarms %v: want a refusal", r.node.started, r.alarm)
	}
	if _, found, _ := r.store.LeaseStore.ReadLease(ctx, cluster); found {
		t.Fatal("a refused start created a lease")
	}

	// the seeding command allows the first deploy
	if err := r.store.SeedLease(ctx, cluster, "operator", r.clock.wall); err != nil {
		t.Fatal(err)
	}
	r.clock.pass(5)
	r.started()
	if gaps := r.gaps(); len(gaps) != 1 || gaps[0].Suspect {
		t.Fatalf("seeded start gaps = %+v, want one real gap", gaps)
	}

	// no lease but a stored gap
	s2 := newStore()
	s2.LeaseStore.(*game.MemStore).SeedLease(ctx, "other", "x", 1)
	r2 := newRig(t, "n1", s2, &fakeClock{wall: 10000, mono: 1})
	r2.store.LeaseStore = &gapsOnly{LeaseStore: s2.LeaseStore}
	r2.node.TryStart(ctx)
	if r2.node.started || !r2.hasAlarm("first_start_refused") {
		t.Fatalf("a missing lease with a stored gap started: %v", r2.alarm)
	}
}

// gapsOnly reports a gap and no lease.
type gapsOnly struct{ game.LeaseStore }

func (gapsOnly) ReadLease(context.Context, string) (game.Lease, bool, error) {
	return game.Lease{}, false, nil
}
func (gapsOnly) ReadGaps(context.Context, string) ([]game.Gap, error) {
	return []game.Gap{{StartMs: 1, EndMs: 5}}, nil
}

func TestStartWaitsForTheHostClockAndTheStoredStamp(t *testing.T) {
	ctx := context.Background()
	store, clock := newStore(), &fakeClock{wall: 10000, mono: 1}
	r := newRig(t, "n1", store, clock)
	r.synced = false
	r.node.TryStart(ctx)
	if r.node.started || !r.hasAlarm("clock_unsynchronised") || len(store.renews) != 0 {
		t.Fatalf("an unsynchronised clock must wait: started %v alarms %v", r.node.started, r.alarm)
	}
	r.synced = true

	// A host clock behind the stored lease waits until it passes.
	store.SeedLease(ctx, cluster, "old", 50000)
	for i := 0; i < 3; i++ {
		r.node.TryStart(ctx)
	}
	if r.node.started || len(store.renews) != 0 {
		t.Fatal("a clock behind the stored lease claimed anyway")
	}
	clock.wall = 50000 // equal is not enough: renewed_ms < t2
	r.node.TryStart(ctx)
	if len(store.renews) != 0 {
		t.Fatal("claimed at exactly the stored stamp")
	}
	clock.wall = 50001
	r.started()
}

func TestAClaimRetryReusesItsNonceAndAFailedReadChangesNothing(t *testing.T) {
	ctx := context.Background()
	store, clock := newStore(), &fakeClock{wall: 10000, mono: 1}
	store.SeedLease(ctx, cluster, "old", 5000)
	r := newRig(t, "n1", store, clock)

	// The claim fails before it commits.
	store.renew = func(game.Renewal) (bool, error) { return false, errBoom }
	r.node.TryStart(ctx)
	clock.pass(1)
	// Then it commits but the reply is lost, and the read-back also fails.
	store.renew = func(game.Renewal) (bool, error) {
		store.readFail = errBoom // the read-back that follows fails too
		return true, errBoom
	}
	r.node.TryStart(ctx)
	if r.node.started || r.node.claimed {
		t.Fatal("a claim with no read-back was taken as committed")
	}
	store.readFail = nil
	store.renew = nil
	clock.pass(1)
	r.started()

	// Two claim attempts were made, with the same nonce. The second committed
	// but its reply was lost; the start then found its own claim in the store and
	// adopted it, with no third claim over it.
	if len(store.renews) != 2 {
		t.Fatalf("claim attempts = %d, want 2", len(store.renews))
	}
	first := store.renews[0].Nonce
	if store.renews[1].Nonce != first {
		t.Fatalf("the retry used nonce %q, the first used %q", store.renews[1].Nonce, first)
	}
	if l := r.lease(); l.Nonce != first || l.Incarnation != 1 || l.NodeID != "n1" {
		t.Fatalf("lease = %+v, want incarnation 1 with nonce %q", l, first)
	}
	if g := r.gaps(); len(g) != 1 || g[0].StartMs != 5000 || g[0].Suspect {
		t.Fatalf("gaps = %+v, want the one real start gap from 5000", g)
	}
	if r.node.g0 != 5000 {
		t.Fatalf("start gap origin = %d, want 5000", r.node.g0)
	}
}
