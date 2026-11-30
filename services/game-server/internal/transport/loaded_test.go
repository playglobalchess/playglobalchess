package transport

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
)

func unstartedNode(t *testing.T) *service.Node {
	t.Helper()
	n, err := service.New(service.Config{
		Cluster: "c", NodeID: "n1", Store: game.NewMemStore(),
		LiveGamesEmpty: func(context.Context) (bool, error) { return true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// Review round 3: a node that has not read the lease must refuse, not serve
// unchecked as if the switch were off.
func TestAnUnstartedNodeLapsesTheProof(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.srv.SetService(unstartedNode(t))
	if !h.srv.proofLapsed() {
		t.Fatal("an unstarted node must read as no proof")
	}
}

// A typed nil node is the switch off, in the session as in SetService.
func TestATypedNilNodeIsTheSwitchOff(t *testing.T) {
	var n *service.Node
	h := newHarness(t)
	defer h.cancel()
	h.srv.SetService(n)
	if h.srv.proofLapsed() {
		t.Fatal("a typed nil node is the switch off")
	}
}

// Review round 3: clock-start failures go through the shared aggregator, and
// its count returns to zero when the ticker exits.
func TestFailingClockStartsAreCountedAndReleased(t *testing.T) {
	h := newHarness(t)
	h.useRealClock()
	h.srv.flagInterval = 50 * time.Millisecond
	svc := h.withProof(false)
	fs := &failAppendStore{EventStore: h.store}
	h.srv.reg.store = fs
	openClocklessGame(t, h)
	svc.restoreQuiet()
	count := func() int {
		h.srv.tickLog.mu.Lock()
		defer h.srv.tickLog.mu.Unlock()
		return h.srv.tickLog.failing
	}
	waitUntil(t, 3*time.Second, "the failing start to be counted", func() bool { return count() == 1 })
	h.cancel()
	waitUntil(t, 3*time.Second, "the count to be released on exit", func() bool { return count() == 0 })
}
