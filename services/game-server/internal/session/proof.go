package session

import (
	"context"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
)

// proof.go: the session's side of the GS-9 proof (spec section 6).

// proofSnapshot returns the service snapshot, or nil when the switch is off.
func (s *Session) proofSnapshot() *service.Snapshot {
	if s.svc == nil {
		return nil
	}
	return s.svc.Snapshot()
}

// gapsFor returns the snapshot's credit set clipped to the switch time. The
// last result is cached by snapshot pointer, since a snapshot is immutable.
func (s *Session) gapsFor(snap *service.Snapshot) game.Gaps {
	if snap != s.lastSnap {
		s.lastSnap, s.lastGaps = snap, game.ClipGaps(snap.Gaps, snap.EnabledAtMs)
	}
	return s.lastGaps
}

// proofAt builds the Proof Decide reads. With the switch off (no service, or the
// lease's enabled_at_ms is 0) it is the zero Proof: Decide behaves as before GS-9.
func (s *Session) proofAt(snap *service.Snapshot, nowMs uint64) game.Proof {
	if !snap.Required() {
		return game.Proof{}
	}
	return game.Proof{
		Required: true,
		Fresh:    snap.Fresh(int64(nowMs), s.svc.StaleMs()),
		Gaps:     s.gapsFor(snap),

		LongRealStartMs: longStartFor(snap),
		CreatedMs:       s.createdMs,
	}
}

// proofHolds is the re-check immediately before a write: a fresh snapshot and a
// fresh clock read. It narrows the window in which a pause between Decide and
// the append can land a stale decision to the latency of the append itself; it
// cannot close it (spec section 1).
func (s *Session) proofHolds() bool {
	snap := s.proofSnapshot()
	if !snap.Required() {
		return true
	}
	return snap.Fresh(s.now().UnixMilli(), s.svc.StaleMs())
}

// CreatedMs is the game's creation time (0 for a UUIDv4 game).
func (s *Session) CreatedMs() int64 { return s.createdMs }

// EnsureClockStarted runs CmdStartClock and is a no-op for a started game. A
// session built while the proof was lapsed has no clock and so no tick deadline;
// the ticker calls this on every wake from Restored() (spec section 6). It
// returns game.ErrNoProof while the proof is still lapsed.
func (s *Session) EnsureClockStarted(ctx context.Context) error {
	_, _, err := s.run(ctx, game.CmdStartClock{})
	return err
}

// tickGaps is the gaps the flag deadline is shifted by (empty with the switch
// off). A gap committed after this was published only pushes the deadline later,
// so a timer that fires early finds nothing to do and the session republishes.
func (s *Session) tickGaps() game.Gaps {
	if snap := s.proofSnapshot(); snap.Required() {
		return s.gapsFor(snap)
	}
	return nil
}

// longStartFor is the snapshot's long-gap start with history cut off: a gap
// that began before the switch was turned on does nothing (spec section 10), so
// it never voids a game. A gap straddling enabled_at_ms is also ignored, which
// errs toward not aborting: its clipped length may be under T.
func longStartFor(snap *service.Snapshot) int64 {
	if snap.LongRealStartMs < snap.EnabledAtMs {
		return 0
	}
	return snap.LongRealStartMs
}
