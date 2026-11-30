// Package service is the GS-9 service record (spec section 4): a node holds a
// lease in the event table, renews it every P, and records every interval in
// which it could not prove it was serving. Nothing reads the snapshot yet (build
// step 1); the clock projection and the proof check come in step 2.
package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
)

// Defaults of section 4 and section 8, in milliseconds.
const (
	DefaultPeriodMs  = 500
	DefaultTimeoutMs = 500
	DefaultStaleMs   = 1500   // S: the proof's age limit
	DefaultAbortMs   = 120000 // T: a real gap longer than this voids games
	rereadEveryMs    = 10000  // every node rereads the lease this often
)

// ErrSuperseded: a newer process holds the lease, so this node stops serving.
var ErrSuperseded = errors.New("service: superseded by a newer process")

// Clock is the wall clock and a monotonic clock, both in milliseconds. The
// monotonic one must keep counting through a process pause and not through a
// wall-clock step; the difference tells the two apart.
type Clock interface {
	NowMs() int64
	MonoMs() int64
}

type realClock struct{ start time.Time }

func (c realClock) NowMs() int64  { return time.Now().UnixMilli() }
func (c realClock) MonoMs() int64 { return time.Since(c.start).Milliseconds() }

// RealClock returns the system clocks.
func RealClock() Clock { return realClock{start: time.Now()} }

// Config configures a Node. Zero durations take the defaults.
type Config struct {
	Cluster string
	NodeID  string
	Store   game.LeaseStore
	Clock   Clock

	// LiveGamesEmpty reports whether every live_games shard reads empty (GS-8
	// stage 1). A missing lease is a first start only if it does and ReadGaps is
	// empty too.
	LiveGamesEmpty func(ctx context.Context) (bool, error)
	// ClockSynced reports whether the host clock is synchronised (Linux adjtimex
	// without STA_UNSYNC). Nil means a development host: always synchronised.
	ClockSynced func() bool
	// NewNonce makes a claim's random nonce. Nil uses crypto/rand.
	NewNonce func() string
	// Alarm is called for every event an operator must see: a suspect gap, a
	// refused first start, an unsynchronised clock, being superseded.
	Alarm func(kind, detail string)

	PeriodMs, TimeoutMs, StaleMs, AbortMs int64
}

func (c *Config) defaults() error {
	if c.Cluster == "" || c.NodeID == "" || c.Store == nil || c.LiveGamesEmpty == nil {
		return errors.New("service: cluster, node id, store and LiveGamesEmpty are required")
	}
	if c.Clock == nil {
		c.Clock = RealClock()
	}
	if c.PeriodMs == 0 {
		c.PeriodMs = DefaultPeriodMs
	}
	if c.TimeoutMs == 0 {
		c.TimeoutMs = DefaultTimeoutMs
	}
	if c.StaleMs == 0 {
		c.StaleMs = DefaultStaleMs
	}
	if c.AbortMs == 0 {
		c.AbortMs = DefaultAbortMs
	}
	if c.StaleMs < 2*c.PeriodMs+c.TimeoutMs {
		return fmt.Errorf("service: S %d ms must be at least 2P + timeout (%d ms)", c.StaleMs, 2*c.PeriodMs+c.TimeoutMs)
	}
	if c.NewNonce == nil {
		c.NewNonce = randomNonce
	}
	if c.Alarm == nil {
		c.Alarm = func(string, string) {}
	}
	return nil
}

func randomNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("service: no randomness: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// Snapshot is one immutable view of the service record (section 6). It is
// replaced after every committed renewal and every lease reread.
type Snapshot struct {
	RenewedMs       int64      // the last renewal known to have committed
	Gaps            []game.Gap // the credit set: every gap, merged, sorted
	LongRealStartMs int64      // start of the latest merged real gap longer than T; 0 if none
	EnabledAtMs     int64      // 0 = the credit is off
	Enabled         bool
	Loaded          bool // false until the node has read the lease: the zero snapshot
	Ready           bool // false while GS-8 adoption has not finished
	Superseded      bool
}

// Required reports whether decisions need a proof: the switch is on, or the
// node has not read the lease yet. An unloaded snapshot must not read as the
// switch being off, or a node would serve unchecked before Start (review).
func (s *Snapshot) Required() bool { return s != nil && (!s.Loaded || s.Enabled) }

// Fresh is the proof of section 6: the node is Ready, not superseded, and its
// last committed renewal is at most staleMs old. A backward wall step gives a
// negative age and therefore no proof.
func (s *Snapshot) Fresh(nowMs, staleMs int64) bool {
	if s == nil || !s.Ready || s.Superseded {
		return false
	}
	age := nowMs - s.RenewedMs
	return 0 <= age && age <= staleMs
}

// Node owns the lease. Start, Step and Run belong to one goroutine; Snapshot,
// SetReady, Paused and Restored may be called from any.
type Node struct {
	cfg Config

	// owned by the goroutine that runs Start and Step
	started        bool
	claimed        bool // the claim committed; the gaps are not loaded yet
	firstStart     bool
	inc            int64
	nonce          string
	lastAck        int64 // wall stamp of the last renewal known to have committed
	lastMono       int64
	g0             int64 // start of the start gap; -1 when there is none
	enabledAt      int64
	lastLeaseRead  int64
	gaps           map[int64]game.Gap // by StartMs
	suspectStart   map[int64]bool     // gap starts judged suspect by any attempt
	claimNonce     string             // reused while the stored lease is the one it claims
	claimForInc    int64
	claimForNonce  string
	claimG0        int64 // the start gap of that claim; -1 when it carried none
	superseded     bool
	pausedObserved bool

	wantReady atomic.Bool
	ready     bool
	snap      atomic.Pointer[Snapshot]
	paused    atomic.Pointer[chan struct{}]
	restored  atomic.Pointer[chan struct{}]
}

// New validates cfg and returns a node that is not serving yet.
func New(cfg Config) (*Node, error) {
	if err := cfg.defaults(); err != nil {
		return nil, err
	}
	n := &Node{cfg: cfg, gaps: map[int64]game.Gap{}, suspectStart: map[int64]bool{}, g0: -1}
	n.snap.Store(&Snapshot{})
	p, r := make(chan struct{}), make(chan struct{})
	n.paused.Store(&p)
	n.restored.Store(&r)
	n.pausedObserved = true // not Ready: no proof, and nobody to tell
	return n, nil
}

// Snapshot returns the current immutable snapshot.
func (n *Node) Snapshot() *Snapshot { return n.snap.Load() }

// StaleMs is S, the proof's age limit, for Snapshot.Fresh.
func (n *Node) StaleMs() int64 { return n.cfg.StaleMs }

// SetReady records that GS-8 adoption has built every live game. The next
// committed renewal sets Ready, publishes it, then closes Restored().
func (n *Node) SetReady() { n.wantReady.Store(true) }

// Paused returns a channel closed when a pause begins: the node has no fresh
// proof. It is closed once per pause and then replaced, so a caller that reads
// it during a pause gets an open channel: it must also check
// Snapshot().Fresh. A superseded node closes neither channel; Run returns
// ErrSuperseded instead, and a caller must stop serving on that.
func (n *Node) Paused() <-chan struct{} { return *n.paused.Load() }

// Restored returns a channel closed on each restoration (the proof is back, or
// a real gap longer than T was recorded) and then replaced. A restoration that
// lands after a caller read the channel closes that channel, so the caller
// cannot sleep through it.
func (n *Node) Restored() <-chan struct{} { return *n.restored.Load() }

func swap(p *atomic.Pointer[chan struct{}]) {
	next := make(chan struct{})
	old := p.Swap(&next)
	close(*old)
}

func (n *Node) alarm(kind, format string, a ...any) { n.cfg.Alarm(kind, fmt.Sprintf(format, a...)) }

func (n *Node) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, time.Duration(n.cfg.TimeoutMs)*time.Millisecond)
}

// Run starts the node and renews at a fixed rate until ctx ends or the node is
// superseded. Superseded is ErrSuperseded: the caller must stop serving.
func (n *Node) Run(ctx context.Context) error {
	if err := n.Start(ctx, nil); err != nil {
		return err
	}
	t := time.NewTicker(time.Duration(n.cfg.PeriodMs) * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if err := n.Step(ctx); err != nil {
				return err
			}
		}
	}
}

