package transport

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// GS-8 §4.6, "Killed at ply 0 or 1": adoption arms no join timer, and the
// first-move timeout ends the game with nobody connected (an abort by the
// system, not by a seat).
func TestAdoptedGameBelowTwoPliesAbortsOnTheFirstMoveTimeout(t *testing.T) {
	for _, plies := range []int{0, 1} {
		t.Run(map[int]string{0: "ply0", 1: "ply1"}[plies], func(t *testing.T) {
			h, st := indexedHarness(t)
			ctx := context.Background()
			ca, cb, gameID, seatA, seatB := pair(t, h, ctx, "alice", "bob")
			if plies == 1 {
				white, _ := whiteBlack(ca, cb, seatA, seatB)
				move(t, white, gameID, 1, "e2e4")
				white.waitForServer(t, codec.SMMoveAccepted, 2*time.Second)
			}
			srv := restartedNode(t, h, 10*time.Minute)
			if adopted, _, failed, err := srv.AdoptLive(ctx, 4); err != nil || adopted != 1 || failed != 0 {
				t.Fatalf("AdoptLive: adopted=%d failed=%d err=%v", adopted, failed, err)
			}
			var evs []game.Event
			waitUntil(t, 5*time.Second, "the adopted game to end", func() bool {
				var err error
				evs, err = st.Load(ctx, game.StreamIDFor(gameID))
				return err == nil && game.HasEnding(evs)
			})
			n := len(evs)
			if evs[n-2].Type != game.EvAborted || evs[n-2].Aborted.By != game.SystemActor ||
				evs[n-1].GameEnded.Termination != game.TermAbort {
				t.Fatalf("ending %v %+v, want Aborted by the system (first-move timeout)", evs[n-2].Type, evs[n-2].Aborted)
			}
		})
	}
}

// liveOutage fails every LiveGames read while down is set.
type liveOutage struct {
	game.IndexedStore
	down  atomic.Bool
	reads atomic.Int32
}

func (o *liveOutage) LiveGames(ctx context.Context, shard int) ([]game.LiveEntry, error) {
	o.reads.Add(1)
	if o.down.Load() {
		return nil, errors.New("fault: store down")
	}
	return o.IndexedStore.LiveGames(ctx, shard)
}

// GS-8 §4.6, "Store down at start": adoption keeps retrying while the store is
// down, the node still serves connections meanwhile, and adoption completes
// once the store is back.
func TestAdoptionRetriesWhileTheStoreIsDown(t *testing.T) {
	h, st := indexedHarness(t)
	ctx := context.Background()
	_, _, gameID, _, _ := pair(t, h, ctx, "alice", "bob") // blitz: no clock runs out meanwhile
	srv := restartedNode(t, h, time.Second)
	out := &liveOutage{IndexedStore: st}
	out.down.Store(true)
	srv.reg.store = out
	type result struct {
		adopted, failed int
		err             error
	}
	done := make(chan result, 1)
	go func() {
		a, _, f, err := srv.AdoptLive(ctx, 4)
		done <- result{a, f, err}
	}()
	waitUntil(t, 3*time.Second, "adoption to retry a failed read", func() bool { return out.reads.Load() >= 2 })
	// The node serves a login during the outage: its user lookups still work.
	c := authOn(t, srv, "alice")
	if m := c.waitForServer(t, codec.SMState, 2*time.Second); m.State.GameID != gameID {
		t.Fatalf("STATE during the adoption outage: %+v", m.State)
	}
	select {
	case r := <-done:
		t.Fatalf("adoption returned while the store was down: %+v", r)
	default:
	}
	out.down.Store(false)
	select {
	case r := <-done:
		if r.err != nil || r.failed != 0 || r.adopted != 1 {
			t.Fatalf("adoption after the outage: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("adoption did not finish once the store was back")
	}
}
