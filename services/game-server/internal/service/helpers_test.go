package service

import (
	"context"
	"errors"
	"testing"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// fakeClock: wall and monotonic time that tests move by hand.
type fakeClock struct{ wall, mono int64 }

func (c *fakeClock) NowMs() int64  { return c.wall }
func (c *fakeClock) MonoMs() int64 { return c.mono }

// pass moves both clocks: real time passing.
func (c *fakeClock) pass(ms int64) { c.wall += ms; c.mono += ms }

// step moves only the wall clock: a clock step or a VM freeze.
func (c *fakeClock) step(ms int64) { c.wall += ms }

// flaky wraps a store and lets a test fail or lose a call.
type flaky struct {
	game.LeaseStore
	// renew decides one Renew: commit says whether the write really happens,
	// err is what the caller sees. Nil means a plain pass-through.
	renew    func(r game.Renewal) (commit bool, err error)
	readFail error
	renews   []game.Renewal
}

var errBoom = errors.New("boom")

func (f *flaky) Renew(ctx context.Context, r game.Renewal) error {
	f.renews = append(f.renews, r)
	if f.renew == nil {
		return f.LeaseStore.Renew(ctx, r)
	}
	commit, err := f.renew(r)
	if commit {
		if ierr := f.LeaseStore.Renew(ctx, r); ierr != nil {
			return ierr
		}
	}
	return err
}

func (f *flaky) ReadLease(ctx context.Context, c string) (game.Lease, bool, error) {
	if f.readFail != nil {
		return game.Lease{}, false, f.readFail
	}
	return f.LeaseStore.ReadLease(ctx, c)
}

type rig struct {
	t      *testing.T
	store  *flaky
	clock  *fakeClock
	alarm  []string
	live   bool // live_games is empty
	synced bool
	node   *Node
	n      int
}

const cluster = "c"

func newRig(t *testing.T, nodeID string, store *flaky, clock *fakeClock) *rig {
	r := &rig{t: t, store: store, clock: clock, live: true, synced: true}
	r.node = r.newNode(nodeID)
	return r
}

func (r *rig) newNode(nodeID string) *Node {
	n, err := New(Config{
		Cluster: cluster, NodeID: nodeID, Store: r.store, Clock: r.clock,
		LiveGamesEmpty: func(context.Context) (bool, error) { return r.live, nil },
		ClockSynced:    func() bool { return r.synced },
		NewNonce:       func() string { r.n++; return "nonce-" + nodeID + string(rune('0'+r.n)) },
		Alarm:          func(kind, _ string) { r.alarm = append(r.alarm, kind) },
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) hasAlarm(kind string) bool {
	for _, a := range r.alarm {
		if a == kind {
			return true
		}
	}
	return false
}

func newStore() *flaky { return &flaky{LeaseStore: game.NewMemStore()} }

// started brings a node through a first start and returns it serving.
func (r *rig) started() {
	r.t.Helper()
	ctx := context.Background()
	for i := 0; i < 4 && !r.node.started; i++ {
		if err := r.node.TryStart(ctx); err != nil {
			r.t.Fatal(err)
		}
		r.clock.pass(1)
	}
	if !r.node.started {
		r.t.Fatal("the node did not start")
	}
}

func (r *rig) lease() game.Lease {
	r.t.Helper()
	l, ok, err := r.store.LeaseStore.ReadLease(context.Background(), cluster)
	if err != nil || !ok {
		r.t.Fatalf("lease: %v %v", ok, err)
	}
	return l
}

func (r *rig) gaps() []game.Gap {
	r.t.Helper()
	g, err := r.store.LeaseStore.ReadGaps(context.Background(), cluster)
	if err != nil {
		r.t.Fatal(err)
	}
	return g
}

func (r *rig) step() error { return r.node.Step(context.Background()) }
