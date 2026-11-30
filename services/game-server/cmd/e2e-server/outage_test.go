package main

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/engine"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/matchmaking"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/transport"
)

func newOutageServer(t *testing.T, store *game.MemStore) (*transport.Server, context.Context, context.CancelFunc, int) {
	t.Helper()
	oracle, err := engine.New()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	reg := transport.NewRegistry(ctx, store, oracle, transport.ConventionResolver{})
	srv := transport.NewServer(transport.DevAuthenticator{}, matchmaking.New(matchmaking.NewMemoryPool(), store, nil), reg)
	idx := game.DefaultIndexConfig("t-1", "1")
	if err := srv.SetIndex(idx); err != nil {
		t.Fatal(err)
	}
	return srv, ctx, cancel, idx.Shards
}

var fast = service.Config{PeriodMs: 20, TimeoutMs: 200, StaleMs: 400}

func TestTheNodeLoadsBeforeServingAndIsReadyAfterAdoption(t *testing.T) {
	store := game.NewMemStore()
	srv, ctx, cancel, shards := newOutageServer(t, store)
	defer cancel()
	node, err := startOutage(ctx, srv, store, "t", "t-1", shards, false, 5*time.Second, fast, func() { t.Error("superseded") })
	if err != nil {
		t.Fatal(err)
	}
	snap := node.Snapshot()
	if !snap.Loaded || snap.Ready || snap.Enabled {
		t.Fatalf("after load: %+v, want loaded, not ready, credit off", snap)
	}
	node.SetReady()
	deadline := time.Now().Add(5 * time.Second)
	for !node.Snapshot().Fresh(time.Now().UnixMilli(), node.StaleMs()) {
		if time.Now().After(deadline) {
			t.Fatalf("no proof after SetReady: %+v", node.Snapshot())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEnableWritesTheLease(t *testing.T) {
	store := game.NewMemStore()
	srv, ctx, cancel, shards := newOutageServer(t, store)
	defer cancel()
	if _, err := startOutage(ctx, srv, store, "t", "t-1", shards, true, 5*time.Second, fast, func() {}); err != nil {
		t.Fatal(err)
	}
	l, found, err := store.ReadLease(ctx, "t")
	if err != nil || !found || l.EnabledAtMs == 0 {
		t.Fatalf("lease %+v found=%v err=%v: want enabled_at_ms set", l, found, err)
	}
}

func TestWithoutTheEnableFlagTheCreditStaysOff(t *testing.T) {
	store := game.NewMemStore()
	srv, ctx, cancel, shards := newOutageServer(t, store)
	defer cancel()
	if _, err := startOutage(ctx, srv, store, "t", "t-1", shards, false, 5*time.Second, fast, func() {}); err != nil {
		t.Fatal(err)
	}
	l, _, _ := store.ReadLease(ctx, "t")
	if l.EnabledAtMs != 0 {
		t.Fatalf("enabled_at_ms = %d, want 0", l.EnabledAtMs)
	}
}

// A lease that cannot be started (gaps stored, no lease) must keep the server
// from listening: it fails instead of serving without a proof.
func TestAnUnstartableNodeFailsInsteadOfServing(t *testing.T) {
	store := game.NewMemStore()
	srv, ctx, cancel, shards := newOutageServer(t, store)
	defer cancel()
	if err := store.SeedLease(ctx, "t", "other", 1); err != nil { // a lease exists...
		t.Fatal(err)
	}
	// ...held by a process whose renewals the node cannot beat: make the clock
	// look behind it so the start waits (now <= lease.RenewedMs).
	cfg := fast
	cfg.Clock = behindClock{}
	_, err := startOutage(ctx, srv, store, "t", "t-1", shards, false, 300*time.Millisecond, cfg, func() {})
	if err == nil {
		t.Fatal("startOutage returned with no loaded lease")
	}
}

type behindClock struct{}

func (behindClock) NowMs() int64  { return 0 }
func (behindClock) MonoMs() int64 { return 0 }
