package game

import (
	"context"
	"errors"
	"testing"
)

var (
	lapsed = Proof{Required: true, Fresh: false}
	fresh  = Proof{Required: true, Fresh: true}
)

func decideWith(m *sim, cmd Command, adv uint64, p Proof) (Decision, error) {
	m.t.Helper()
	return Decide(context.Background(), m.s, cmd, m.now+adv, m.opts, m.o, p)
}

func (m *sim) legalMove(uci string) CmdMove {
	if _, ok := m.o.legal[uci]; !ok {
		m.o.allow(uci, "fen-"+uci, nil)
	}
	return CmdMove{Seat: m.s.TurnIdx, PlyExpected: m.s.Ply + 1, UCI: uci}
}

// The four commands that read a running clock or set its baseline return
// ErrNoProof and nothing else when the proof has lapsed.
func TestFourCommandsNeedAProof(t *testing.T) {
	m := newSim(t, false)
	m.playTo(4)
	check := func(t *testing.T, name string, m *sim, cmd Command) {
		t.Helper()
		d, err := decideWith(m, cmd, 1_000, lapsed)
		if !errors.Is(err, ErrNoProof) || len(d.Events) != 0 || d.UnderProof {
			t.Fatalf("%s: err %v decision %+v, want ErrNoProof and nothing else", name, err, d)
		}
		if _, err := decideWith(m, cmd, 1_000, fresh); errors.Is(err, ErrNoProof) {
			t.Fatalf("%s: a fresh proof still gave ErrNoProof", name)
		}
	}
	check(t, "move", m, m.legalMove("x1"))
	check(t, "tick", m, CmdTickFlag{})

	tb := newSim(t, false)
	tb.playTo(4)
	tb.do(CmdProposeTakeback{By: 1 - tb.s.TurnIdx}, 10)
	check(t, "accept takeback", tb, CmdAcceptTakeback{By: tb.s.TurnIdx, AtPly: tb.s.PendingTakeback.AtPly})

	unstarted := &sim{t: t, o: newFakeOracle(), opts: baseOpts(), s: initialState(), now: 5_000}
	for _, ev := range liveStream(false) {
		unstarted.apply(ev, nil)
	}
	check(t, "start clock", unstarted, CmdStartClock{})
}

// Every clock-free row answers with no proof, so no cheap reject is a busy
// reply and a resign is never refused for lack of proof.
func TestClockFreeRowsNeedNoProof(t *testing.T) {
	m := newSim(t, false)
	m.playTo(4)
	reack := CmdMove{Seat: m.s.History[2].Seat, PlyExpected: 3, UCI: m.s.History[2].UCI}
	for name, cmd := range map[string]Command{
		"re-ack of a landed move": reack,
		"stale ply":               CmdMove{Seat: m.s.TurnIdx, PlyExpected: 99, UCI: "x"},
		"not your turn":           CmdMove{Seat: 1 - m.s.TurnIdx, PlyExpected: m.s.Ply + 1, UCI: "x"},
		"resign":                  CmdResign{By: m.s.TurnIdx},
		"offer draw":              CmdOfferDraw{By: m.s.TurnIdx},
		"propose takeback":        CmdProposeTakeback{By: 1 - m.s.TurnIdx},
		"decline takeback":        CmdDeclineTakeback{By: m.s.TurnIdx, AtPly: 1},
		"accept with no request":  CmdAcceptTakeback{By: m.s.TurnIdx, AtPly: 1},
		"finish half-terminal":    CmdFinishHalfTerminal{},
	} {
		if _, err := decideWith(m, cmd, 1_000, lapsed); errors.Is(err, ErrNoProof) {
			t.Fatalf("%s needed a proof", name)
		}
	}
	// A tick on an ended game and a start on a started game read no clock.
	if _, err := decideWith(m, CmdStartClock{}, 1_000, lapsed); err != nil {
		t.Fatalf("start clock on a started game: %v", err)
	}
	m.do(CmdResign{By: m.s.TurnIdx}, 10)
	if _, err := decideWith(m, CmdTickFlag{}, 1_000, lapsed); err != nil {
		t.Fatalf("tick on an ended game: %v", err)
	}
	if d, err := decideWith(m, reack, 1_000, lapsed); err != nil || !d.Move.Reacked {
		t.Fatalf("re-ack on an ended game: %v %+v", err, d.Move)
	}
}

