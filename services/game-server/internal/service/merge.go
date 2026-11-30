package service

import (
	"sort"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// merge.go: the two interval sets of GS-9 section 8. The credit set holds every
// gap, merged where intervals overlap or abut (end == start). The abort set
// holds the real gaps only, merged the same way. A suspect gap never joins the
// abort set, so a one-hour forward clock step next to a 1 s real gap aborts
// nothing.

// summarize returns the credit set (sorted, merged; a merged interval is suspect
// only if every member was) and LongRealStartMs: the start of the latest merged
// real interval longer than tMs, or 0 when there is none.
func summarize(gaps []game.Gap, tMs int64) (credit []game.Gap, longRealStart int64) {
	sorted := make([]game.Gap, len(gaps))
	copy(sorted, gaps)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].StartMs < sorted[j].StartMs })

	for _, g := range sorted {
		if n := len(credit); n > 0 && g.StartMs <= credit[n-1].EndMs {
			last := &credit[n-1]
			if g.EndMs > last.EndMs {
				last.EndMs = g.EndMs
			}
			last.Suspect = last.Suspect && g.Suspect
			continue
		}
		credit = append(credit, game.Gap{StartMs: g.StartMs, EndMs: g.EndMs, Suspect: g.Suspect})
	}

	var cur *game.Gap
	var abort []game.Gap
	for _, g := range sorted {
		if g.Suspect {
			continue
		}
		if cur != nil && g.StartMs <= cur.EndMs {
			if g.EndMs > cur.EndMs {
				cur.EndMs = g.EndMs
			}
			continue
		}
		abort = append(abort, game.Gap{StartMs: g.StartMs, EndMs: g.EndMs})
		cur = &abort[len(abort)-1]
	}
	for i := len(abort) - 1; i >= 0; i-- {
		if abort[i].EndMs-abort[i].StartMs > tMs {
			return credit, abort[i].StartMs
		}
	}
	return credit, 0
}
