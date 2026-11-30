package transport

import (
	"context"
	"testing"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
)

// GS-9 step 4 (3b): the pause notice (SERVICE_STATUS, wire v1.4).

func statuses(t *testing.T, c *fakeConn) []codec.ServiceStatusPayload {
	t.Helper()
	var out []codec.ServiceStatusPayload
	for _, m := range c.sent(t) {
		if m.Type == codec.SMServiceStatus {
			out = append(out, *m.ServiceStatus)
		}
	}
	return out
}

func authed(t *testing.T, h *harness, user string) *fakeConn {
	t.Helper()
	c := newFakeConn()
	h.handle(context.Background(), c)
	c.feedClient(t, codec.ClientMsg{Type: codec.CMAuthenticate, Authenticate: &codec.AuthenticatePayload{Token: user}})
	return c
}

func fastNotice(h *harness) { h.srv.noticeEvery = 10 * time.Millisecond }

func waitStatus(t *testing.T, c *fakeConn, n int, what string) {
	t.Helper()
	waitUntil(t, 2*time.Second, what, func() bool { return len(statuses(t, c)) >= n })
}

// A pause is announced once, with the last renewal time, to every authenticated
// connection and to nothing else.
func TestAPauseIsAnnouncedOnceToEveryAuthenticatedConnection(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	svc := h.withProof(true)
	ctx := context.Background()
	ca, cb, _, _, _ := pair(t, h, ctx, "alice", "bob")
	cc := authed(t, h, "carol") // authenticated, no game
	stranger := newFakeConn()   // connected, never authenticated
	h.handle(ctx, stranger)
	time.Sleep(60 * time.Millisecond)
	if n := len(statuses(t, ca)); n != 0 {
		t.Fatalf("a notice before any pause: %d", n)
	}
	want := h.srv.reg.clockNow().UnixMilli()
	svc.lapse()
	for _, c := range []*fakeConn{ca, cb, cc} {
		waitStatus(t, c, 1, "the pause notice")
	}
	time.Sleep(200 * time.Millisecond) // many polls of the watcher
	for i, c := range []*fakeConn{ca, cb, cc} {
		got := statuses(t, c)
		if len(got) != 1 || !got[0].Paused || got[0].SinceMs != uint64(want) {
			t.Fatalf("conn %d: %+v, want one paused:true since %d", i, got, want)
		}
	}
	if n := len(statuses(t, stranger)); n != 0 {
		t.Fatalf("an unauthenticated connection got %d notices", n)
	}
}

// On restoration every seated game gets its STATE first, then paused:false.
func TestARestorationSendsStateThenResumed(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	svc := h.withProof(true)
	ctx := context.Background()
	ca, cb, _, _, _ := pair(t, h, ctx, "alice", "bob")
	svc.lapse()
	waitStatus(t, ca, 1, "the pause notice")
	statesBefore := count(t, ca, codec.SMState)
	svc.restore()
	waitStatus(t, ca, 2, "the resumed notice")
	waitStatus(t, cb, 2, "the resumed notice")
	for name, c := range map[string]*fakeConn{"a": ca, "b": cb} {
		resumed, lastState := -1, -1
		for i, m := range c.sent(t) {
			if m.Type == codec.SMServiceStatus && !m.ServiceStatus.Paused {
				resumed = i
				if m.ServiceStatus.SinceMs != 0 {
					t.Fatalf("%s: paused:false carries since_ms %d", name, m.ServiceStatus.SinceMs)
				}
			}
			if m.Type == codec.SMState {
				lastState = i
			}
		}
		if resumed < 0 || lastState < 0 || lastState > resumed {
			t.Fatalf("%s: last STATE at %d, paused:false at %d: want STATE first", name, lastState, resumed)
		}
	}
	if n := count(t, ca, codec.SMState); n != statesBefore+1 {
		t.Fatalf("%d STATEs, want exactly one for the restoration (had %d)", n, statesBefore)
	}
}

// A connection that authenticates during a pause hears it before its STATE, and
// the restoration then tells it paused:false.
func TestAConnectionAuthenticatingDuringAPauseHearsItFirst(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	svc := h.withProof(true)
	ctx := context.Background()
	ca, _, _, _, _ := pair(t, h, ctx, "alice", "bob")
	svc.lapse()
	waitStatus(t, ca, 1, "the pause notice")
	late := authed(t, h, "alice") // alice is seated: AUTHENTICATE pushes her STATE
	waitUntil(t, 2*time.Second, "the late STATE", func() bool { return count(t, late, codec.SMState) >= 1 })
	msgs := late.sent(t)
	if msgs[0].Type != codec.SMServiceStatus || !msgs[0].ServiceStatus.Paused {
		t.Fatalf("first frame = %+v, want SERVICE_STATUS paused:true", msgs[0])
	}
	svc.restore()
	waitStatus(t, late, 2, "paused:false on the late connection")
	if s := statuses(t, late); len(s) != 2 || s[1].Paused {
		t.Fatalf("statuses = %+v", s)
	}
}