// Start runs the start rules of section 4 until the lease is claimed and the
// gaps are loaded, retrying every P. wait is how it waits between attempts; nil
// sleeps for real.
func (n *Node) Start(ctx context.Context, wait func(ctx context.Context, ms int64) error) error {
	if wait == nil {
		wait = func(ctx context.Context, ms int64) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(ms) * time.Millisecond):
				return nil
			}
		}
	}
	for !n.started {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := n.TryStart(ctx); err != nil {
			return err
		}
		if !n.started {
			if err := wait(ctx, n.cfg.PeriodMs); err != nil {
				return err
			}
		}
	}
	return nil
}

// TryStart makes one pass over the start rules. It returns an error only when
// ctx is done; every other trouble leaves the node not started and is retried.
func (n *Node) TryStart(ctx context.Context) error {
	if n.started {
		return nil
	}
	if n.claimed {
		return n.loadGaps(ctx)
	}
	if n.cfg.ClockSynced != nil && !n.cfg.ClockSynced() {
		n.alarm("clock_unsynchronised", "waiting for the host clock to synchronise")
		return ctx.Err()
	}
	rc, cancel := n.withTimeout(ctx)
	lease, found, err := n.cfg.Store.ReadLease(rc, n.cfg.Cluster)
	cancel()
	if err != nil {
		return ctx.Err() // a failed read means no serving, retried every P
	}
	if !found {
		return n.firstStartOrRefuse(ctx)
	}
	now := n.cfg.Clock.NowMs()
	if n.claimNonce != "" && lease.Incarnation == n.claimForInc+1 && lease.Nonce == n.claimNonce {
		// An earlier attempt of this node's own claim committed (a lost reply, or
		// a late commit) and its read-back failed. It is this claim, not a
		// stranger's: adopt it rather than claim over it. The monotonic baseline
		// of that attempt is gone, so assume both clocks advanced together since:
		// the next gap is then real, never wrongly suspect.
		n.adopt(lease, lease.RenewedMs, n.cfg.Clock.MonoMs()-(now-lease.RenewedMs), n.claimG0)
		return ctx.Err()
	}
	if now <= lease.RenewedMs {
		return ctx.Err() // the host clock is behind the stored lease: wait for it
	}
	n.claim(ctx, lease, now)
	return ctx.Err()
}

// firstStartOrRefuse handles a missing lease (Start step 3).
func (n *Node) firstStartOrRefuse(ctx context.Context) error {
	// Each call gets its own timeout: a slow live_games scan must not starve the seed.
	rc, cancel := n.withTimeout(ctx)
	gaps, err := n.cfg.Store.ReadGaps(rc, n.cfg.Cluster)
	cancel()
	if err != nil {
		return ctx.Err()
	}
	rc, cancel = n.withTimeout(ctx)
	empty, err := n.cfg.LiveGamesEmpty(rc)
	cancel()
	if err != nil {
		n.alarm("live_games_unreadable", "cannot tell whether live games exist: %v", err)
		return ctx.Err()
	}
	if len(gaps) > 0 || !empty {
		n.alarm("first_start_refused", "no lease, but %d gaps and live games empty=%v: an operator must seed the lease", len(gaps), empty)
		return ctx.Err()
	}
	// A real first start: seed, then claim with no gap.
	rc, cancel = n.withTimeout(ctx)
	err = n.cfg.Store.SeedLease(rc, n.cfg.Cluster, n.cfg.NodeID, n.cfg.Clock.NowMs())
	cancel()
	if err != nil && !errors.Is(err, game.ErrLeaseExists) {
		return ctx.Err()
	}
	n.firstStart = true
	return ctx.Err()
}

