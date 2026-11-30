package game

import (
	"math/rand"
	"testing"
)

func gp(start, end int64) Gap { return Gap{StartMs: start, EndMs: end} }

// randomGaps returns sorted, non-overlapping gaps with room between them.
func randomGaps(rng *rand.Rand, max int64) Gaps {
	var out Gaps
	var at int64 = int64(rng.Intn(10))
	for at < max {
		start := at + int64(rng.Intn(15))
		end := start + 1 + int64(rng.Intn(20))
		out = append(out, gp(start, end))
		at = end + int64(rng.Intn(10)) // may abut: end == next start
	}
	return out
}

// Overlap equals a millisecond-bitmap count.
func TestOverlapMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for i := 0; i < 3000; i++ {
		g := randomGaps(rng, 150)
		a := uint64(rng.Intn(160))
		b := a + uint64(rng.Intn(80))
		var want int64
		for x := a; x < b; x++ {
			for _, k := range g {
				if x >= uint64(k.StartMs) && x < uint64(k.EndMs) {
					want++
					break
				}
			}
		}
		if got := g.Overlap(a, b); got != want {
			t.Fatalf("gaps %+v [%d,%d]: Overlap = %d, want %d", g, a, b, got, want)
		}
	}
	if (Gaps)(nil).Overlap(0, 100) != 0 {
		t.Fatal("an empty Gaps overlaps something")
	}
}

func TestClipGapsClipsToTheSwitchAndDropsWhatIsEmpty(t *testing.T) {
	credit := []Gap{gp(100, 200), gp(300, 400), gp(500, 600)}
	if got := ClipGaps(credit, 0); len(got) != 0 {
		t.Fatalf("switch off: %+v", got)
	}
	got := ClipGaps(credit, 350)
	if len(got) != 2 || got[0].StartMs != 350 || got[0].EndMs != 400 || got[1].StartMs != 500 {
		t.Fatalf("clipped at 350 = %+v", got)
	}
	if got := ClipGaps(credit, 600); len(got) != 0 {
		t.Fatalf("switch after every gap: %+v", got)
	}
	if credit[1].StartMs != 300 {
		t.Fatal("ClipGaps changed its input")
	}
}

func clockedState(l uint64) State { return State{ClockStartedSet: true, LastChangeTS: l} }

func TestElapsedMsSubtractsGapsAndNeverGoesNegative(t *testing.T) {
	s := clockedState(1000)
	g := Gaps{gp(1100, 1300)}
	if e := s.ElapsedMs(1050, g); e != 50 {
		t.Fatalf("before the gap: %d", e)
	}
	if e := s.ElapsedMs(1200, g); e != 100 { // 200 elapsed less 100 inside the gap
		t.Fatalf("inside the gap: %d", e)
	}
	if e := s.ElapsedMs(1500, g); e != 300 {
		t.Fatalf("after the gap: %d", e)
	}
	// A gap that began before the last change counts only from the last change.
	if e := s.ElapsedMs(1400, Gaps{gp(500, 1200)}); e != 200 {
		t.Fatalf("a gap straddling the last change: %d", e)
	}
	if e := s.ElapsedMs(1400, Gaps{gp(0, 5000)}); e != 0 {
		t.Fatalf("all of the time was a gap: %d", e)
	}
	if e := s.ElapsedMs(1500, nil); e != 500 {
		t.Fatalf("no gaps: %d", e)
	}
	if e := (State{}).ElapsedMs(9999, g); e != 0 {
		t.Fatalf("a clock that has not started: %d", e)
	}
}

// The deadline of GS-9 section 5 equals the first instant at which ElapsedMs
// exceeds the limit, found by scanning every millisecond.
func TestShiftedDeadlineIsTheFirstInstantElapsedExceedsTheLimit(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	for i := 0; i < 4000; i++ {
		l := uint64(rng.Intn(60))
		limit := int64(rng.Intn(60))
		g := randomGaps(rng, 250)
		s := clockedState(l)
		want := l
		for want < 2000 && s.ElapsedMs(want, g) <= limit {
			want++
		}
		if got := g.shiftDeadline(l, l+uint64(limit)+1); got != want {
			t.Fatalf("l=%d limit=%d gaps %+v: deadline %d, scan says %d", l, limit, g, got, want)
		}
	}
}

// A gap that starts exactly at the deadline does not move it.
func TestAGapStartingAtTheDeadlineDoesNotMoveIt(t *testing.T) {
	g := Gaps{gp(1011, 1100)}
	if got := g.shiftDeadline(1000, 1011); got != 1011 {
		t.Fatalf("deadline = %d, want 1011", got)
	}
	s := clockedState(1000)
	if s.ElapsedMs(1011, g) != 11 {
		t.Fatalf("elapsed at the deadline = %d", s.ElapsedMs(1011, g))
	}
}

func TestNextTickMsUsesTheGapsForBothDeadlines(t *testing.T) {
	check := func(t *testing.T, m *sim, limitOf func() int64) {
		t.Helper()
		base, ok := NextTickMs(m.s, m.opts, nil)
		if !ok {
			t.Fatal("no deadline")
		}
		l := m.s.LastChangeTS
		g := Gaps{gp(int64(l)+5_000, int64(l)+9_000), gp(int64(l)+9_000, int64(l)+12_000)}
		at, ok := NextTickMs(m.s, m.opts, g)
		if !ok || at != base+7_000 {
			t.Fatalf("deadline = %d, want %d: two abutting gaps of 4 s and 3 s inside the wait", at, base+7_000)
		}
		if e := m.s.ElapsedMs(at-1, g); e > limitOf() {
			t.Fatalf("flagged 1 ms early: elapsed %d", e)
		}
		if e := m.s.ElapsedMs(at, g); e <= limitOf() {
			t.Fatalf("not flagged at the deadline: elapsed %d", e)
		}
	}
	t.Run("first-move timeout", func(t *testing.T) {
		m := newSim(t, false)
		check(t, m, func() int64 { return m.opts.firstMoveTimeoutMs() })
	})
	t.Run("flag", func(t *testing.T) {
		m := newSim(t, false)
		m.playTo(5)
		check(t, m, func() int64 {
			return m.s.Clock.RemainingMs[m.s.RunningSeat()] + m.opts.TimeControl.PerMoveMs
		})
	})
}

func TestClocksAtChargesOnlyTimeOutsideGaps(t *testing.T) {
	m := newSim(t, false)
	m.playTo(4)
	tc := m.opts.TimeControl
	l := int64(m.s.LastChangeTS)
	g := Gaps{gp(l+2_000, l+8_000)}
	plain := m.s.ClocksAt(m.s.LastChangeTS+10_000, tc, nil)
	gapped := m.s.ClocksAt(m.s.LastChangeTS+10_000, tc, g)
	seat := m.s.RunningSeat()
	if gapped[seat]-plain[seat] != 6_000 {
		t.Fatalf("the running seat got back %d ms, want 6000", gapped[seat]-plain[seat])
	}
	other := 1 - seat
	if gapped[other] != plain[other] {
		t.Fatal("the idle seat's clock changed")
	}
}