// If the proof lapses again while the restoration's STATEs go out, clients are
// not told the service is back.
func TestARelapseDuringRestorationDoesNotSayResumed(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	svc := h.withProof(true)
	ctx := context.Background()
	ca, _, _, _, _ := pair(t, h, ctx, "alice", "bob")
	svc.lapse()
	waitStatus(t, ca, 1, "the pause notice")
	fired := make(chan struct{})
	once := false
	h.srv.noticeAfterStates = func() {
		if !once {
			once = true
			svc.lapse()
			close(fired)
		}
	}
	svc.restore()
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("the restoration never ran")
	}
	time.Sleep(150 * time.Millisecond)
	if s := statuses(t, ca); len(s) != 1 {
		t.Fatalf("statuses = %+v, want only the pause", s)
	}
	svc.restore()
	waitStatus(t, ca, 2, "paused:false after the second restoration")
	if s := statuses(t, ca); s[1].Paused {
		t.Fatalf("statuses = %+v", s)
	}
}

// With no service (the switch off) nothing is ever sent, even if the watcher
// runs: its poll finds no service and does nothing.
func TestNoNoticeWithoutAService(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	h.srv.startNotice() // SetService never starts it without a service; force it
	ctx := context.Background()
	ca, _, _, _, _ := pair(t, h, ctx, "alice", "bob")
	time.Sleep(150 * time.Millisecond)
	if n := len(statuses(t, ca)); n != 0 {
		t.Fatalf("%d notices with the switch off", n)
	}
}

// The restoration's STATEs are paced: N games take about (N-1)/R, so paused:false
// cannot arrive before the last of them.
func TestRestorationStatesArePaced(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	h.srv.abortRate = 10 // a slot every 100 ms
	h.srv.now = time.Now // the bucket reads the server clock; the test fake never advances
	svc := h.withProof(true)
	ctx := context.Background()
	ca, _, _, _, _ := pair(t, h, ctx, "a1", "b1")
	pair(t, h, ctx, "a2", "b2")
	pair(t, h, ctx, "a3", "b3")
	svc.lapse()
	waitStatus(t, ca, 1, "the pause notice")
	start := time.Now()
	svc.restore()
	waitStatus(t, ca, 2, "paused:false")
	// The first slot is free, so three games span two 100 ms gaps; unpaced the
	// whole restoration takes a few ms.
	if d := time.Since(start); d < 180*time.Millisecond {
		t.Fatalf("paused:false after %v: three games at 10/s need at least ~200 ms", d)
	}
}

// Review of #255: a game built while the restoration's STATEs go out is not in
// the list taken at the start; a second pass still sends it its STATE before
// paused:false.
func TestAGameBuiltDuringRestorationStillGetsItsState(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	svc := h.withProof(true)
	ctx := context.Background()
	pair(t, h, ctx, "alice", "bob")
	svc.lapse()
	lateCh := make(chan *fakeConn, 1)
	once := false
	h.srv.noticeAfterPass = func(pass int) {
		if !once {
			once = true
			c, _, _, _, _ := pair(t, h, ctx, "carol", "dave")
			lateCh <- c
		}
	}
	// The watcher must have announced the pause before the hook builds a game.
	waitUntil(t, 2*time.Second, "the pause to be announced", func() bool {
		h.srv.notice.mu.Lock()
		defer h.srv.notice.mu.Unlock()
		return h.srv.notice.paused
	})
	svc.restore()
	var late *fakeConn
	select {
	case late = <-lateCh:
	case <-time.After(3 * time.Second):
		t.Fatal("the restoration never built the late game")
	}
	waitStatus(t, late, 2, "the late game's client to hear paused:false")
	resumed, state := -1, -1
	for i, m := range late.sent(t) {
		if m.Type == codec.SMServiceStatus && !m.ServiceStatus.Paused {
			resumed = i
		}
		if m.Type == codec.SMState {
			state = i
		}
	}
	if state < 0 || state > resumed {
		t.Fatalf("late game: STATE at %d, paused:false at %d: want a STATE first", state, resumed)
	}
}

// Review of #255: the STATE pushes share one budget; when it is spent the rest
// are skipped and paused:false still goes out.
func TestARestorationBudgetStillEndsWithResumed(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	h.srv.abortRate = 10 // a slot every 100 ms: three games would take ~200 ms
	h.srv.now = time.Now
	h.srv.noticeBudget = 120 * time.Millisecond
	svc := h.withProof(true)
	ctx := context.Background()
	ca, _, _, _, _ := pair(t, h, ctx, "a1", "b1")
	pair(t, h, ctx, "a2", "b2")
	pair(t, h, ctx, "a3", "b3")
	svc.lapse()
	waitStatus(t, ca, 1, "the pause notice")
	start := time.Now()
	svc.restore()
	waitStatus(t, ca, 2, "paused:false despite the spent budget")
	if d := time.Since(start); d > 190*time.Millisecond {
		t.Fatalf("paused:false after %v: the 120 ms budget should have cut the pushes short", d)
	}
}

