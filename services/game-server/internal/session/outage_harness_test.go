package session

// #203 outage phase (GS-9 section 10).
//
// The real session over the real service.Node, on a MemStore that holds both the
// events and the lease, with a clock the test moves by hand. A seeded script
// plays a scripted legal game and injects store outages (short and long), a
// wall-clock freeze and a crash and rebuild. After every step:
//
//   O1  no event is written without a proof: a command sent while the proof
//       is lapsed gets ErrNoProof and the stream does not grow;
//   O2  an outage under T is credited: a move's charge is its own elapsed time
//       minus the recorded gaps inside it (computed here by brute force), so
//       no flag falls inside an outage;
//   O3  a real gap over T ends the game ABORT_OUTAGE with all draws on the next
//       command or rebuild, and nothing is appended after the ending;
//   O4  a suspect gap never aborts;
//   O5  a rebuilt session equals the live one (I3 around the gap boundaries).

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
)

// oClock is the wall and monotonic clock of the node and the session.
type oClock struct {
	mu         sync.Mutex
	wall, mono int64
}

func (c *oClock) NowMs() int64  { c.mu.Lock(); defer c.mu.Unlock(); return c.wall }
func (c *oClock) MonoMs() int64 { c.mu.Lock(); defer c.mu.Unlock(); return c.mono }
func (c *oClock) now() time.Time {
	return time.UnixMilli(c.NowMs())
}
func (c *oClock) pass(ms int64) { c.mu.Lock(); c.wall += ms; c.mono += ms; c.mu.Unlock() }
func (c *oClock) step(ms int64) { c.mu.Lock(); c.wall += ms; c.mu.Unlock() }

// outStore is the lease store with an outage switch.
type outStore struct {
	game.LeaseStore
	mu   sync.Mutex
	down bool
}

var errOutage = errors.New("store outage")

func (o *outStore) isDown() bool { o.mu.Lock(); defer o.mu.Unlock(); return o.down }
func (o *outStore) setDown(v bool) {
	o.mu.Lock()
	o.down = v
	o.mu.Unlock()
}
func (o *outStore) Renew(ctx context.Context, r game.Renewal) error {
	if o.isDown() {
		return errOutage
	}
	return o.LeaseStore.Renew(ctx, r)
}
func (o *outStore) ReadLease(ctx context.Context, c string) (game.Lease, bool, error) {
	if o.isDown() {
		return game.Lease{}, false, errOutage
	}
	return o.LeaseStore.ReadLease(ctx, c)
}
func (o *outStore) ReadGaps(ctx context.Context, c string) ([]game.Gap, error) {
	if o.isDown() {
		return nil, errOutage
	}
	return o.LeaseStore.ReadGaps(ctx, c)
}

// script is a legal game: white moves at even plies.
var script = []string{
	"e2e4", "e7e5", "g1f3", "b8c6", "f1c4", "g8f6", "d2d3", "f8c5",
	"c2c3", "d7d6", "b1d2", "e8g8", "h2h3", "h7h6",
}

const (
	clusterName = "outage"
	tMs         = int64(service.DefaultAbortMs)
	incMs       = int64(3_000)
)

type outWorld struct {
	t      *testing.T
	seed   int64
	rng    *rand.Rand
	clk    *oClock
	store  *racingStore
	ls     *outStore
	node   *service.Node
	sess   *Session
	cancel context.CancelFunc
	ctx    context.Context
	log    []string

	ply          int  // plies played
	voidExpected bool // a real gap over T was recorded
	rem          [2]int64
	last         int64 // wall ms of the last accepted move
	tracked      bool  // both seats have moved: the charge oracle applies
}

func (w *outWorld) note(f string, a ...any) { w.log = append(w.log, fmt.Sprintf(f, a...)) }

func (w *outWorld) fatalf(f string, a ...any) {
	w.t.Helper()
	for _, l := range w.log {
		w.t.Log(l)
	}
	w.t.Fatalf("seed %d: "+f, append([]any{w.seed}, a...)...)
}

// advance lets ms of real time pass, renewing every 500 ms as the node would.
func (w *outWorld) advance(ms int64) {
	for ms > 0 {
		d := int64(500)
		if ms < d {
			d = ms
		}
		w.clk.pass(d)
		ms -= d
		if err := w.node.Step(w.ctx); errors.Is(err, service.ErrSuperseded) {
			w.fatalf("superseded")
		}
	}
}