func TestUnderProofIsSetOnlyForAWriteMadeUnderARequiredProof(t *testing.T) {
	m := newSim(t, false)
	m.playTo(4)
	d, err := decideWith(m, m.legalMove("y1"), 1_000, fresh)
	if err != nil || len(d.Events) == 0 || !d.UnderProof {
		t.Fatalf("a move under a proof: err %v UnderProof %v", err, d.UnderProof)
	}
	d, _ = decideWith(m, m.legalMove("y1"), 1_000, Proof{})
	if len(d.Events) == 0 || d.UnderProof {
		t.Fatalf("with the switch off UnderProof = %v", d.UnderProof)
	}
	d, _ = decideWith(m, CmdResign{By: m.s.TurnIdx}, 10, fresh)
	if len(d.Events) == 0 || d.UnderProof {
		t.Fatalf("a resign reads no clock: UnderProof = %v", d.UnderProof)
	}
}

// The gaps reach the three clock reads in Decide.
func TestDecideChargesAndFlagsOutsideGaps(t *testing.T) {
	// A move is charged only for time outside gaps.
	m := newSim(t, false)
	m.playTo(4)
	l := int64(m.s.LastChangeTS)
	g := Gaps{gp(l+1_000, l+31_000)}
	d, err := decideWith(m, m.legalMove("z1"), 40_000, Proof{Required: true, Fresh: true, Gaps: g})
	if err != nil || !d.Move.Accepted {
		t.Fatalf("move: %v %+v", err, d.Move)
	}
	plain, _ := decideWith(m, m.legalMove("z1"), 40_000, Proof{})
	if d.Move.ClockAfterMs-plain.Move.ClockAfterMs != 30_000 {
		t.Fatalf("clock after: %d with the gap, %d without: want 30000 ms back", d.Move.ClockAfterMs, plain.Move.ClockAfterMs)
	}

	// A tick whose wall time is past the flag deadline does not flag when a gap
	// covers the difference, and does when it does not.
	f := newSim(t, false)
	f.playTo(5)
	base, _ := NextTickMs(f.s, f.opts, nil)
	fl := int64(f.s.LastChangeTS)
	gap := Gaps{gp(fl+1_000, fl+61_000)}
	at := base - f.now + 1 // one ms past the no-gap deadline
	if d, err := decideWith(f, CmdTickFlag{}, at, Proof{}); err != nil || d.Effect != EffectEnded {
		t.Fatalf("no gaps: tick past the deadline: %v %+v", err, d)
	}
	if d, err := decideWith(f, CmdTickFlag{}, at, Proof{Required: true, Fresh: true, Gaps: gap}); err != nil || len(d.Events) != 0 {
		t.Fatalf("with a gap over 60 s the tick flagged: %v %+v", err, d)
	}
	if d, err := decideWith(f, CmdTickFlag{}, at+60_000, Proof{Required: true, Fresh: true, Gaps: gap}); err != nil || d.Effect != EffectEnded {
		t.Fatalf("a tick 60 s later flagged no one: %v %+v", err, d)
	}
}

// The first-move timeout also ignores time inside gaps.
func TestFirstMoveTimeoutIgnoresGaps(t *testing.T) {
	m := newSim(t, false)
	base, ok := NextTickMs(m.s, m.opts, nil)
	if !ok {
		t.Fatal("no first-move deadline")
	}
	l := int64(m.s.LastChangeTS)
	gap := Gaps{gp(l+1_000, l+21_000)}
	at := base - m.now // the no-gap deadline
	if d, err := decideWith(m, CmdTickFlag{}, at, Proof{}); err != nil || d.Effect != EffectEnded {
		t.Fatalf("no gaps: %v %+v", err, d)
	}
	if d, err := decideWith(m, CmdTickFlag{}, at, Proof{Required: true, Fresh: true, Gaps: gap}); err != nil || len(d.Events) != 0 {
		t.Fatalf("a 20 s gap inside the wait did not push the first-move timeout: %v %+v", err, d)
	}
	if d, err := decideWith(m, CmdTickFlag{}, at+20_000, Proof{Required: true, Fresh: true, Gaps: gap}); err != nil || d.Effect != EffectEnded {
		t.Fatalf("20 s later it did not time out: %v %+v", err, d)
	}
}
