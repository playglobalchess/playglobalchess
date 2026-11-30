package transport

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
)

// notice.go: the pause notice of GS-9 section 7 (wire v1.4, SERVICE_STATUS).
//
// A watcher polls the service proof every noticeEvery (P). "Paused" means "no
// fresh proof now" (proofLapsed): it also covers a backward wall step and a node
// that is not Ready. Frames sent:
//   - pause: SERVICE_STATUS{paused:true, since_ms:RenewedMs} to every
//     authenticated connection, once per pause;
//   - restoration, in this order: a STATE for every live game (paced), then
//     SERVICE_STATUS{paused:false, since_ms:0};
//   - a connection that authenticates during a pause gets paused:true before
//     its own STATE.
//
// notice.mu orders every status frame: the flag, the frame and the connection
// list change together, so a connection never sees paused:false before a
// paused:true it should have seen, and never a stale paused:true after the
// paused:false. A send is a queue write (pump.go Write never blocks), so holding
// the lock across the fan-out is cheap. STATE pushes are NOT under the lock: a
// slow session must not stall every login.

const (
	defaultNoticeEvery = 500 * time.Millisecond // P
	// noticeStateTimeout bounds one game's STATE read during a restoration.
	noticeStateTimeout = 2 * time.Second
	// defaultNoticeBudget bounds all of one restoration's STATE pushes: twice the
	// wake window, so an evenly paced 6,000 games (30 s at R=200) fit.
	defaultNoticeBudget = 2 * wakeWindowMax
	// maxNoticePasses bounds how often the live list is read again.
	maxNoticePasses = 3
)

// noticeState is the node's view of the pause the clients were told about.
type noticeState struct {
	mu      sync.Mutex
	paused  bool  // clients were told paused:true and not yet paused:false
	sinceMs int64 // the since_ms of that paused:true
}

// startNotice runs the watcher once for this server. It needs a service; with
// none (the switch off) nothing is ever sent.
func (s *Server) startNotice() {
	s.noticeOnce.Do(func() {
		every := s.noticeEvery
		if every <= 0 {
			every = defaultNoticeEvery
		}
		ctx := s.reg.rootCtx
		go func() {
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					s.noticeStep(ctx)
				}
			}
		}()
	})
}

// lapsedSnap reports whether the switch is on and there is no fresh proof now,
// with the snapshot it judged.
func (s *Server) lapsedSnap() (bool, *service.Snapshot) {
	src := s.reg.service
	if src == nil {
		return false, nil
	}
	snap := src.Snapshot()
	return snap.Required() && !snap.Fresh(s.reg.clockNow().UnixMilli(), src.StaleMs()), snap
}

// allConns returns every authenticated connection on this node. The slices in
// userConns are never changed after they are stored, so a copy of the map's
// values is enough.
func (s *Server) allConns() []Conn {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	var out []Conn
	for _, l := range s.userConns {
		out = append(out, l...)
	}
	return out
}

func statusMsg(paused bool, sinceMs int64) codec.ServerMsg {
	since := uint64(0)
	if paused && sinceMs > 0 {
		since = uint64(sinceMs)
	}
	return codec.ServerMsg{Type: codec.SMServiceStatus, ServiceStatus: &codec.ServiceStatusPayload{Paused: paused, SinceMs: since}}
}

// noticeStep is one poll of the watcher.
func (s *Server) noticeStep(ctx context.Context) {
	lapsed, snap := s.lapsedSnap()
	if snap == nil {
		return
	}
	s.notice.mu.Lock()
	told := s.notice.paused
	if lapsed && !told {
		s.notice.paused, s.notice.sinceMs = true, snap.RenewedMs
		log.Printf("transport: service paused since %d ms (0: unknown), clients told", snap.RenewedMs)
		msg := statusMsg(true, snap.RenewedMs)
		for _, c := range s.allConns() {
			s.send(ctx, c, msg)
		}
	}
	s.notice.mu.Unlock()
	if lapsed || !told {
		return
	}
	// The proof is back and the clients were told it was gone: a restoration.
	s.restoreNotice(ctx)
}

// restoreNotice pushes a STATE for every live game, paced, then tells every
// connection paused:false. If the proof lapses again meanwhile, the clients are
// left paused: the pause continues and they were already told.
//
// A game built while the pushes run (GS-8 adoption after Ready, a new match) is
// not in the list taken at the start, so the list is read again until a pass
// finds nothing new, at most maxNoticePasses times. The pushes share one budget:
// when it is spent the rest are skipped (their clients RESYNC) and paused:false
// still goes out, so stuck sessions cannot hold every client paused.
func (s *Server) restoreNotice(ctx context.Context) {
	budget := s.noticeBudget
	if budget <= 0 {
		budget = defaultNoticeBudget
	}
	pctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	b := newAbortBucket(s.abortRate, s.now)
	pushed := map[string]bool{}
	for pass := 0; pass < maxNoticePasses; pass++ {
		fresh := 0
		for _, gid := range s.reg.liveIDs() {
			if pushed[gid] {
				continue
			}
			pushed[gid] = true
			fresh++
			if !b.wait(pctx, nil) {
				break // budget spent or shutting down
			}
			sess, ok := s.reg.Get(gid)
			if !ok {
				continue
			}
			sctx, scancel := context.WithTimeout(pctx, noticeStateTimeout)
			snap, err := sess.StateSnapshot(sctx)
			scancel()
			if err != nil {
				if s.noticeSkipped != nil {
					s.noticeSkipped(gid)
				}
				continue // gone or stuck: its own ticker and the client's RESYNC cover it
			}
			s.broadcastState(ctx, gid, snap)
		}
		if s.noticeAfterPass != nil {
			s.noticeAfterPass(pass)
		}
		if fresh == 0 || pctx.Err() != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return // shutting down
	}
	if s.noticeAfterStates != nil {
		s.noticeAfterStates()
	}
	s.notice.mu.Lock()
	defer s.notice.mu.Unlock()
	if lapsed, _ := s.lapsedSnap(); lapsed {
		return
	}
	s.notice.paused, s.notice.sinceMs = false, 0
	msg := statusMsg(false, 0)
	for _, c := range s.allConns() {
		s.send(ctx, c, msg)
	}
	log.Printf("transport: service restored, clients told")
}

// noticeOnAuth is called right after a connection registered and before its
// STATE push: during a pause the connection learns it first.
func (s *Server) noticeOnAuth(ctx context.Context, c Conn) {
	if s.reg.service == nil {
		return
	}
	s.notice.mu.Lock()
	defer s.notice.mu.Unlock()
	if s.notice.paused {
		s.send(ctx, c, statusMsg(true, s.notice.sinceMs))
	}
}
