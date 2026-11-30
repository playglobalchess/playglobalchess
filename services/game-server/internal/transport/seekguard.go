package transport

import (
	"context"
	"log"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/matchmaking"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/session"
)

// GS-5 3.5 (#105): a SEEK is refused while the user is engaged in a live game,
// and a user has one pending seek. Both follow Lichess (RoundGame
// isMyTurnOrJustMoved, LobbySyncActor AddHook).

// engagedWindow is how long after the last move a game still counts as engaged
// for the player who is NOT on the move. Lichess uses 15 s.
const engagedWindow = 15 * time.Second

// cancelTimeout bounds one pool Cancel made on a connection's teardown path,
// where no request context is left.
const cancelTimeout = 2 * time.Second

// snapshotTimeout bounds one game's state read in the SEEK check, so a stuck
// session cannot hold a SEEK for as long as its connection lives.
const snapshotTimeout = 5 * time.Second

// pendingSeek is a user's one waiting seek, and the connection that made it.
type pendingSeek struct {
	poolID string
	seekID string
	st     *connState
}

// snapshotEngaged reports whether a seated player is engaged in the game the
// snapshot shows. It never reads the transport clock: the snapshot's own ServerT
// is the "now", so a test drives it with the session's clock.
func snapshotEngaged(snap session.Snapshot, gameID string, seat uint8) bool {
	if snap.Ended {
		return false
	}
	if snap.Turn == seat {
		return true
	}
	last := snap.LastChangeTS
	if !snap.ClockStartedSet {
		last = game.GameCreatedMs(gameID)
	}
	if last == 0 {
		return true // no usable time (a legacy id): fail closed
	}
	age := snap.ServerT.UnixMilli() - int64(last)
	return age < engagedWindow.Milliseconds() // a stamp in the future (age < 0) is recent
}

// engagedGame looks for a live game the user is engaged in. It reads the games
// this node has for the user (userGames), which is complete for an authenticated
// user: a login whose index lookup fails is refused (GS-8 4.4). A session that
// cannot be read while still registered is an error, so the caller fails closed.
func (s *Server) engagedGame(ctx context.Context, uid string) (string, bool, error) {
	s.userMu.Lock()
	games := make(map[string]uint8, len(s.userGames[uid]))
	for gid, seat := range s.userGames[uid] {
		games[gid] = seat
	}
	s.userMu.Unlock()
	for gid, seat := range games {
		sess, ok := s.reg.Get(gid)
		if !ok {
			continue // the game ended or left this node
		}
		rctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
		snap, err := sess.StateSnapshot(rctx)
		cancel()
		if err != nil {
			select {
			case <-sess.Closed():
				continue // a stopped session is not a live game, even before its drop
			default:
			}
			if _, still := s.reg.Get(gid); !still {
				continue // dropped while we asked
			}
			return gid, false, err
		}
		if snapshotEngaged(snap, gid, seat) {
			return gid, true, nil
		}
	}
	return "", false, nil
}

// swapPending records p as the user's pending seek and returns the one it
// replaces, if any.
func (s *Server) swapPending(uid string, p pendingSeek) (pendingSeek, bool) {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	old, had := s.pendingSeeks[uid]
	s.pendingSeeks[uid] = p
	return old, had
}

// isPending reports whether seekID is still the user's pending seek.
func (s *Server) isPending(uid, seekID string) bool {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	return s.pendingSeeks[uid].seekID == seekID
}

// clearPending drops the user's record if it is still seekID.
func (s *Server) clearPending(uid, seekID string) {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	if p, ok := s.pendingSeeks[uid]; ok && p.seekID == seekID {
		delete(s.pendingSeeks, uid)
	}
}

// clearMatched drops the records of the users in a match. The seek that made the
// match is already out of the pool. Any OTHER pending seek of a matched user (a
// replacement that raced the pairing) is withdrawn too: the user now has a game,
// and that seek could pair them into a second one.
func (s *Server) clearMatched(m matchmaking.Match) {
	for uid, matchedSeek := range m.SeekIDs {
		s.userMu.Lock()
		p, had := s.pendingSeeks[uid]
		if had {
			delete(s.pendingSeeks, uid)
		}
		s.userMu.Unlock()
		if had && p.seekID != matchedSeek {
			_ = s.cancelSeek(p)
		}
	}
}

// cancelSeek withdraws one seek from the pool on its own bounded context, never
// the caller's: a request context ends when the connection closes, which is
// exactly when a cancel must still go through. A failure is logged and returned;
// the seek then lapses with its pool TTL, and a self-pair is impossible (#227).
func (s *Server) cancelSeek(p pendingSeek) error {
	ctx, cancel := context.WithTimeout(context.Background(), cancelTimeout)
	defer cancel()
	err := s.mm.CancelSeek(ctx, p.poolID, p.seekID)
	if err != nil {
		log.Printf("transport: cancel seek %s: %v", p.seekID, err)
	}
	return err
}

// cancelPendingOf withdraws the user's pending seek when this connection made it
// and is closing. A seek made on another connection is left alone.
func (s *Server) cancelPendingOf(st *connState) {
	if st.userID == "" || s.mm == nil {
		return
	}
	s.userMu.Lock()
	p, ok := s.pendingSeeks[st.userID]
	if ok && p.st == st {
		delete(s.pendingSeeks, st.userID)
	} else {
		ok = false
	}
	s.userMu.Unlock()
	if !ok {
		return
	}
	// Off the close path: an unreachable pool must not hold the socket open.
	go func() { _ = s.cancelSeek(p) }()
}
