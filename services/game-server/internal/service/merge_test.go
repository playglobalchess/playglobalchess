package service

import (
	"math/rand"
	"testing"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

func g(start, end int64, suspect bool) game.Gap {
	return game.Gap{StartMs: start, EndMs: end, Suspect: suspect}
}

const tMs = 120000

func TestAbuttingRealGapsAddUp(t *testing.T) {
	// 90 s then 90 s that abuts: 180 s merged, longer than T.
	var long int64
	_, long = summarize([]game.Gap{g(1000, 91000, false), g(91000, 181000, false)}, tMs)
	if long != 1000 {
		t.Fatalf("abutting real gaps: LongRealStartMs = %d, want 1000", long)
	}
	// A gap of serving time between them separates them.
	_, long = summarize([]game.Gap{g(1000, 91000, false), g(91001, 181000, false)}, tMs)
	if long != 0 {
		t.Fatalf("separated gaps: LongRealStartMs = %d, want 0", long)
	}
}

func TestSuspectGapNeverJoinsTheAbortSet(t *testing.T) {
	// A one-hour forward step next to a 1 s real gap aborts nothing, and the
	// whole span is still credited.
	credit, long := summarize([]game.Gap{g(0, 3600000, true), g(3600000, 3601000, false)}, tMs)
	if long != 0 {
		t.Fatalf("LongRealStartMs = %d, want 0", long)
	}
	if len(credit) != 1 || credit[0].StartMs != 0 || credit[0].EndMs != 3601000 || credit[0].Suspect {
		t.Fatalf("credit = %+v, want one real merged interval [0, 3601000)", credit)
	}
	_, long = summarize([]game.Gap{g(0, 3600000, true)}, tMs)
	if long != 0 {
		t.Fatalf("a lone suspect gap over T: LongRealStartMs = %d", long)
	}
}

func TestLongRealStartPicksTheLatestLongInterval(t *testing.T) {
	_, long := summarize([]game.Gap{g(0, 200000, false), g(500000, 510000, false), g(900000, 1100000, false)}, tMs)
	if long != 900000 {
		t.Fatalf("LongRealStartMs = %d, want 900000", long)
	}
}

// LongRealStartMs equals a brute-force computation on a millisecond bitmap.
func TestLongRealStartMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	const limit = 30
	for iter := 0; iter < 3000; iter++ {
		var gaps []game.Gap
		for i := rng.Intn(6); i > 0; i-- {
			s := int64(rng.Intn(120))
			gaps = append(gaps, g(s, s+1+int64(rng.Intn(25)), rng.Intn(3) == 0))
		}
		_, got := summarize(gaps, limit)

		var real [200]bool
		for _, x := range gaps {
			if !x.Suspect {
				for m := x.StartMs; m < x.EndMs; m++ {
					real[m] = true
				}
			}
		}
		var want int64
		for m := 0; m < len(real); {
			if !real[m] {
				m++
				continue
			}
			e := m
			for e < len(real) && real[e] {
				e++
			}
			if int64(e-m) > limit {
				want = int64(m)
			}
			m = e
		}
		if got != want {
			t.Fatalf("iteration %d: gaps %+v: got %d, want %d", iter, gaps, got, want)
		}
	}
}
