package service

import (
	"testing"
)

// Review round 3: a node that has not read the lease yet must read as "proof
// required, not fresh", never as "the switch is off".
func TestAnUnloadedNodeRequiresAProofAndHasNone(t *testing.T) {
	r := newRig(t, "n1", newStore(), &fakeClock{wall: 1_000_000, mono: 1_000})
	s := r.node.Snapshot()
	if s == nil || s.Loaded || !s.Required() {
		t.Fatalf("unloaded snapshot: %+v required=%v", s, s.Required())
	}
	if s.Fresh(1_000_000, DefaultStaleMs) {
		t.Fatal("an unloaded node must not hold a proof")
	}
	r.started()
	if got := r.node.Snapshot(); !got.Loaded {
		t.Fatalf("a started node's snapshot is loaded: %+v", got)
	}
}

func TestALoadedSnapshotWithTheSwitchOffNeedsNoProof(t *testing.T) {
	s := &Snapshot{Loaded: true}
	if s.Required() {
		t.Fatal("a loaded snapshot with the switch off needs no proof")
	}
	if (*Snapshot)(nil).Required() {
		t.Fatal("a nil snapshot is the switch off")
	}
}
