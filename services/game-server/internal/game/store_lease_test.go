package game

import (
	"context"
	"errors"
	"testing"
)

// A gap stored at the same start that ends at or after the new one is never
// replaced by a shorter one. Renew cannot reach this state on its own (the lease
// condition forces a newer t2 than any stored gap end), so the test plants it.
// The refusal must also leave the lease unchanged: the two writes are one.
func TestMemRenewRefusesAGapThatEndsEarlierAndWritesNothing(t *testing.T) {
	ctx := context.Background()
	m := NewMemStore()
	if err := m.SeedLease(ctx, "c", "n", 1000); err != nil {
		t.Fatal(err)
	}
	m.leases["c"].gaps = map[int64]Gap{1500: {StartMs: 1500, EndMs: 9000, Incarnation: 0, NodeID: "n"}}
	claim := Renewal{Cluster: "c", ExpectNonce: SeedNonce, Incarnation: 1, Nonce: "h", RenewedMs: 1100, NodeID: "n"}
	if err := m.Renew(ctx, claim); err != nil {
		t.Fatal(err)
	}
	m.leases["c"].gaps = map[int64]Gap{1500: {StartMs: 1500, EndMs: 9000, Incarnation: 1, NodeID: "n"}}
	r := Renewal{Cluster: "c", ExpectIncarnation: 1, ExpectNonce: "h", Incarnation: 1, Nonce: "h", RenewedMs: 2000, NodeID: "n",
		Gap: &Gap{StartMs: 1500, EndMs: 2000}}
	if err := m.Renew(ctx, r); !errors.Is(err, ErrLeaseCondition) {
		t.Fatalf("Renew = %v, want ErrLeaseCondition", err)
	}
	if l, _, _ := m.ReadLease(ctx, "c"); l.RenewedMs != 1100 {
		t.Fatalf("a refused gap still moved the lease to %d", l.RenewedMs)
	}
	if g, _ := m.ReadGaps(ctx, "c"); len(g) != 1 || g[0].EndMs != 9000 {
		t.Fatalf("the stored gap was replaced: %+v", g)
	}
}
