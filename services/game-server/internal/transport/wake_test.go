package transport

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
)

func fixedNow() time.Time { return time.UnixMilli(1_728_000_000_000) }

// The bucket spaces slots 1/R apart and never drops a caller.
func TestTheAbortBucketSpacesSlots(t *testing.T) {
	b := newAbortBucket(100, fixedNow) // 10 ms apart
	for i := 0; i < 5; i++ {
		if got, want := b.reserve(), time.Duration(i)*10*time.Millisecond; got != want {
			t.Fatalf("slot %d waits %v, want %v", i, got, want)
		}
	}
	later := &abortBucket{rate: 100, now: func() time.Time { return fixedNow().Add(time.Hour) }, next: fixedNow()}
	if got := later.reserve(); got != 0 {
		t.Fatalf("an idle bucket made a caller wait %v", got)
	}
}

// min(30 s, max(1 s, N / R)).
func TestTheWakeWindowFollowsTheGameCount(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.srv.abortRate = 100
	set := func(n int) {
		h.srv.tickerMu.Lock()
		h.srv.tickers = map[string]struct{}{}
		for i := 0; i < n; i++ {
			h.srv.tickers[string(rune('a'+i%26))+time.Duration(i).String()] = struct{}{}
		}
		h.srv.tickerMu.Unlock()
	}
	for _, c := range []struct {
		n    int
		want time.Duration
	}{{0, time.Second}, {50, time.Second}, {1_000, 10 * time.Second}, {10_000, 30 * time.Second}, {1_000_000, 30 * time.Second}} {
		set(c.n)
		if got := h.srv.wakeWindow(); got != c.want {
			t.Fatalf("N=%d: window %v, want %v", c.n, got, c.want)
		}
	}
}

// The delay never outlives shutdown or the session, and is skipped when off.
func TestTheWakeDelayIsInterruptible(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.srv.noWakeJitter = false
	h.srv.abortRate = 0.001 // a huge window, capped at 30 s
	h.srv.tickerMu.Lock()
	h.srv.tickers = map[string]struct{}{"g": {}}
	h.srv.tickerMu.Unlock()
	closed := make(chan struct{})
	close(closed)
	start := time.Now()
	if h.srv.wakeDelay(closed) {
		t.Fatal("a closed session still waited out its delay")
	}
	if time.Since(start) > time.Second {
		t.Fatal("the interrupted delay took a second or more")
	}
	h.srv.noWakeJitter = true
	if !h.srv.wakeDelay(nil) {
		t.Fatal("jitter off must not wait")
	}
}

// A sweep takes a slot only when a long gap is recorded.
func TestSweepTokensArePacedOnlyWithALongGap(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	svc := h.withProof(true)
	h.srv.abortRate = 20 // 50 ms apart
	ctx := context.Background()
	start := time.Now()
	for i := 0; i < 4; i++ {
		if !h.srv.sweepToken(ctx, nil) {
			t.Fatal("interrupted")
		}
	}
	if time.Since(start) > 40*time.Millisecond {
		t.Fatal("sweeps with no long gap were paced")
	}
	svc.setLong(h.srv.reg.clockNow().UnixMilli() + 10)
	start = time.Now()
	for i := 0; i < 4; i++ {
		if !h.srv.sweepToken(ctx, nil) {
			t.Fatal("interrupted")
		}
	}
	if took := time.Since(start); took < 140*time.Millisecond {
		t.Fatalf("4 paced sweeps took %v, want at least 3 x 50 ms", took)
	}
	// A gap before the switch does nothing.
	if longGapAfterSwitch(&service.Snapshot{LongRealStartMs: 5, EnabledAtMs: 10}) {
		t.Fatal("a gap before enabled_at_ms counts as recorded")
	}
	if !longGapAfterSwitch(&service.Snapshot{LongRealStartMs: 10, EnabledAtMs: 10}) {
		t.Fatal("a gap at enabled_at_ms must count")
	}
}

