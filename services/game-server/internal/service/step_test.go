package service

import (
	"context"
	"testing"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// ready returns a rig whose node is started, Ready and renewing.
func ready(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, "n1", newStore(), &fakeClock{wall: 10000, mono: 1})
	r.started()
	r.node.SetReady()
	r.clock.pass(500)
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	if !r.node.Snapshot().Ready {
		t.Fatal("the node is not Ready after SetReady and a renewal")
	}
	return r
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func TestRenewalsRecordNoGapWhileTheProofHolds(t *testing.T) {
	r := ready(t)
	for i := 0; i < 5; i++ {
		r.clock.pass(500)
		if err := r.step(); err != nil {
			t.Fatal(err)
		}
	}
	if g := r.gaps(); len(g) != 0 {
		t.Fatalf("gaps = %+v", g)
	}
	if !r.node.Snapshot().Fresh(r.clock.wall, DefaultStaleMs) {
		t.Fatal("no proof after a renewal")
	}
	if r.node.Snapshot().RenewedMs != r.lease().RenewedMs {
		t.Fatal("the snapshot is behind the store")
	}
}

func TestALateRenewalCarriesTheGapAndAnExtendedRetryKeepsItsStart(t *testing.T) {
	r := ready(t)
	last := r.lease().RenewedMs
	r.clock.pass(3000) // longer than S
	r.store.renew = func(game.Renewal) (bool, error) { return false, errBoom }
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	if r.node.Snapshot().RenewedMs != last || len(r.gaps()) != 0 {
		t.Fatal("a failed renewal changed the record")
	}
	r.store.renew = nil
	r.clock.pass(500)
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	g := r.gaps()
	if len(g) != 1 || g[0].StartMs != last || g[0].EndMs != r.clock.wall || g[0].Suspect {
		t.Fatalf("gaps = %+v, want one real gap starting at %d", g, last)
	}
	if got := r.node.Snapshot().Gaps; len(got) != 1 || got[0].StartMs != last {
		t.Fatalf("snapshot gaps = %+v", got)
	}
}

func TestReplyLostAfterACommitIsAdoptedGapIncluded(t *testing.T) {
	r := ready(t)
	last := r.lease().RenewedMs
	r.clock.pass(4000)
	r.store.renew = func(game.Renewal) (bool, error) { return true, errBoom }
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	now := r.clock.wall
	if s := r.node.Snapshot(); s.RenewedMs != now || len(s.Gaps) != 1 || s.Gaps[0].StartMs != last {
		t.Fatalf("snapshot = %+v: the committed renewal and its gap were not adopted", s)
	}
}

func TestATimedOutAttemptCommitsLateAndTheNextExtendsTheSameGap(t *testing.T) {
	r := ready(t)
	last := r.lease().RenewedMs
	r.clock.pass(4000)
	t1 := r.clock.wall
	// The attempt times out in the caller's view, and the store commits it afterwards.
	var late game.Renewal
	r.store.renew = func(x game.Renewal) (bool, error) { late = x; return false, errBoom }
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	r.store.renew = nil
	if err := r.store.LeaseStore.Renew(context.Background(), late); err != nil { // the late commit
		t.Fatal(err)
	}
	if r.node.Snapshot().RenewedMs != last {
		t.Fatal("the node adopted a commit it never saw")
	}
	r.clock.pass(500)
	if err := r.step(); err != nil {
		t.Fatalf("the next renewal after a late commit: %v", err)
	}
	g := r.gaps()
	if len(g) != 1 || g[0].StartMs != last || g[0].EndMs != r.clock.wall || t1 >= r.clock.wall {
		t.Fatalf("gaps = %+v, want the one gap from %d extended to %d", g, last, r.clock.wall)
	}
}

func TestAReadBackAfterABackwardWallStepAdoptsNothing(t *testing.T) {
	r := ready(t)
	before := r.node.Snapshot().RenewedMs
	sent := len(r.store.renews)
	paused := r.node.Paused()
	r.clock.wall -= 5000 // the wall clock steps back
	r.clock.mono += 100
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	if len(r.store.renews) != sent {
		t.Fatal("a renewal was sent while the wall clock was behind the last stamp")
	}
	if r.node.Snapshot().RenewedMs != before || len(r.gaps()) != 0 {
		t.Fatalf("after a backward step: snapshot %+v gaps %+v", r.node.Snapshot(), r.gaps())
	}
	if r.node.Snapshot().Fresh(r.clock.wall, DefaultStaleMs) {
		t.Fatal("a negative age must not be a proof")
	}
	if !isClosed(paused) {
		t.Fatal("the pause was not announced")
	}
}

func TestAForeignNonceStopsServing(t *testing.T) {
	r := ready(t)
	other := game.Renewal{Cluster: cluster, ExpectIncarnation: r.lease().Incarnation, ExpectNonce: r.lease().Nonce,
		Incarnation: r.lease().Incarnation + 1, Nonce: "intruder", RenewedMs: r.clock.wall + 1, NodeID: "n9"}
	if err := r.store.LeaseStore.Renew(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	r.clock.pass(500)
	if err := r.step(); err != ErrSuperseded {
		t.Fatalf("step = %v, want ErrSuperseded", err)
	}
	if s := r.node.Snapshot(); !s.Superseded || s.Fresh(r.clock.wall, DefaultStaleMs) {
		t.Fatalf("snapshot = %+v", s)
	}
	if err := r.step(); err != ErrSuperseded {
		t.Fatal("a superseded node kept going")
	}
}

func TestAFailedLeaseReadChangesNothing(t *testing.T) {
	r := ready(t)
	before := *r.node.Snapshot()
	r.clock.pass(500)
	r.store.renew = func(game.Renewal) (bool, error) { return false, errBoom }
	r.store.readFail = errBoom
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	after := r.node.Snapshot()
	if after.RenewedMs != before.RenewedMs || after.Superseded || len(after.Gaps) != len(before.Gaps) {
		t.Fatalf("a failed read changed the snapshot: %+v -> %+v", before, after)
	}
}
