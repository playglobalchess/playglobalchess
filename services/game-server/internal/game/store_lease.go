package game

import (
	"context"
	"fmt"
	"sort"
)

// store_lease.go: MemStore's LeaseStore (GS-9 §4). It follows the same rules as
// the DynamoDB store: Renewal.Holds for the lease, and a gap at an existing
// StartMs replaces it only when it ends later. Both writes commit together.

var _ LeaseStore = (*MemStore)(nil)

type memLease struct {
	lease Lease
	gaps  map[int64]Gap // StartMs -> gap
}

func (m *MemStore) leaseLocked(cluster string) *memLease {
	if m.leases == nil {
		m.leases = make(map[string]*memLease)
	}
	return m.leases[cluster]
}

// ReadLease implements LeaseStore.
func (m *MemStore) ReadLease(ctx context.Context, cluster string) (Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, false, fmt.Errorf("memstore: context: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if l := m.leaseLocked(cluster); l != nil {
		return l.lease, true, nil
	}
	return Lease{}, false, nil
}

// ReadGaps implements LeaseStore.
func (m *MemStore) ReadGaps(ctx context.Context, cluster string) ([]Gap, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("memstore: context: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.leaseLocked(cluster)
	if l == nil {
		return []Gap{}, nil // like DynamoDB: empty and non-nil
	}
	out := make([]Gap, 0, len(l.gaps))
	for _, g := range l.gaps {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartMs < out[j].StartMs })
	return out, nil
}

// Renew implements LeaseStore.
func (m *MemStore) Renew(ctx context.Context, r Renewal) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memstore: context: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.leaseLocked(r.Cluster)
	if l == nil || !r.Holds(l.lease) {
		return fmt.Errorf("memstore: renew %s: %w", r.Cluster, ErrLeaseCondition)
	}
	g, hasGap := r.StoredGap()
	if hasGap {
		if old, ok := l.gaps[g.StartMs]; ok && old.EndMs >= g.EndMs {
			return fmt.Errorf("memstore: gap at %d already ends at %d: %w", g.StartMs, old.EndMs, ErrLeaseCondition)
		}
	}
	l.lease.Incarnation, l.lease.Nonce, l.lease.RenewedMs, l.lease.NodeID = r.Incarnation, r.Nonce, r.RenewedMs, r.NodeID
	if hasGap {
		if l.gaps == nil {
			l.gaps = make(map[int64]Gap)
		}
		l.gaps[g.StartMs] = g
	}
	return nil
}

// SeedLease implements LeaseStore.
func (m *MemStore) SeedLease(ctx context.Context, cluster, nodeID string, nowMs int64) error {
	if cluster == "" || nodeID == "" || nowMs <= 0 {
		return fmt.Errorf("lease: seed needs a cluster, a node and a positive time (%q, %q, %d)", cluster, nodeID, nowMs)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memstore: context: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaseLocked(cluster) != nil {
		return fmt.Errorf("memstore: seed %s: %w", cluster, ErrLeaseExists)
	}
	m.leases[cluster] = &memLease{lease: Lease{Nonce: SeedNonce, RenewedMs: nowMs, NodeID: nodeID}}
	return nil
}

// SetLeaseEnabled implements LeaseStore.
func (m *MemStore) SetLeaseEnabled(ctx context.Context, cluster string, atMs int64) error {
	if atMs < 0 {
		return fmt.Errorf("lease: negative enabled_at_ms %d", atMs)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memstore: context: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.leaseLocked(cluster)
	if l == nil {
		return fmt.Errorf("memstore: enable %s: %w", cluster, ErrNoLease)
	}
	l.lease.EnabledAtMs = atMs
	return nil
}