// claim is Start step 5. It reuses its nonce while the stored lease is still the
// one the earlier attempt claimed, so a late commit of that attempt and this
// retry are the same claim.
func (n *Node) claim(ctx context.Context, lease game.Lease, t2 int64) {
	if n.claimNonce == "" || n.claimForInc != lease.Incarnation || n.claimForNonce != lease.Nonce {
		n.claimNonce, n.claimForInc, n.claimForNonce = n.cfg.NewNonce(), lease.Incarnation, lease.Nonce
	}
	r := game.Renewal{
		Cluster: n.cfg.Cluster, ExpectIncarnation: lease.Incarnation, ExpectNonce: lease.Nonce,
		Incarnation: lease.Incarnation + 1, Nonce: n.claimNonce, RenewedMs: t2, NodeID: n.cfg.NodeID,
	}
	g0 := int64(-1)
	if !n.firstStart || lease.Nonce != game.SeedNonce {
		// The node's downtime. A restart gap has no monotonic baseline, so it is
		// always real.
		r.Gap = &game.Gap{StartMs: lease.RenewedMs, EndMs: t2, Suspect: false}
		g0 = lease.RenewedMs
	}
	n.claimG0 = g0
	mono := n.cfg.Clock.MonoMs()
	wc, cancel := n.withTimeout(ctx)
	err := n.cfg.Store.Renew(wc, r)
	cancel()
	if err != nil && !n.landed(ctx, r.Incarnation, r.Nonce, t2) {
		return
	}
	n.adopt(game.Lease{Incarnation: r.Incarnation, Nonce: r.Nonce, EnabledAtMs: lease.EnabledAtMs}, t2, mono, g0)
	if r.Gap != nil {
		n.gaps[r.Gap.StartMs] = game.Gap{StartMs: r.Gap.StartMs, EndMs: r.Gap.EndMs, Incarnation: r.Incarnation, NodeID: n.cfg.NodeID}
	}
}

// adopt takes a committed claim as this node's own lease.
func (n *Node) adopt(l game.Lease, ack, mono, g0 int64) {
	n.claimed, n.inc, n.nonce = true, l.Incarnation, l.Nonce
	n.lastAck, n.lastMono, n.g0, n.enabledAt = ack, mono, g0, l.EnabledAtMs
	n.lastLeaseRead = ack
}

// landed reads the lease back after a failed or ambiguous write. It is true when
// the lease carries this node's own incarnation and nonce at exactly renewedMs:
// the transaction committed, gap included.
func (n *Node) landed(ctx context.Context, inc int64, nonce string, renewedMs int64) bool {
	rc, cancel := n.withTimeout(ctx)
	defer cancel()
	l, found, err := n.cfg.Store.ReadLease(rc, n.cfg.Cluster)
	return err == nil && found && l.Incarnation == inc && l.Nonce == nonce && l.RenewedMs == renewedMs
}

// loadGaps is Start step 6.
func (n *Node) loadGaps(ctx context.Context) error {
	rc, cancel := n.withTimeout(ctx)
	defer cancel()
	gaps, err := n.cfg.Store.ReadGaps(rc, n.cfg.Cluster)
	if err != nil {
		return ctx.Err()
	}
	for _, g := range gaps {
		n.gaps[g.StartMs] = g
	}
	n.started = true
	n.publish()
	return nil
}

func (n *Node) publish() {
	list := make([]game.Gap, 0, len(n.gaps))
	for _, g := range n.gaps {
		list = append(list, g)
	}
	credit, long := summarize(list, n.cfg.AbortMs)
	n.snap.Store(&Snapshot{
		RenewedMs: n.lastAck, Gaps: credit, LongRealStartMs: long,
		EnabledAtMs: n.enabledAt, Enabled: n.enabledAt != 0, Loaded: true,
		Ready: n.ready, Superseded: n.superseded,
	})
}

