package session

// #203 single-node crash phase (GS-8 §4.6, stage 1).
//
// The same real session, cgo engine and seeded play as the GS-7 harness, over
// a crashWorld that fails write k of the game (k chosen by the seed) in one of
// three modes: the node dies before the write commits, the write commits and
// the node dies before the reply, or the write is ambiguous and the node lives
// on. After a kill the live session is discarded, a new incarnation is built
// from the store (the restart), and play resumes; the command that was in
// flight is sent again, as a client retry would.
//
// After every step I1 to I4 hold (I5 is the GS-7 harness's job), and around
// every crash:
//
//   I6  no acknowledged event is lost: the store still starts with every event
//       that was stored when a command was last acknowledged;
//   I7  a command resent after a committed crash adds no event, and a resent
//       move is re-acked as itself; after an uncommitted crash a resent move
//       is accepted as new;
//   I8  the resumed game equals a clean replay of its event log (I3 and I4 on
//       the new incarnation);
//   A   the author record: every seq has an author, and no older incarnation
//       wrote after a newer one. With one node this holds because a dead
//       incarnation cannot write; the stage-2 I9 needs the #173 guard.

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

type opKind int

const (
	opMove opKind = iota
	opResendMove
	opResign
	opOfferDraw
	opAcceptDraw
	opDeclineDraw
	opProposeTakeback
	opAcceptTakeback
	opFlagTick
)

func (k opKind) String() string {
	return [...]string{"move", "resend", "resign", "offer-draw", "accept-draw", "decline-draw",
		"propose-takeback", "accept-takeback", "flag-tick"}[k]
}

// crashOp is one replayable command: the harness can send it again to a new
// incarnation exactly as it was first sent.
type crashOp struct {
	kind opKind
	seat uint8
	ply  uint32
	uci  string
}

type crashHarness struct {
	*harness
	world *crashWorld
	node  *nodeStore
	inc   int
	acked []game.Event // the store's events when a command was last acked
	from  int          // events seedLive wrote before the crash world existed
	cov   *crashCoverage
}

type crashCoverage struct {
	byMode                                         [3]int
	duringRebuild, resentCommitted, resentNew, ops int
}

// newCrashHarness starts a game on the crash store. With crashAtStart, the
// stream holds only the opening, so incarnation 1 must write ClockStarted
// itself, and that startup write is the first armed failure.
func newCrashHarness(t *testing.T, start string, rated bool, cov *crashCoverage, crashAtStart *crashMode) *crashHarness {
	h := newHarness(t, start, rated)
	h.noOfferOracle = true
	h.stop() // the seeded session is replaced by incarnation 1 on the crash store
	if crashAtStart != nil {
		evs, err := h.store.Load(h.ctx, game.StreamIDFor(gameID))
		if err != nil {
			t.Fatal(err)
		}
		fresh := game.NewMemStore()
		var opening []game.Event
		for _, ev := range evs {
			if ev.Type == game.EvClockStarted {
				break
			}
			opening = append(opening, ev)
		}
		if err := fresh.AppendBatch(h.ctx, game.StreamIDFor(gameID), 0, opening); err != nil {
			t.Fatal(err)
		}
		h.store = fresh
	}
	c := &crashHarness{harness: h, world: newCrashWorld(h.store), cov: cov}
	c.from = len(c.load())
	if crashAtStart != nil {
		c.world.arm(1, *crashAtStart)
	}
	c.restart()
	c.acked = c.load()
	return c
}

func (c *crashHarness) load() []game.Event {
	evs, err := c.store.Load(c.ctx, game.StreamIDFor(gameID))
	if err != nil {
		c.t.Fatalf("load: %v", err)
	}
	return evs
}

// restart builds the next incarnation. Its own startup writes (a ClockStarted,
// a half-terminal repair) can hit the armed failure too, and then the next
// incarnation tries.
func (c *crashHarness) restart() {
	for tries := 0; ; tries++ {
		if tries > 4 {
			c.t.Fatalf("no incarnation could start")
		}
		c.inc++
		c.node = c.world.node(c.inc)
		s, err := NewSession(c.ctx, Config{GameID: gameID, Store: c.node, Oracle: c.oracle, Opts: reproOpts, Now: c.clock.now})
		if err != nil {
			if c.node.isDead() {
				c.cov.duringRebuild++
				c.note("incarnation %d died while starting: %v", c.inc, err)
				continue
			}
			c.t.Fatalf("incarnation %d failed to start: %v", c.inc, err)
		}
		rctx, cancel := context.WithCancel(c.ctx)
		go s.Run(rctx)
		c.live, c.stop = s, cancel
		c.note("incarnation %d started", c.inc)
		return
	}
}

