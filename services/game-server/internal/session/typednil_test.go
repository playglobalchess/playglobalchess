package session

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
)

// Review round 3: NewSession called directly with a typed nil node is the
// switch off, not a panic on the first Snapshot call.
func TestNewSessionTreatsATypedNilServiceAsOff(t *testing.T) {
	var n *service.Node
	fc := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	s, cancel := runWith(t, openingStore(t), n, fc.now)
	defer cancel()
	if _, err := s.SubmitMove(context.Background(), 0, 1, "e2e4", 0); err != nil {
		t.Fatalf("move: %v", err)
	}
}
