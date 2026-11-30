package game

// outage.go: the outage abort of GS-9 section 8.

// outageAbortDue reports whether a long real gap voids the game: it is Matched
// or Live, not already decided, and a merged real gap longer than T started
// after the game was created. A game created inside the gap is not voided by it.
// A UUIDv4 game has CreatedMs 0 and is voided by any such gap.
func outageAbortDue(s State, p Proof) bool {
	if !p.Required || p.LongRealStartMs <= 0 {
		return false
	}
	if s.Phase != PhaseMatched && s.Phase != PhaseLive {
		return false
	}
	if s.HalfTerminal != nil || s.LastMoveTerminal() != nil {
		return false
	}
	return p.LongRealStartMs > p.CreatedMs
}

// voidDecision ends the game unrated: Aborted{SystemActor} then
// GameEnded{draws, ABORT_OUTAGE}, one batch.
func voidDecision(s State) Decision {
	rv := make([]Result, s.seatCount())
	for i := range rv {
		rv[i] = ResultDraw
	}
	d := Decision{Effect: EffectEnded}
	d.add(Event{Type: EvAborted, Aborted: &Aborted{By: SystemActor}}, nil)
	d.add(Event{Type: EvGameEnded, GameEnded: &GameEnded{ResultVector: rv, Termination: TermAbortOutage}}, nil)
	return d
}