func newOutWorld(t *testing.T, seed int64, preSwitchGap bool) *outWorld {
	t.Helper()
	w := &outWorld{t: t, seed: seed, rng: rand.New(rand.NewSource(seed)),
		clk: &oClock{wall: 1_700_000_000_000, mono: 5_000}, ctx: context.Background()}
	w.store = openingStore(t)
	w.ls = &outStore{LeaseStore: w.store.MemStore}
	node, err := service.New(service.Config{
		Cluster: clusterName, NodeID: "n1", Store: w.ls, Clock: w.clk,
		LiveGamesEmpty: func(context.Context) (bool, error) { return true, nil },
		Alarm:          func(kind, d string) { w.note("alarm %s: %s", kind, d) },
	})
	if err != nil {
		t.Fatal(err)
	}
	w.node = node
	for i := 0; i < 4 && !node.Snapshot().Loaded; i++ {
		if err := node.TryStart(w.ctx); err != nil {
			t.Fatal(err)
		}
		w.clk.pass(1)
	}
	if !node.Snapshot().Loaded {
		t.Fatal("the node did not start")
	}
	if preSwitchGap {
		// A real gap over T with the switch still off: history the switch must ignore.
		node.SetReady()
		w.advance(2_000)
		w.outage(150_000, false)
		if node.Snapshot().LongRealStartMs == 0 {
			t.Fatal("the pre-switch gap was not recorded as long")
		}
	}
	// The switch is on from before the game; the node learns it at its reread.
	if err := w.ls.SetLeaseEnabled(w.ctx, clusterName, w.clk.NowMs()-1); err != nil {
		t.Fatal(err)
	}
	node.SetReady()
	w.advance(12_000)
	if s := node.Snapshot(); !s.Enabled || !s.Fresh(w.clk.NowMs(), node.StaleMs()) {
		t.Fatalf("node not serving with the switch on: %+v", s)
	}
	w.startSession()
	return w
}

func (w *outWorld) startSession() {
	if w.cancel != nil {
		w.cancel()
	}
	s, cancel := runWith(w.t, w.store, w.node, w.clk.now)
	w.sess, w.cancel = s, cancel
}

func (w *outWorld) events() int {
	evs, err := w.store.Load(w.ctx, game.StreamIDFor(gameID))
	if err != nil {
		w.fatalf("load: %v", err)
	}
	return len(evs)
}

func (w *outWorld) fresh() bool {
	return w.node.Snapshot().Fresh(w.clk.NowMs(), w.node.StaleMs())
}

func (w *outWorld) snap() Snapshot {
	s, err := w.sess.StateSnapshot(w.ctx)
	if err != nil {
		w.fatalf("snapshot: %v", err)
	}
	return s
}

func overlapMs(g game.Gaps, a, b int64) int64 {
	var n int64
	for _, x := range g {
		s, e := x.StartMs, x.EndMs
		if s < a {
			s = a
		}
		if e > b {
			e = b
		}
		if e > s {
			n += e - s
		}
	}
	return n
}

// move sends the next scripted move and checks O1, O2 and O3 for it.
func (w *outWorld) move() {
	if w.ply >= len(script) {
		return
	}
	w.advance(500 + w.rng.Int63n(3_000))
	seat := uint8(w.ply % 2)
	before := w.events()
	now := w.clk.NowMs()
	sn := w.node.Snapshot()
	fresh := sn.Fresh(now, w.node.StaleMs())
	gaps := game.ClipGaps(sn.Gaps, sn.EnabledAtMs)
	ended := w.snap().Ended
	out, err := w.sess.SubmitMove(w.ctx, seat, uint32(w.ply+1), script[w.ply], 0)
	w.note("move ply %d seat %d fresh=%v void=%v ended=%v -> %+v %v", w.ply, seat, fresh, w.voidExpected, ended, out, err)
	switch {
	case ended:
		if out.Accepted {
			w.fatalf("a move was accepted on an ended game: %+v %v", out, err)
		}
		if w.events() != before {
			w.fatalf("O3: an ended game grew")
		}
	case w.voidExpected:
		if err != nil || !out.Voided || out.Accepted {
			w.fatalf("O3: a move after a real gap over T was not voided: %+v %v", out, err)
		}
	case !fresh:
		if !errors.Is(err, game.ErrNoProof) || out.Accepted {
			w.fatalf("O1: a move with no proof was not refused: %+v %v", out, err)
		}
		if w.events() != before {
			w.fatalf("O1: %d events written with no proof", w.events()-before)
		}
	default:
		if err != nil || !out.Accepted || out.Flagged || out.Voided {
			w.fatalf("a move with a proof and no real gap over T was not accepted: %+v %v", out, err)
		}
		if w.tracked {
			charge := now - w.last - overlapMs(gaps, w.last, now)
			if want := w.rem[seat] - charge + incMs; int64(out.ClockAfterMs) != want {
				w.fatalf("O2: clock after = %d, want %d (elapsed %d, gaps inside %d)",
					out.ClockAfterMs, want, now-w.last, overlapMs(gaps, w.last, now))
			}
		}
		w.rem[seat], w.last = int64(out.ClockAfterMs), now
		w.ply++
		if w.ply >= 2 {
			w.tracked = true
		}
	}
}

