package service

import (
	"context"
	"testing"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

func TestSuspectClassification(t *testing.T) {
	// A VM freeze or forward step: the wall clock jumps, the monotonic one does not.
	r := ready(t)
	r.clock.step(60000)
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	g := r.gaps()
	if len(g) != 1 || !g[0].Suspect || !r.hasAlarm("suspect_gap") {
		t.Fatalf("a wall step: gaps %+v alarms %v, want one suspect gap and an alarm", g, r.alarm)
	}
	// A process pause (SIGSTOP, GC): both clocks advance, so the gap is real.
	r2 := ready(t)
	r2.clock.pass(60000)
	if err := r2.step(); err != nil {
		t.Fatal(err)
	}
	if g := r2.gaps(); len(g) != 1 || g[0].Suspect || r2.hasAlarm("suspect_gap") {
		t.Fatalf("a pause: gaps %+v alarms %v, want one real gap", g, r2.alarm)
	}
	// A suspect gap over T credits and never aborts.
	r3 := ready(t)
	r3.clock.step(3600000)
	if err := r3.step(); err != nil {
		t.Fatal(err)
	}
	if s := r3.node.Snapshot(); s.LongRealStartMs != 0 || len(s.Gaps) != 1 {
		t.Fatalf("snapshot = %+v: a suspect gap over T must credit and not abort", s)
	}
}

func TestARealGapOverTSetsLongRealStartAndRestores(t *testing.T) {
	r := ready(t)
	last := r.lease().RenewedMs
	restored := r.node.Restored()
	r.clock.pass(DefaultAbortMs + 5000)
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	if s := r.node.Snapshot(); s.LongRealStartMs != last {
		t.Fatalf("LongRealStartMs = %d, want %d", s.LongRealStartMs, last)
	}
	if !isClosed(restored) {
		t.Fatal("Restored() did not fire for a gap longer than T")
	}
}

func TestStartGapGrowsUntilReadyAndACrashDuringAdoptionAddsUp(t *testing.T) {
	store, clock := newStore(), &fakeClock{wall: 10000, mono: 1}
	a := newRig(t, "n1", store, clock)
	a.started()
	a.node.SetReady()
	clock.pass(500)
	a.step()
	last := a.lease().RenewedMs

	// A restart: 90 s down, then adoption that never finishes before a second crash.
	clock.pass(90000)
	b := newRig(t, "n2", store, clock)
	ctx := context.Background()
	b.node.TryStart(ctx)
	b.node.TryStart(ctx)
	for i := 0; i < 4; i++ {
		clock.pass(500)
		if err := b.step(); err != nil { // not Ready: every renewal carries the start gap
			t.Fatal(err)
		}
	}
	if s := b.node.Snapshot(); s.Ready || s.Fresh(clock.wall, DefaultStaleMs) {
		t.Fatalf("an adopting node has a proof: %+v", s)
	}
	g := b.gaps()
	if len(g) != 1 || g[0].StartMs != last || g[0].EndMs != clock.wall || g[0].Suspect {
		t.Fatalf("start gap = %+v, want one real gap from %d to now", g, last)
	}
	crashed := clock.wall

	// n2 crashes during adoption; n3 starts 40 s later. The two gaps abut.
	clock.pass(40000)
	c := newRig(t, "n3", store, clock)
	c.node.TryStart(ctx)
	c.node.TryStart(ctx)
	gaps := c.gaps()
	if len(gaps) != 2 || gaps[1].StartMs != crashed {
		t.Fatalf("gaps = %+v, want two abutting items", gaps)
	}
	if s := c.node.Snapshot(); s.LongRealStartMs != last || len(s.Gaps) != 1 {
		t.Fatalf("snapshot %+v: a crash loop inside the start window must add up past T (%d)", s, DefaultAbortMs)
	}
}

func TestReadyFlipsOnTheNextRenewalAndRestoredFires(t *testing.T) {
	r := newRig(t, "n1", newStore(), &fakeClock{wall: 10000, mono: 1})
	r.started()
	restored := r.node.Restored()
	r.clock.pass(500)
	r.step()
	if isClosed(restored) || r.node.Snapshot().Ready {
		t.Fatal("Ready before SetReady")
	}
	r.node.SetReady()
	// A watcher blocked on Restored() must see the new snapshot when it wakes.
	seen := make(chan *Snapshot, 1)
	go func() { <-restored; seen <- r.node.Snapshot() }()
	r.clock.pass(500)
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	// Order (publish, then close) is by construction in committed(); a goroutine
	// that is scheduled late cannot prove it, so this checks the outcome only.
	if s := <-seen; !s.Ready || !s.Fresh(r.clock.wall, DefaultStaleMs) {
		t.Fatalf("a watcher woke on Restored() and read %+v", s)
	}
	if isClosed(r.node.Restored()) {
		t.Fatal("Restored() returned a closed channel that is not replaced")
	}
}

func TestPausedFiresOncePerPauseAndRestoredWhenTheProofReturns(t *testing.T) {
	r := ready(t)
	paused, restored := r.node.Paused(), r.node.Restored()
	r.store.renew = func(game.Renewal) (bool, error) { return false, errBoom }
	for i := 0; i < 4; i++ { // the store is down: no renewal commits
		r.clock.pass(500)
		r.step()
	}
	if !isClosed(paused) {
		t.Fatal("no pause after the proof expired")
	}
	if isClosed(restored) {
		t.Fatal("restored before any renewal committed")
	}
	next := r.node.Paused()
	r.clock.pass(500)
	r.step()
	if isClosed(next) {
		t.Fatal("Paused() fired twice for one pause")
	}
	r.store.renew = nil
	r.clock.pass(500)
	if err := r.step(); err != nil {
		t.Fatal(err)
	}
	if !isClosed(restored) {
		t.Fatal("Restored() did not fire when the proof returned")
	}
}

func TestTheTenSecondRereadLearnsTheSwitchAndRenewalsKeepIt(t *testing.T) {
	r := ready(t)
	if r.node.Snapshot().Enabled {
		t.Fatal("enabled before the operator turned it on")
	}
	if err := r.store.LeaseStore.SetLeaseEnabled(context.Background(), cluster, 777); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ { // 12.5 s of renewals
		r.clock.pass(500)
		if err := r.step(); err != nil {
			t.Fatal(err)
		}
	}
	if s := r.node.Snapshot(); !s.Enabled || s.EnabledAtMs != 777 {
		t.Fatalf("snapshot = %+v, want enabled at 777", s)
	}
	if l := r.lease(); l.EnabledAtMs != 777 {
		t.Fatalf("renewals overwrote enabled_at_ms: %+v", l)
	}
}

func TestConfigRejectsAProofWindowThatCannotHold(t *testing.T) {
	_, err := New(Config{Cluster: cluster, NodeID: "n", Store: newStore(), StaleMs: 1000,
		LiveGamesEmpty: func(context.Context) (bool, error) { return true, nil }})
	if err == nil {
		t.Fatal("S below 2P + timeout was accepted")
	}
}
