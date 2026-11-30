package transport

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// newerStore answers every stream read the way the DynamoDB store does for a
// stream a newer node wrote: the typed "needs a newer node" error (#187).
type newerStore struct{ game.IndexedStore }

func (newerStore) Load(context.Context, string) ([]game.Event, error) {
	return nil, fmt.Errorf("store: decode event frame: %w", game.ErrUnknownEvent)
}

// #187: a node that meets a stream it cannot read refuses the login with a
// retryable error and keeps the player's live row, so a newer node (or a
// rollback of this deploy) finds the game intact.
func TestStreamFromANewerNodeRefusesTheLoginAndKeepsTheRow(t *testing.T) {
	h, st := indexedHarness(t)
	defer h.cancel()
	ctx := context.Background()
	gid := "01ac0000-0000-7000-8000-00000000c187"
	seedGame(t, st, gid, "blitz-5+3", "cal", "dee")
	h.srv.reg.store = newerStore{IndexedStore: st}
	c := reconnect(t, h, ctx, "cal")
	if m := c.waitForServer(t, codec.SMError, 2*time.Second); m.Error.Code != codec.ECInternal {
		t.Fatalf("login with a stream from a newer node: %+v", m.Error)
	}
	if rows, _ := st.UserLiveGames(ctx, "cal", 5); len(rows) != 1 {
		t.Fatalf("live rows: %v, want the row kept", rows)
	}
}