// SetService is a once-only call (the watcher reads the source without a lock).
func TestSetServiceTwicePanics(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.withProof(true)
	defer func() {
		if recover() == nil {
			t.Fatal("a second SetService must panic")
		}
	}()
	h.srv.SetService(newFakeProof(h.srv.reg.clockNow, true))
}

// A pause that ends between two polls is never announced (documented limit).
func TestAPauseShorterThanOnePollIsNotAnnounced(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	h.srv.noticeEvery = 300 * time.Millisecond
	svc := h.withProof(true)
	ctx := context.Background()
	ca, _, _, _, _ := pair(t, h, ctx, "alice", "bob")
	svc.lapse()
	svc.restore()
	time.Sleep(700 * time.Millisecond)
	if n := len(statuses(t, ca)); n != 0 {
		t.Fatalf("%d notices for a pause shorter than one poll", n)
	}
}

// holdLogin makes the login of user stop right after its connection registered
// (before its pause notice) until release is called.
func holdLogin(h *harness, user string) (reached <-chan struct{}, release func()) {
	r, gate := make(chan struct{}), make(chan struct{})
	h.srv.afterRegister = func(uid string) {
		if uid == user {
			close(r)
			<-gate
		}
	}
	return r, func() { close(gate) }
}

func waitReached(t *testing.T, reached <-chan struct{}) {
	t.Helper()
	select {
	case <-reached:
	case <-time.After(2 * time.Second):
		t.Fatal("the login never reached the hold point")
	}
}

// Review of #255, login racing the pause flip: a connection that registered
// before the watcher announced the pause hears it from the watcher and may hear
// it again from its own login. Never anything but paused:true.
func TestALoginRacingThePauseOnlyEverHearsPaused(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	svc := h.withProof(true)
	reached, release := holdLogin(h, "late")
	late := authed(t, h, "late")
	waitReached(t, reached)
	svc.lapse()
	waitStatus(t, late, 1, "the watcher's announcement on a registered connection")
	release()
	time.Sleep(100 * time.Millisecond)
	got := statuses(t, late)
	if len(got) < 1 || len(got) > 2 {
		t.Fatalf("statuses = %+v, want one or two paused:true", got)
	}
	for _, s := range got {
		if !s.Paused {
			t.Fatalf("statuses = %+v: a paused:false in a pause", got)
		}
	}
}

// Review of #255, login racing the restoration flip: a connection that
// registered during a pause and is still between register and its own notice
// when the service comes back must never hear paused:true after paused:false.
func TestALoginRacingTheRestorationNeverHearsPausedAfterResumed(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	svc := h.withProof(true)
	ctx := context.Background()
	ca, _, _, _, _ := pair(t, h, ctx, "alice", "bob")
	svc.lapse()
	waitStatus(t, ca, 1, "the pause notice")
	reached, release := holdLogin(h, "late")
	late := authed(t, h, "late")
	waitReached(t, reached)
	svc.restore()
	waitStatus(t, ca, 2, "paused:false")
	waitStatus(t, late, 1, "paused:false on the held connection")
	release()
	time.Sleep(100 * time.Millisecond)
	resumed := false
	for _, s := range statuses(t, late) {
		if !s.Paused {
			resumed = true
		} else if resumed {
			t.Fatalf("statuses = %+v: paused:true after paused:false", statuses(t, late))
		}
	}
	if !resumed {
		t.Fatal("the held connection never heard paused:false")
	}
}

// Review of #255: a registered session that cannot give its STATE (here its
// actor has stopped) is skipped; the other games and paused:false still go out.
func TestARestorationSkipsAGameWhoseStateCannotBeRead(t *testing.T) {
	h := newHarness(t)
	defer h.cancel()
	fastNotice(h)
	svc := h.withProof(true)
	ctx := context.Background()
	ca, _, gameA, _, _ := pair(t, h, ctx, "a1", "b1")
	cc, _, _, _, _ := pair(t, h, ctx, "a2", "b2")
	svc.lapse()
	waitStatus(t, ca, 1, "the pause notice")
	skipped := make(chan string, 4)
	h.srv.noticeSkipped = func(gid string) { skipped <- gid }
	h.srv.reg.mu.Lock()
	h.srv.reg.sessions[gameA].cancel() // stop the actor; the entry stays registered
	h.srv.reg.mu.Unlock()
	statesBefore := count(t, cc, codec.SMState)
	svc.restore()
	select {
	case gid := <-skipped:
		if gid != gameA {
			t.Fatalf("skipped %s, want %s", gid, gameA)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the stopped game was never skipped")
	}
	waitStatus(t, ca, 2, "paused:false despite the skipped game")
	waitStatus(t, cc, 2, "paused:false on the other game")
	if n := count(t, cc, codec.SMState); n != statesBefore+1 {
		t.Fatalf("the healthy game got %d STATEs, want %d", n, statesBefore+1)
	}
}