// outage takes the lease store down for ms, then brings it back.
func (w *outWorld) outage(ms int64, probe bool) {
	w.ls.setDown(true)
	if probe {
		w.advance(ms / 2)
		w.move() // O1: refused, nothing written
		w.advance(ms - ms/2)
	} else {
		w.advance(ms)
	}
	w.ls.setDown(false)
	w.advance(1_000)
	if !w.fresh() {
		w.advance(1_000)
	}
}

func (w *outWorld) shortOutage() {
	w.note("short outage")
	w.outage(4_000+w.rng.Int63n(86_000), true)
}

func (w *outWorld) longOutage() {
	w.note("long outage")
	w.outage(130_000+w.rng.Int63n(50_000), false)
	if w.node.Snapshot().LongRealStartMs == 0 {
		w.fatalf("a real gap over T was not recorded as long")
	}
	w.voidExpected = true
}

// freeze is a VM freeze or a forward wall step: a suspect gap, credited and
// never aborting.
func (w *outWorld) freeze() {
	w.note("freeze")
	w.clk.step(150_000 + w.rng.Int63n(100_000))
	w.advance(1_000)
	w.advance(1_000)
}

func (w *outWorld) crash() {
	w.note("crash and rebuild")
	w.startSession()
}

// check holds after every step.
func (w *outWorld) check() {
	s := w.snap()
	evs, err := w.store.Load(w.ctx, game.StreamIDFor(gameID))
	if err != nil {
		w.fatalf("load: %v", err)
	}
	if s.Ended {
		if evs[len(evs)-1].Type != game.EvGameEnded {
			w.fatalf("O3: events follow the ending: last is %v", evs[len(evs)-1].Type)
		}
		if s.Terminal == game.TermAbortOutage {
			if !w.voidExpected {
				w.fatalf("O4: ABORT_OUTAGE with no real gap over T")
			}
			for _, r := range s.ResultVector {
				if r != game.ResultDraw {
					w.fatalf("O3: voided game has result vector %v", s.ResultVector)
				}
			}
		}
	}
	if !w.fresh() || (w.voidExpected && !s.Ended) {
		return
	}
	rb, cancel := runWith(w.t, w.store, w.node, w.clk.now)
	defer cancel()
	r, err := rb.StateSnapshot(w.ctx)
	if err != nil {
		w.fatalf("rebuild snapshot: %v", err)
	}
	type view struct {
		FEN         string
		Ply         uint32
		Rem         []int64
		Ended       bool
		Terminal    game.Termination
		NextSeq     uint32
		RunningSeat int
		LastChange  uint64
	}
	v := func(x Snapshot) view {
		return view{x.FEN, x.Ply, x.RemainingMs, x.Ended, x.Terminal, x.NextSeq, x.RunningSeat, x.LastChangeTS}
	}
	if !reflect.DeepEqual(v(s), v(r)) {
		w.fatalf("O5: live %+v != rebuilt %+v", v(s), v(r))
	}
}

func runOutageSeed(t *testing.T, seed int64, pre bool, cov map[string]int) {
	w := newOutWorld(t, seed, pre)
	defer w.cancel()
	for i := 0; i < 14; i++ {
		switch r := w.rng.Intn(100); {
		case r < 50:
			w.move()
		case r < 70:
			w.shortOutage()
			cov["short"]++
		case r < 77:
			w.longOutage()
			cov["long"]++
		case r < 84:
			w.freeze()
			cov["freeze"]++
		case r < 94:
			w.crash()
			cov["crash"]++
		default:
			w.advance(1_000 + w.rng.Int63n(5_000))
		}
		w.check()
		if w.snap().Ended {
			cov["ended"]++
			if w.snap().Terminal == game.TermAbortOutage {
				cov["voided"]++
			}
			return
		}
	}
}

func TestOutagePhaseSeeded(t *testing.T) {
	n := 300
	if testing.Short() {
		n = 40
	}
	cov := map[string]int{}
	for seed := int64(1); seed <= int64(n); seed++ {
		runOutageSeed(t, seed, false, cov)
		runOutageSeed(t, seed, true, cov)
	}
	t.Logf("coverage over %d seeds: %v", n, cov)
	for _, k := range []string{"short", "long", "freeze", "crash", "voided"} {
		if cov[k] == 0 {
			t.Errorf("no seed exercised %q", k)
		}
	}
}
