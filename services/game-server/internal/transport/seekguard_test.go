package transport

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/session"
)

// GS-5 3.5 (#105): a SEEK is refused while the user is engaged in a live game.

func waitRefusedAlreadyInGame(t *testing.T, c *fakeConn) {
	t.Helper()
	e := c.waitForServer(t, codec.SMError, 2*time.Second)
	if e.Error.Code != codec.ECProtocolViolation || e.Error.Msg != "already in a game" {
		t.Fatalf("error = 0x%02x %q, want PROTOCOL_VIOLATION \"already in a game\"", e.Error.Code, e.Error.Msg)
	}
}

func poolTotal(h *harness) int {
	_, total := h.pool.ratedWaiting()
	return total
}

// The player on the move is engaged: a SEEK is refused and nothing is enqueued.
func TestSeekRefusedWhileOnTheMove(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	ca, cb, gameID, seatA, seatB := pair(t, h, context.Background(), "alice", "bob")
	white, _ := whiteBlack(ca, cb, seatA, seatB)
	_ = gameID
	white.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitRefusedAlreadyInGame(t, white)
	if n := poolTotal(h); n != 0 {
		t.Fatalf("%d seekers enqueued after a refused SEEK, want 0", n)
	}
}

// The player NOT on the move is engaged for 15 s after the last move, and free
// after that (Lichess isMyTurnOrJustMoved).
func TestSeekAllowedOnlyAfterTheEngagedWindow(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	ca, cb, gameID, seatA, seatB := pair(t, h, context.Background(), "alice", "bob")
	white, black := whiteBlack(ca, cb, seatA, seatB)
	moveAndAwaitBoth(t, white, black, gameID, 1, "e2e4") // black is now on the move

	h.clk.add(14 * time.Second)
	white.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitRefusedAlreadyInGame(t, white)
	if n := poolTotal(h); n != 0 {
		t.Fatalf("a SEEK 14 s after the last move was enqueued (%d)", n)
	}

	h.clk.add(2 * time.Second) // 16 s
	white.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitUntil(t, 2*time.Second, "the SEEK 16 s after the last move to be enqueued", func() bool { return poolTotal(h) == 1 })

	// The player on the move stays refused however long the other side waits.
	black.feedClient(t, seekMsg("blitz", "blitz-5+3", false))
	waitRefusedAlreadyInGame(t, black)
}

// A user with no game is never refused.
func TestSeekAllowedWithNoGame(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	c := newFakeConn()
	h.handle(context.Background(), c)
	authAndSeek(t, c, "carol", "blitz")
	waitUntil(t, 2*time.Second, "carol's SEEK to be enqueued", func() bool { return poolTotal(h) == 1 })
}

// snapshotEngaged is the whole predicate, so its edges are pinned directly.
func TestSnapshotEngaged(t *testing.T) {
	id, err := game.NewGameID()
	if err != nil {
		t.Fatal(err)
	}
	created := time.UnixMilli(int64(game.GameCreatedMs(id)))
	base := time.UnixMilli(1_728_000_000_000)
	cases := []struct {
		name string
		snap session.Snapshot
		seat uint8
		want bool
	}{
		{"ended", session.Snapshot{Ended: true, Turn: 0, ServerT: base}, 0, false},
		{"my turn", session.Snapshot{Turn: 1, ClockStartedSet: true, LastChangeTS: uint64(base.Add(-time.Hour).UnixMilli()), ServerT: base}, 1, true},
		{"not my turn, 14.9 s", session.Snapshot{Turn: 0, ClockStartedSet: true, LastChangeTS: uint64(base.Add(-14900 * time.Millisecond).UnixMilli()), ServerT: base}, 1, true},
		{"not my turn, 15 s", session.Snapshot{Turn: 0, ClockStartedSet: true, LastChangeTS: uint64(base.Add(-15 * time.Second).UnixMilli()), ServerT: base}, 1, false},
		{"not my turn, stamp in the future", session.Snapshot{Turn: 0, ClockStartedSet: true, LastChangeTS: uint64(base.Add(time.Second).UnixMilli()), ServerT: base}, 1, true},
		{"clock not started, created just now", session.Snapshot{Turn: 0, ServerT: created.Add(5 * time.Second)}, 1, true},
		{"clock not started, created 20 s ago", session.Snapshot{Turn: 0, ServerT: created.Add(20 * time.Second)}, 1, false},
	}
	for _, tc := range cases {
		if got := snapshotEngaged(tc.snap, id, tc.seat); got != tc.want {
			t.Errorf("%s: engaged = %v, want %v", tc.name, got, tc.want)
		}
	}
	// A legacy id has no creation time: fail closed.
	if !snapshotEngaged(session.Snapshot{Turn: 0, ServerT: base}, "not-a-uuid", 1) {
		t.Error("a game with no usable time must count as engaged")
	}
}