// With jitter on, a restoration still ends a voided game within the window.
func TestARestorationWakeIsDelayedButStillEndsTheGame(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.useRealClock()
	h.srv.noWakeJitter = false
	h.srv.flagInterval = time.Hour
	svc := h.withProof(true)
	ctx := context.Background()
	ca, cb, gameID, seatA, seatB := pair(t, h, ctx, "alice", "bob")
	white, black := whiteBlack(ca, cb, seatA, seatB)
	moveAndAwaitBoth(t, white, black, gameID, 1, "e2e4")
	time.Sleep(20 * time.Millisecond)
	svc.setLong(h.srv.reg.clockNow().UnixMilli())
	start := time.Now()
	svc.restore()
	wantVoidedAndDropped(t, h, gameID)
	if took := time.Since(start); took > wakeWindowMin+time.Second {
		t.Fatalf("the voided game ended %v after the restoration, past the 1 s window", took)
	}
	_ = codec.SMGameEnd
}

// Adoption takes a slot before it builds a session when a long gap is recorded:
// with the bucket booked far ahead, a game is not started within the window.
func TestAdoptionWaitsForASweepSlot(t *testing.T) {
	h, _ := indexedHarness(t)
	_, _, gameID := pairTiny(t, h)
	srv := restartedNode(t, h, time.Minute)
	svc := newFakeProof(srv.reg.clockNow, true)
	svc.setLong(srv.reg.clockNow().UnixMilli())
	srv.SetService(svc)
	srv.abortRate = 1
	srv.bucketOnce.Do(func() { srv.bucket = newAbortBucket(1, srv.reg.clockNow) })
	for i := 0; i < 1000; i++ {
		srv.bucket.reserve() // booked about 1000 s ahead
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	adopted, _, _, _ := srv.AdoptLive(ctx, 4)
	if adopted != 0 || running(srv, gameID) {
		t.Fatalf("adopted=%d running=%v: adoption did not wait for its slot", adopted, running(srv, gameID))
	}
}

// The wake waits its delay: the game is not ended before it.
func TestTheRestorationWakeWaitsItsDelay(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.useRealClock()
	h.srv.noWakeJitter = false
	h.srv.wakeDelayFn = func(time.Duration) time.Duration { return 600 * time.Millisecond }
	h.srv.flagInterval = time.Hour
	svc := h.withProof(true)
	ctx := context.Background()
	ca, cb, gameID, seatA, seatB := pair(t, h, ctx, "alice", "bob")
	white, black := whiteBlack(ca, cb, seatA, seatB)
	moveAndAwaitBoth(t, white, black, gameID, 1, "e2e4")
	time.Sleep(20 * time.Millisecond)
	svc.setLong(h.srv.reg.clockNow().UnixMilli())
	svc.restore()
	time.Sleep(300 * time.Millisecond)
	if _, ok := h.srv.reg.Get(gameID); !ok {
		t.Fatal("the game ended before the wake delay")
	}
	wantVoidedAndDropped(t, h, gameID)
}

// The ticker's sweep takes a slot: with the bucket booked far ahead the voided
// game is not ended within the window.
func TestTheRestorationSweepWaitsForASlot(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.useRealClock()
	h.srv.flagInterval = time.Hour
	svc := h.withProof(true)
	h.srv.abortRate = 1
	h.srv.bucketOnce.Do(func() { h.srv.bucket = newAbortBucket(1, h.srv.reg.clockNow) })
	for i := 0; i < 1000; i++ {
		h.srv.bucket.reserve()
	}
	ctx := context.Background()
	ca, cb, gameID, seatA, seatB := pair(t, h, ctx, "alice", "bob")
	white, black := whiteBlack(ca, cb, seatA, seatB)
	moveAndAwaitBoth(t, white, black, gameID, 1, "e2e4")
	time.Sleep(20 * time.Millisecond)
	svc.setLong(h.srv.reg.clockNow().UnixMilli())
	svc.restore()
	time.Sleep(500 * time.Millisecond)
	if _, ok := h.srv.reg.Get(gameID); !ok {
		t.Fatal("the sweep ended the game without waiting for its slot")
	}
}
