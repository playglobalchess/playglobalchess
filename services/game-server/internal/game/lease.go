package game

import (
	"context"
	"errors"
	"fmt"
)

// lease.go: the GS-9 service record (§4). A lease says "this cluster was being
// served up to renewed_ms"; a gap says "from start_ms to end_ms the cluster
// could not prove it was serving". Both live in the event table under stream
// ids that do not start with "game/", so they are never a game's events.

// LeaseStreamID is the event-table partition holding the cluster's lease item.
func LeaseStreamID(cluster string) string { return "lease/" + cluster }

// GapStreamID is the event-table partition holding the cluster's gap items,
// sorted by their start_ms.
func GapStreamID(cluster string) string { return "svc/" + cluster }

// SeedNonce is the nonce of a freshly seeded lease (incarnation 0).
const SeedNonce = "seed"

// Lease is the stored lease item (GS-9 §4).
type Lease struct {
	Incarnation int64  // the persisted counter, +1 on every claim
	Nonce       string // random per claim; tells two processes apart
	RenewedMs   int64  // wall clock of the last committed renewal
	EnabledAtMs int64  // 0 = the credit is off; else it applies from this time
	NodeID      string // information only
}

// Gap is one stored interval [StartMs, EndMs) in which the cluster could not
// prove it was serving.
type Gap struct {
	StartMs     int64
	EndMs       int64
	Suspect     bool // a clock step or freeze: credited in full, never aborts
	Incarnation int64
	NodeID      string
}

// Renewal is one lease write: a renewal (same incarnation and nonce) or a claim
// (incarnation + 1 and a new nonce), optionally with the gap it records. The
// lease and the gap commit together or not at all, so the stored RenewedMs can
// never pass an unrecorded gap.
//
// The write holds only if the stored lease has ExpectIncarnation and
// ExpectNonce and a RenewedMs below this RenewedMs. Otherwise nothing is
// written and the error is ErrLeaseCondition.
type Renewal struct {
	Cluster           string
	ExpectIncarnation int64
	ExpectNonce       string
	Incarnation       int64
	Nonce             string
	RenewedMs         int64
	NodeID            string
	// Gap, when set, is stored with the lease. Only StartMs, EndMs and Suspect
	// are read: the store fills in the incarnation and node. EndMs must equal
	// RenewedMs. A gap at an existing StartMs replaces it, which is how a retry
	// with the same last-acknowledged time extends the same gap.
	Gap *Gap
}

var (
	// ErrLeaseCondition: the lease (or gap) condition did not hold, and nothing
	// was written. The caller reads the lease back to learn why.
	ErrLeaseCondition = errors.New("game: lease condition did not hold")
	// ErrNoLease: there is no lease to change (SetLeaseEnabled).
	ErrNoLease = errors.New("game: no lease")
	// ErrLeaseExists: SeedLease found a lease already stored.
	ErrLeaseExists = errors.New("game: lease already exists")
)

// Validate rejects a renewal no correct caller sends. It is a programming
// error, never ErrLeaseCondition, and nothing is written.
func (r Renewal) Validate() error {
	switch {
	case r.Cluster == "":
		return errors.New("lease: empty cluster")
	case r.ExpectNonce == "" || r.Nonce == "":
		return errors.New("lease: empty nonce")
	case r.NodeID == "":
		return errors.New("lease: empty node id")
	case r.RenewedMs <= 0:
		return fmt.Errorf("lease: renewed_ms %d must be positive", r.RenewedMs)
	case r.ExpectIncarnation < 0:
		return fmt.Errorf("lease: negative expected incarnation %d", r.ExpectIncarnation)
	}
	renewal := r.Incarnation == r.ExpectIncarnation && r.Nonce == r.ExpectNonce
	if renewal && r.Nonce == SeedNonce {
		// The seed nonce is the same constant for every node, so renewing it
		// fences nobody: two nodes could renew alternately for ever. The first
		// writer must claim (incarnation + 1, own random nonce).
		return errors.New("lease: the seed lease must be claimed before it is renewed")
	}
	claim := r.Incarnation == r.ExpectIncarnation+1 && r.Nonce != r.ExpectNonce
	if !renewal && !claim {
		return fmt.Errorf("lease: incarnation %d nonce %q is neither a renewal nor a claim of %d %q",
			r.Incarnation, r.Nonce, r.ExpectIncarnation, r.ExpectNonce)
	}
	if g := r.Gap; g != nil {
		if g.StartMs < 0 || g.EndMs <= g.StartMs {
			return fmt.Errorf("lease: gap [%d,%d) is empty or negative", g.StartMs, g.EndMs)
		}
		if g.EndMs != r.RenewedMs {
			return fmt.Errorf("lease: gap ends at %d but the lease is renewed at %d", g.EndMs, r.RenewedMs)
		}
	}
	return nil
}

// Holds reports whether the renewal's condition holds against the stored lease.
// It is the rule the DynamoDB condition expression states; MemStore uses it
// directly and the contract suite checks the two agree.
func (r Renewal) Holds(cur Lease) bool {
	return cur.Incarnation == r.ExpectIncarnation && cur.Nonce == r.ExpectNonce && cur.RenewedMs < r.RenewedMs
}

// StoredGap is the gap as stored, with the writer's identity filled in.
func (r Renewal) StoredGap() (Gap, bool) {
	if r.Gap == nil {
		return Gap{}, false
	}
	g := *r.Gap
	g.Incarnation, g.NodeID = r.Incarnation, r.NodeID
	return g, true
}

// LeaseStore is the lease and gap half of the event table (GS-9 §4). The three
// implementations (DynamoDB, MemStore, and the DynamoDB fake) share one
// contract suite.
type LeaseStore interface {
	// ReadLease returns the cluster's lease. found is false when none is stored.
	// The read is strongly consistent.
	ReadLease(ctx context.Context, cluster string) (l Lease, found bool, err error)
	// ReadGaps returns every stored gap of the cluster ordered by StartMs. The
	// read is strongly consistent and follows every page.
	ReadGaps(ctx context.Context, cluster string) ([]Gap, error)
	// Renew applies one Renewal atomically (see Renewal). The error is
	// ErrLeaseCondition when the condition did not hold. ErrLeaseCondition does
	// not by itself mean "superseded": a retry of a Renewal that already
	// committed also returns it (the stored renewed_ms is no longer below the
	// retry's). The caller reads the lease back: its own nonce with
	// renewed_ms >= its own RenewedMs means its earlier attempt landed. Any other
	// error may have committed: the caller reads the lease back too.
	Renew(ctx context.Context, r Renewal) error
	// SeedLease stores the first lease (incarnation 0, nonce SeedNonce,
	// RenewedMs = nowMs, credit off). ErrLeaseExists if one is stored.
	SeedLease(ctx context.Context, cluster, nodeID string, nowMs int64) error
	// SetLeaseEnabled sets enabled_at_ms (0 turns the credit off). It never
	// creates a lease: ErrNoLease if none is stored.
	SetLeaseEnabled(ctx context.Context, cluster string, atMs int64) error
}
