package game

import "sort"

// gaps.go: the clock projection's view of the service record (GS-9 section 5).
// A Gaps value is the credit set of the service record: sorted, merged
// (non-overlapping) half-open intervals [StartMs, EndMs), already clipped to the
// switch time. With the switch off, Gaps is empty, and every clock function
// returns exactly what it returned before GS-9.

// Gaps is a sorted list of non-overlapping gaps. The zero value is empty.
type Gaps []Gap

// ClipGaps builds the Gaps the clock functions read from the service record's
// merged credit set. A gap is clipped to start no earlier than enabledAtMs, so
// turning the switch on never credits a game for history; an empty result is
// dropped. enabledAtMs <= 0 means the switch is off: the result is empty. The
// input must be sorted and merged (service.summarize does both).
func ClipGaps(credit []Gap, enabledAtMs int64) Gaps {
	if enabledAtMs <= 0 {
		return nil
	}
	var out Gaps
	for _, g := range credit {
		if g.StartMs < enabledAtMs {
			g.StartMs = enabledAtMs
		}
		if g.EndMs > g.StartMs {
			out = append(out, g)
		}
	}
	return out
}

// Overlap is the length in ms of the union of the gaps inside [a, b]. It uses
// binary search, so a long gap list stays off the hot path.
func (g Gaps) Overlap(a, b uint64) int64 {
	if len(g) == 0 || b <= a {
		return 0
	}
	// The first gap that ends after a.
	i := sort.Search(len(g), func(i int) bool { return uint64(g[i].EndMs) > a })
	var sum int64
	for ; i < len(g) && uint64(g[i].StartMs) < b; i++ {
		lo, hi := uint64(g[i].StartMs), uint64(g[i].EndMs)
		if lo < a {
			lo = a
		}
		if hi > b {
			hi = b
		}
		if hi > lo {
			sum += int64(hi - lo)
		}
	}
	return sum
}

// shiftDeadline moves a deadline d (the first instant at which elapsed time
// since l exceeds a limit, ignoring gaps) later by every gap that lies before
// it. It walks the gaps in order of start, clips each to [max(start, l), end),
// skips an empty clip, and for each one that starts before d sets
// d = d + clipped length. A gap that starts exactly at d does not move it:
// ElapsedMs at d overlaps that gap by 0 ms and flags at d. One pass. d grows as
// the walk goes on, so a gap wholly between l and d, a gap that starts before l,
// and adjacent gaps are all covered.
func (g Gaps) shiftDeadline(l, d uint64) uint64 {
	for _, gap := range g {
		lo, hi := uint64(gap.StartMs), uint64(gap.EndMs)
		if lo < l {
			lo = l
		}
		if hi <= lo {
			continue
		}
		if lo < d {
			d += hi - lo
		}
	}
	return d
}
