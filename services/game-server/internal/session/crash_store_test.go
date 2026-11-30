package session

import (
	"context"
	"errors"
	"sync"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// crash_store_test.go: the store double for the #203 crash phase (GS-8 §4.6).
// One crashWorld holds the durable MemStore; each node incarnation talks to it
// through its own nodeStore. At write k (counted across every incarnation) the
// world fails the write in one of three ways, chosen by the harness seed.

type crashMode int

const (
	// killBefore: the node dies before the write commits; nothing is stored.
	killBefore crashMode = iota
	// killAfter: the write commits, then the node dies before the reply.
	killAfter
	// ambiguous: the write commits but reports an error; the node lives on and
	// must find out for itself (#95, committedAnyway).
	ambiguous
)

func (m crashMode) String() string {
	return [...]string{"kill-before-commit", "kill-after-commit", "ambiguous-commit"}[m]
}

var (
	errKilled   = errors.New("crash: node killed")
	errNodeDead = errors.New("crash: node is dead")
	errAmbig    = errors.New("crash: write timed out (it may have committed)")
)

type crashWorld struct {
	mem     *game.MemStore
	mu      sync.Mutex
	writes  int // every write attempt, across incarnations
	killAt  int // the write number that fails (0: none armed)
	mode    crashMode
	fired   int         // how many armed failures have fired
	authors map[int]int // seq -> incarnation that wrote it (the author record)
}

func newCrashWorld(mem *game.MemStore) *crashWorld {
	return &crashWorld{mem: mem, authors: map[int]int{}}
}

// arm makes the n-th write from now fail in mode m.
func (w *crashWorld) arm(n int, m crashMode) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.killAt, w.mode = w.writes+n, m
}

func (w *crashWorld) firedCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.fired
}

// nodeStore is one incarnation's view of the world.
type nodeStore struct {
	w    *crashWorld
	inc  int
	mu   sync.Mutex
	dead bool
}

func (w *crashWorld) node(inc int) *nodeStore { return &nodeStore{w: w, inc: inc} }

func (n *nodeStore) isDead() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.dead
}

func (n *nodeStore) die() {
	n.mu.Lock()
	n.dead = true
	n.mu.Unlock()
}

func (n *nodeStore) Append(ctx context.Context, stream string, seq uint32, ev game.Event) error {
	return n.write(seq, 1, func() error { return n.w.mem.Append(ctx, stream, seq, ev) })
}

func (n *nodeStore) AppendBatch(ctx context.Context, stream string, seq uint32, evs []game.Event) error {
	return n.write(seq, len(evs), func() error { return n.w.mem.AppendBatch(ctx, stream, seq, evs) })
}

func (n *nodeStore) Load(ctx context.Context, stream string) ([]game.Event, error) {
	if n.isDead() {
		return nil, errNodeDead
	}
	return n.w.mem.Load(ctx, stream)
}

// write runs one write attempt, failing it if it is the armed one, and records
// its author for every seq it commits.
func (n *nodeStore) write(seq uint32, count int, do func() error) error {
	if n.isDead() {
		return errNodeDead // a dead process writes nothing
	}
	w := n.w
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	armed := w.killAt != 0 && w.writes == w.killAt
	if armed {
		w.killAt = 0
		w.fired++
	}
	if armed && w.mode == killBefore {
		n.die()
		return errKilled
	}
	err := do()
	if err == nil {
		for i := 0; i < count; i++ {
			w.authors[int(seq)+i] = n.inc
		}
	}
	if !armed {
		return err
	}
	if w.mode == killAfter {
		n.die()
		return errKilled
	}
	if err != nil {
		return err // nothing committed: an honest failure
	}
	return errAmbig
}

// authorsMonotone checks the author record over the first n seqs: every seq
// has an author, and no older incarnation wrote after a newer one did. Stage 1
// has one node, so this holds because a dead incarnation cannot write; the
// stage-2 I9 (a live stale owner) needs the #173 ownership guard.
func (w *crashWorld) authorsMonotone(from, n int) (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	last := 0
	for seq := from; seq < n; seq++ {
		a, ok := w.authors[seq]
		if !ok {
			return "seq has no author", false
		}
		if a < last {
			return "an older incarnation wrote after a newer one", false
		}
		last = a
	}
	return "", true
}
