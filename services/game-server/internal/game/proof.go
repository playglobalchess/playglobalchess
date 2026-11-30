package game

import "errors"

// proof.go: the proof of GS-9 section 6, as the game package sees it. The
// service layer decides whether a proof is fresh; Decide only needs the answer
// and the gaps, so the game package does not import the service package.

// ErrNoProof: the command reads a running clock or sets its baseline, and the
// cluster cannot prove it was serving just now. It is an outcome, not a
// failure: nothing was decided and nothing was written.
var ErrNoProof = errors.New("game: no fresh service proof")

// Proof is what Decide needs from the service record.
type Proof struct {
	// Required is true when the switch is on. With it false Decide behaves
	// exactly as before GS-9: no proof check, no gaps.
	Required bool
	// Fresh is true when the proof holds at the nowMs given to Decide.
	Fresh bool
	// Gaps are the credit set clipped to the switch time (ClipGaps).
	Gaps Gaps
	// LongRealStartMs is the start of the latest merged real gap longer than T
	// (0: none). CreatedMs is the game's creation time (0 for a UUIDv4 game).
	LongRealStartMs int64
	CreatedMs       int64
}

// need returns ErrNoProof when a proof is required and not fresh.
func (p Proof) need() error {
	if p.Required && !p.Fresh {
		return ErrNoProof
	}
	return nil
}

// usesProof reports whether cmd is one of the four commands that read a running
// clock or set its baseline (section 6). Resign, abort, the draw commands,
// propose and decline takeback read no clock and never need a proof.
func usesProof(cmd Command) bool {
	switch cmd.(type) {
	case CmdMove, CmdTickFlag, CmdAcceptTakeback, CmdStartClock:
		return true
	}
	return false
}
