package transport

import (
	"context"
	"sync"
	"time"
)

// wake.go: the bounded wake and the abort token bucket of GS-9 section 6.
// A restoration wakes every live game's ticker at once. Each wake first waits a
// random delay in a window that grows with the live-game count, and the sweep
// sources of outage aborts (the ticker's wake and adoption) take a slot from
// one bucket. An abort a player's own command triggers is not limited.

const (
	// defaultAbortRate is R, sweep abort writes per second (a G-E tuning value).
	defaultAbortRate = 200
	wakeWindowMin    = time.Second
	wakeWindowMax    = 30 * time.Second
)

// abortBucket hands out evenly spaced slots at rate per second, so a burst of
// callers is spread out and never dropped.
type abortBucket struct {
	mu   sync.Mutex
	next time.Time
	rate float64
	now  func() time.Time
}

func newAbortBucket(rate float64, now func() time.Time) *abortBucket {
	if rate <= 0 {
		rate = defaultAbortRate
	}
	return &abortBucket{rate: rate, now: now}
}

// reserve takes the next slot and returns how long to wait for it.
func (b *abortBucket) reserve() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if b.next.Before(now) {
		b.next = now
	}
	slot := b.next
	b.next = b.next.Add(time.Duration(float64(time.Second) / b.rate))
	return slot.Sub(now)
}

// wait takes a slot and sleeps until it. It returns false if ctx or closed ends
// first; the slot is not given back, which costs nothing for a caller that is
// shutting down or whose session is gone.
func (b *abortBucket) wait(ctx context.Context, closed <-chan struct{}) bool {
	return sleepOrDone(ctx, closed, b.reserve())
}

// sleepOrDone sleeps d and reports true, or reports false when ctx or closed
// (nil never fires) ends first.
func sleepOrDone(ctx context.Context, closed <-chan struct{}, d time.Duration) bool {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return false
		case <-closed:
			return false
		default:
			return true
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-closed:
		return false
	case <-t.C:
		return true
	}
}
