package transport

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
)

// liveGames is N, the number of games whose ticker is running.
func (s *Server) liveGames() int {
	s.tickerMu.Lock()
	defer s.tickerMu.Unlock()
	return len(s.tickers)
}

// wakeWindow is min(30 s, max(1 s, N / R)).
func (s *Server) wakeWindow() time.Duration {
	r := s.abortRate
	if r <= 0 {
		r = defaultAbortRate
	}
	w := time.Duration(float64(s.liveGames()) / r * float64(time.Second))
	if w < wakeWindowMin {
		w = wakeWindowMin
	}
	if w > wakeWindowMax {
		w = wakeWindowMax
	}
	return w
}

// wakeDelay waits a random delay in the wake window. It returns false when the
// server shuts down or the session closes first. noWakeJitter (tests) skips it.
func (s *Server) wakeDelay(closed <-chan struct{}) bool {
	if s.noWakeJitter {
		return true
	}
	d := time.Duration(rand.Int64N(int64(s.wakeWindow())))
	if s.wakeDelayFn != nil {
		d = s.wakeDelayFn(s.wakeWindow())
	}
	return sleepOrDone(s.reg.rootCtx, closed, d)
}

// longGapRecorded reports whether the switch is on and the snapshot holds a
// long real gap at or after enabled_at_ms: the only time a sweep can write
// outage aborts.
func (s *Server) longGapRecorded() bool {
	src := s.reg.service
	if src == nil {
		return false
	}
	snap := src.Snapshot()
	return snap.Required() && longGapAfterSwitch(snap)
}

func longGapAfterSwitch(snap *service.Snapshot) bool {
	return snap.LongRealStartMs > 0 && snap.LongRealStartMs >= snap.EnabledAtMs
}

// sweepToken paces one sweep abort write. It returns false when interrupted.
func (s *Server) sweepToken(ctx context.Context, closed <-chan struct{}) bool {
	if !s.longGapRecorded() {
		return true
	}
	s.bucketOnce.Do(func() { s.bucket = newAbortBucket(s.abortRate, s.reg.clockNow) })
	return s.bucket.wait(ctx, closed)
}