// Step makes one renewal attempt (section 4, Renewal). It is synchronous, so at
// most one is in flight. It returns ErrSuperseded when a newer process holds the
// lease.
func (n *Node) Step(ctx context.Context) error {
	if n.superseded {
		return ErrSuperseded
	}
	if !n.started {
		return n.TryStart(ctx)
	}
	if n.cfg.Clock.NowMs()-n.lastLeaseRead >= rereadEveryMs {
		// Before the stamp is read: a slow reread must not make the stamp older
		// than the send, which would eat the proof's S >= 2P + timeout budget.
		if err := n.reread(ctx); err != nil {
			return err
		}
	}
	now, mono := n.cfg.Clock.NowMs(), n.cfg.Clock.MonoMs()
	n.observePause(now)
	if now <= n.lastAck {
		return nil // a backward wall step: send nothing, the proof expires on its own
	}

	var gap *game.Gap
	switch {
	case !n.ready:
		if n.g0 >= 0 {
			gap = &game.Gap{StartMs: n.g0, EndMs: now, Suspect: false}
		}
	case now-n.lastAck >= n.cfg.StaleMs:
		// A gap once judged suspect stays suspect while it is extended: the
		// judgment must not depend on which attempt commits last, and doubt
		// credits the players and never aborts their game.
		suspect := (now-n.lastAck)-(mono-n.lastMono) > n.cfg.StaleMs
		if suspect {
			n.suspectStart[n.lastAck] = true
		}
		gap = &game.Gap{StartMs: n.lastAck, EndMs: now, Suspect: n.suspectStart[n.lastAck]}
	}
	r := game.Renewal{
		Cluster: n.cfg.Cluster, ExpectIncarnation: n.inc, ExpectNonce: n.nonce,
		Incarnation: n.inc, Nonce: n.nonce, RenewedMs: now, NodeID: n.cfg.NodeID, Gap: gap,
	}
	wc, cancel := n.withTimeout(ctx)
	err := n.cfg.Store.Renew(wc, r)
	cancel()
	if err == nil {
		n.committed(now, mono, gap)
		return nil
	}
	// Failure or an ambiguous answer: read the lease back (never the
	// cancellation reasons).
	rc, cancel := n.withTimeout(ctx)
	l, found, rerr := n.cfg.Store.ReadLease(rc, n.cfg.Cluster)
	cancel()
	switch {
	case rerr != nil || !found:
		return nil // nothing changes; the next period tries again
	case l.Incarnation != n.inc || l.Nonce != n.nonce:
		n.supersede(l)
		return ErrSuperseded
	case l.RenewedMs == now:
		n.committed(now, mono, gap) // the transaction committed, gap included
	}
	// Own nonce and any other stamp: it did not commit. A late commit of an
	// earlier attempt still passes the lease condition and its gap is extended
	// by the next attempt (same start).
	return nil
}

func (n *Node) committed(now, mono int64, gap *game.Gap) {
	prevLong := n.snap.Load().LongRealStartMs
	if gap != nil {
		n.gaps[gap.StartMs] = game.Gap{StartMs: gap.StartMs, EndMs: gap.EndMs, Suspect: gap.Suspect, Incarnation: n.inc, NodeID: n.cfg.NodeID}
		if gap.Suspect {
			n.alarm("suspect_gap", "a gap of %d ms with %d ms of monotonic time: a clock step or a VM freeze", gap.EndMs-gap.StartMs, mono-n.lastMono)
		}
	}
	n.lastAck, n.lastMono = now, mono
	becameReady := !n.ready && n.wantReady.Load()
	if becameReady {
		n.ready = true
	}
	n.publish() // the snapshot first, then the channel
	s := n.snap.Load()
	if becameReady || n.pausedObserved && s.Fresh(now, n.cfg.StaleMs) || s.LongRealStartMs > prevLong {
		n.pausedObserved = !s.Fresh(now, n.cfg.StaleMs)
		swap(&n.restored)
	}
}

// observePause closes Paused() once when the proof is gone.
func (n *Node) observePause(now int64) {
	if !n.snap.Load().Fresh(now, n.cfg.StaleMs) && !n.pausedObserved {
		n.pausedObserved = true
		swap(&n.paused)
	}
}

// reread is the 10 s lease read: it learns enabled_at_ms and finds a foreign
// nonce. A failed read changes nothing.
func (n *Node) reread(ctx context.Context) error {
	// Best effort: a failed read is not retried until the next interval, so a
	// slow store costs one timeout per 10 s and not one per renewal.
	n.lastLeaseRead = n.cfg.Clock.NowMs()
	rc, cancel := n.withTimeout(ctx)
	l, found, err := n.cfg.Store.ReadLease(rc, n.cfg.Cluster)
	cancel()
	if err != nil || !found {
		return nil
	}
	if l.Incarnation != n.inc || l.Nonce != n.nonce {
		n.supersede(l)
		return ErrSuperseded
	}
	if l.EnabledAtMs != n.enabledAt {
		n.enabledAt = l.EnabledAtMs
		n.publish()
	}
	return nil
}

func (n *Node) supersede(l game.Lease) {
	n.superseded = true
	n.alarm("superseded", "lease is now incarnation %d held by node %q", l.Incarnation, l.NodeID)
	n.publish()
}