// gen picks the next command from the live state. Clock advances happen here,
// not in the command, so a resend replays the command alone.
func (c *crashHarness) gen(r *rand.Rand, snap Snapshot) (crashOp, bool) {
	switch p := r.Intn(100); {
	case p < 60:
		moves := c.legalMoves(snap.FEN)
		if len(moves) == 0 {
			return crashOp{}, false
		}
		c.clock.add(time.Duration(100+r.Intn(900)) * time.Millisecond)
		return crashOp{kind: opMove, seat: snap.Turn, ply: snap.Ply + 1, uci: moves[r.Intn(len(moves))]}, true
	case p < 66 && c.lastMove != nil:
		m := c.lastMove
		return crashOp{kind: opResendMove, seat: m.seat, ply: m.ply, uci: m.uci}, true
	case p < 72:
		return crashOp{kind: opOfferDraw, seat: uint8(r.Intn(2))}, true
	case p < 75:
		return crashOp{kind: opAcceptDraw, seat: uint8(r.Intn(2))}, true
	case p < 78:
		return crashOp{kind: opDeclineDraw, seat: uint8(r.Intn(2))}, true
	case p < 85:
		return crashOp{kind: opProposeTakeback, seat: uint8(r.Intn(2))}, true
	case p < 90 && snap.TakebackBy >= 0:
		return crashOp{kind: opAcceptTakeback, seat: 1 - uint8(snap.TakebackBy), ply: snap.TakebackAtPly}, true
	case p < 98:
		d := time.Duration(r.Intn(2000)) * time.Millisecond
		if r.Intn(4) == 0 {
			d = 400 * time.Second
		}
		c.clock.add(d)
		return crashOp{kind: opFlagTick}, true
	default:
		return crashOp{kind: opResign, seat: uint8(r.Intn(2))}, true
	}
}

// do sends op to the live incarnation.
func (c *crashHarness) do(op crashOp) (game.MoveOutcome, error) {
	s := c.live
	switch op.kind {
	case opMove, opResendMove:
		return s.SubmitMove(c.ctx, op.seat, op.ply, op.uci, c.ts())
	case opResign:
		return game.MoveOutcome{}, s.Resign(c.ctx, op.seat)
	case opOfferDraw:
		_, err := s.OfferDrawResult(c.ctx, op.seat)
		return game.MoveOutcome{}, err
	case opAcceptDraw:
		return game.MoveOutcome{}, s.AcceptDraw(c.ctx, op.seat)
	case opDeclineDraw:
		_, err := s.DeclineDraw(c.ctx, op.seat)
		return game.MoveOutcome{}, err
	case opProposeTakeback:
		_, err := s.ProposeTakeback(c.ctx, op.seat)
		return game.MoveOutcome{}, err
	case opAcceptTakeback:
		_, err := s.AcceptTakeback(c.ctx, op.seat, op.ply)
		return game.MoveOutcome{}, err
	default:
		_, err := s.TickFlagCheck(c.ctx)
		return game.MoveOutcome{}, err
	}
}

// afterSuccess records an acknowledged command.
func (c *crashHarness) afterSuccess(op crashOp, out game.MoveOutcome) {
	c.acked = c.load()
	if op.kind == opMove && out.Accepted && !out.Reacked {
		c.lastMove = &harnessMove{seat: op.seat, ply: op.ply, uci: op.uci}
	}
	if op.kind == opAcceptTakeback {
		c.lastMove = nil // the undone move may no longer be the last one
		if snap, err := c.live.StateSnapshot(c.ctx); err == nil && snap.Ply > 0 {
			c.lastMove = &harnessMove{seat: 1 - snap.Turn, ply: snap.Ply, uci: snap.LastMoveUCI}
		}
	}
}

// crashChecks are the invariants that hold around a crash, beyond check().
func (c *crashHarness) crashChecks() string {
	evs := c.load()
	if len(evs) < len(c.acked) || !reflect.DeepEqual(evs[:len(c.acked)], c.acked) {
		return fmt.Sprintf("I6 an acknowledged event was lost or changed: %d acked, %d stored", len(c.acked), len(evs))
	}
	if why, ok := c.world.authorsMonotone(c.from, len(evs)); !ok {
		return "A author record: " + why
	}
	return ""
}

