package game

import "testing"

// A merged real gap longer than T that started after the game was created.
var voiding = Proof{Required: true, Fresh: true, LongRealStartMs: 1_000, CreatedMs: 500}

func allCommands(m *sim) map[string]Command {
	seat := m.s.TurnIdx
	return map[string]Command{
		"move":     m.legalMove("z1"),
		"tick":     CmdTickFlag{},
		"resign":   CmdResign{By: seat},
		"abort":    CmdAbort{By: seat},
		"offer":    CmdOfferDraw{By: seat},
		"accept":   CmdAcceptDraw{By: 1 - seat},
		"decline":  CmdDeclineDraw{By: 1 - seat},
		"propose":  CmdProposeTakeback{By: 1 - seat},
		"tbaccept": CmdAcceptTakeback{By: seat, AtPly: 1},
		"tbdecl":   CmdDeclineTakeback{By: seat},
		"start":    CmdStartClock{},
	}
}

// Every command kind gets the same unrated abort, with or without a proof, and
// it is never UnderProof (a lapsed proof must not turn it into ErrNoProof).
func TestOutageAbortAnswersEveryCommand(t *testing.T) {
	for _, p := range []Proof{voiding, {Required: true, Fresh: false, LongRealStartMs: 1_000, CreatedMs: 500}} {
		m := newSim(t, false)
		m.playTo(4)
		for name, cmd := range allCommands(m) {
			d, err := decideWith(m, cmd, 10, p)
			if err != nil || d.Effect != EffectEnded || len(d.Events) != 2 || d.UnderProof {
				t.Fatalf("%s: err %v decision %+v", name, err, d)
			}
			if d.Events[0].Type != EvAborted || d.Events[0].Aborted.By != SystemActor {
				t.Fatalf("%s: first event %+v", name, d.Events[0])
			}
			g := d.Events[1].GameEnded
			if g == nil || g.Termination != TermAbortOutage || g.ResultVector[0] != ResultDraw || g.ResultVector[1] != ResultDraw {
				t.Fatalf("%s: ending %+v", name, d.Events[1])
			}
			if _, isMove := cmd.(CmdMove); isMove != d.Move.Voided {
				t.Fatalf("%s: Voided = %v", name, d.Move.Voided)
			}
		}
	}
}

// The rule never fires when it should not.
func TestOutageAbortDueConditions(t *testing.T) {
	live := newSim(t, false)
	live.playTo(4)
	cases := []struct {
		name string
		s    State
		p    Proof
		want bool
	}{
		{"fires", live.s, voiding, true},
		{"switch off", live.s, Proof{LongRealStartMs: 1_000, CreatedMs: 500}, false},
		{"no long gap", live.s, Proof{Required: true, CreatedMs: 500}, false},
		{"created inside the gap", live.s, Proof{Required: true, LongRealStartMs: 1_000, CreatedMs: 1_000}, false},
		{"created after the gap started", live.s, Proof{Required: true, LongRealStartMs: 1_000, CreatedMs: 2_000}, false},
		{"v4 id, any gap", live.s, Proof{Required: true, LongRealStartMs: 1, CreatedMs: 0}, true},
	}
	matched := &sim{t: t, o: newFakeOracle(), opts: baseOpts(), s: initialState(), now: 5_000}
	matched.apply(evCreated(false, "blitz-5+3", "startpos"), nil)
	matched.apply(evJoined(0), nil)
	cases = append(cases, struct {
		name string
		s    State
		p    Proof
		want bool
	}{"matched, not yet live", matched.s, voiding, true})
	h := live.s
	seat := uint8(0)
	h.HalfTerminal = &seat
	cases = append(cases, struct {
		name string
		s    State
		p    Proof
		want bool
	}{"half terminal", h, voiding, false})
	e := newSim(t, false)
	e.playTo(4)
	e.do(CmdResign{By: e.s.TurnIdx}, 10)
	cases = append(cases, struct {
		name string
		s    State
		p    Proof
		want bool
	}{"ended", e.s, voiding, false})
	for _, c := range cases {
		if got := outageAbortDue(c.s, c.p); got != c.want {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// A game whose last move was terminal is finished, never voided.
func TestOutageAbortSparesAFinishedGame(t *testing.T) {
	m := newSim(t, false)
	m.playTo(3)
	mate := TermMate
	m.o.allow("mate", "fen-mate", &mate)
	m.apply(evMove(4, m.s.TurnIdx, "mate"), &Verdict{FEN: "fen-mate", Terminal: &mate})
	d, err := decideWith(m, CmdFinishHalfTerminal{}, 10, voiding)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Events) > 0 && d.Events[0].Type == EvAborted {
		t.Fatalf("a finished game was voided: %+v", d.Events)
	}
	if outageAbortDue(m.s, voiding) {
		t.Fatal("rule due on a game whose last move was terminal")
	}
}

// The fold: ABORT_OUTAGE only straight after Aborted{SystemActor}, all draws.
func TestFoldAcceptsAbortOutageOnlyAfterASystemAbort(t *testing.T) {
	draws := []Result{ResultDraw, ResultDraw}
	ended := evEnded(TermAbortOutage, draws)
	fold := func(extra ...Event) error {
		s := initialState()
		var err error
		for _, ev := range append(liveStream(false), extra...) {
			if s, err = Evolve(s, ev, nil, baseOpts()); err != nil {
				return err
			}
		}
		return nil
	}
	if err := fold(evAborted(SystemActor), ended); err != nil {
		t.Fatalf("system abort then ABORT_OUTAGE: %v", err)
	}
	if fold(ended) == nil {
		t.Fatal("ABORT_OUTAGE with no abort folded")
	}
	if fold(evAborted(0), ended) == nil {
		t.Fatal("ABORT_OUTAGE after a player abort folded")
	}
	if fold(evAborted(SystemActor), evSeat(EvDrawOffered, 0), ended) == nil {
		t.Fatal("ABORT_OUTAGE after another event folded")
	}
	if fold(evAborted(SystemActor), evEnded(TermAbortOutage, []Result{ResultWin, ResultLoss})) == nil {
		t.Fatal("a decisive ABORT_OUTAGE folded")
	}
}

// A first-move abort and a client abort still end with plain ABORT.
func TestOtherAbortsStayTermAbort(t *testing.T) {
	m := &sim{t: t, o: newFakeOracle(), opts: baseOpts(), s: initialState(), now: 5_000}
	m.apply(evCreated(false, "blitz-5+3", "startpos"), nil)
	m.apply(evJoined(0), nil)
	d, err := decideWith(m, CmdAbort{By: 0, AbortBeforePly: 2}, 10, Proof{})
	if err != nil || len(d.Events) != 2 || d.Events[1].GameEnded.Termination != TermAbort {
		t.Fatalf("client abort: %v %+v", err, d.Events)
	}
}