// step runs one command. It returns false when the game cannot continue.
func (c *crashHarness) step(r *rand.Rand) bool {
	snap, err := c.live.StateSnapshot(c.ctx)
	if err != nil {
		c.t.Fatalf("snapshot: %v", err)
	}
	if snap.Ended {
		return false
	}
	op, ok := c.gen(r, snap)
	if !ok {
		return false
	}
	c.cov.ops++
	before := len(c.load())
	firedBefore := c.world.firedCount()
	out, err := c.do(op)
	fired := c.world.firedCount() > firedBefore
	mode := c.world.mode
	c.note("%s seat %d ply %d %s -> accepted=%v reacked=%v err=%v", op.kind, op.seat, op.ply, op.uci, out.Accepted, out.Reacked, err)

	if fired && mode == ambiguous {
		c.cov.byMode[ambiguous]++
		// The node lives: it must have found its own commit (#95), so a write
		// that landed is reported as done.
		if len(c.load()) > before && err != nil {
			c.t.Fatalf("an ambiguous write that committed was reported as failed: %v", err)
		}
	}
	if !(fired && mode != ambiguous) {
		if err == nil {
			c.afterSuccess(op, out)
		}
		return true
	}

	// The node died with this command in flight: restart and resend.
	c.cov.byMode[mode]++
	if err == nil {
		c.t.Fatalf("%s: a killed node reported success", mode)
	}
	c.stop()
	after := len(c.load())
	committed := after > before
	if (mode == killBefore) == committed {
		c.t.Fatalf("%s: committed=%v", mode, committed)
	}
	c.note("crash %s at write %d: committed=%v", mode, c.world.writes, committed)
	c.restart()
	if v := c.check(); v != "" { // I8: the new incarnation equals a clean replay
		c.fail("after restart", v)
	}
	if v := c.crashChecks(); v != "" {
		c.fail("after restart", v)
	}
	if committed {
		// What committed was never acknowledged, but it is the game now.
		c.acked = c.load()
	}
	settled := len(c.load())
	out2, err2 := c.do(op)
	c.note("resend %s -> accepted=%v reacked=%v err=%v", op.kind, out2.Accepted, out2.Reacked, err2)
	if c.node.isDead() {
		return true // the resend hit the next armed failure: the next step sees it
	}
	switch {
	case committed:
		c.cov.resentCommitted++
		if n := len(c.load()); n != settled {
			c.fail("I7", fmt.Sprintf("a %s resent after a committed crash added %d events", op.kind, n-settled))
		}
		if op.kind == opMove && (err2 != nil || !out2.Reacked || out2.UCI != op.uci) {
			c.fail("I7", fmt.Sprintf("a committed move resent after a crash: %+v err=%v, want a re-ack", out2, err2))
		}
	case op.kind == opMove:
		c.cov.resentNew++
		if err2 != nil || !out2.Accepted || out2.Reacked {
			c.fail("I7", fmt.Sprintf("an uncommitted move resent after a crash: %+v err=%v, want a new accept", out2, err2))
		}
	}
	if err2 == nil {
		c.afterSuccess(op, out2)
	}
	return true
}

func (c *crashHarness) fail(where, v string) {
	c.t.Fatalf("%s: %s\nsequence:\n  %s", where, v, strings.Join(c.log, "\n  "))
}

// armNext arms the next failure a few writes ahead, for up to crashesPerGame.
func (c *crashHarness) armNext(r *rand.Rand, left *int) {
	if *left == 0 || c.world.killAt != 0 {
		return
	}
	*left--
	c.world.arm(1+r.Intn(8), crashMode(r.Intn(3)))
}

const crashesPerGame = 3

var crashSeeds = func() int64 {
	var n int64 = 60
	if v := os.Getenv("GS8_CRASH_SEEDS"); v != "" {
		fmt.Sscan(v, &n)
	}
	return n
}()

func TestGS8CrashPhase(t *testing.T) {
	cov := &crashCoverage{}
	for seed := int64(1); seed <= crashSeeds; seed++ {
		start := startPositions[int(seed-1)%len(startPositions)]
		rated := seed%3 == 0
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			var atStart *crashMode
			if seed%4 == 0 {
				m := crashMode(seed / 4 % 2) // kill before or after the startup commit
				atStart = &m
			}
			c := newCrashHarness(t, start, rated, cov, atStart)
			defer func() { c.stop() }()
			r := rand.New(rand.NewSource(seed))
			left := crashesPerGame
			for i := 0; i < harnessSteps; i++ {
				c.armNext(r, &left)
				cont := c.step(r)
				if c.node.isDead() {
					// Killed by a resend or between steps: restart before checking.
					c.stop()
					c.restart()
				}
				if v := c.check(); v != "" {
					c.fail(fmt.Sprintf("after %d steps", i+1), v)
				}
				if v := c.crashChecks(); v != "" {
					c.fail(fmt.Sprintf("after %d steps", i+1), v)
				}
				if !cont {
					return
				}
			}
		})
	}
	t.Logf("crash coverage: %+v", *cov)
	if cov.byMode[killBefore] == 0 || cov.byMode[killAfter] == 0 || cov.byMode[ambiguous] == 0 ||
		cov.resentCommitted == 0 || cov.resentNew == 0 || cov.duringRebuild == 0 {
		t.Fatalf("the crash phase did not exercise every case: %+v", *cov)
	}
}
