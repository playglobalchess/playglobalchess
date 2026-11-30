package transport

import (
	"context"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/codec"
)

// fanout.go: a user's frames go to every connection of that user (GS-5 Q-MM8,
// #105), as Lichess does. A seat and a user each hold an ordered list of
// connections, with no duplicates.

// maxConnsPerUser bounds how many connections one user may hold at once. Every
// frame of the user's game is written once per connection, so an unbounded count
// would multiply server work by whatever number of sockets a client opens. A
// login past the bound is refused with RATE_LIMITED; the connections already
// open are untouched.
const maxConnsPerUser = 8

// addConn returns list with c appended, unless it is already there. It copies,
// so a slice a sender took earlier is never changed under it.
func addConn(list []Conn, c Conn) []Conn {
	for _, x := range list {
		if x == c {
			return list
		}
	}
	out := make([]Conn, 0, len(list)+1)
	out = append(out, list...)
	return append(out, c)
}

// removeConn returns list without c. It copies, so a slice a sender took earlier
// is never changed under it.
func removeConn(list []Conn, c Conn) []Conn {
	for i, x := range list {
		if x == c {
			out := make([]Conn, 0, len(list)-1)
			out = append(out, list[:i]...)
			return append(out, list[i+1:]...)
		}
	}
	return list
}

// connsFor returns the connections seated at (gameID, seat). The slice is never
// changed after it is returned (addConn and removeConn build new ones).
func (s *Server) connsFor(gameID string, seat uint8) []Conn {
	sh := s.gt.shard(gameID)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e := sh.games[gameID]; e != nil {
		return e.conns[seat]
	}
	return nil
}

// sendSeat writes msg to every connection seated at (gameID, seat) and reports
// whether at least one write was accepted. A connection whose write fails is
// closed by its own pump, so it does not hold up the others.
func (s *Server) sendSeat(ctx context.Context, gameID string, seat uint8, msg codec.ServerMsg) bool {
	ok := false
	for _, c := range s.connsFor(gameID, seat) {
		if s.send(ctx, c, msg) {
			ok = true
		}
	}
	return ok
}

// userConnsOf returns the user's open connections on this node.
func (s *Server) userConnsOf(uid string) []Conn {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	return s.userConns[uid]
}

// sendUser writes msg to every connection of the user.
func (s *Server) sendUser(ctx context.Context, uid string, msg codec.ServerMsg) {
	for _, c := range s.userConnsOf(uid) {
		s.send(ctx, c, msg)
	}
}

// registerConn adds c to the user's connections. It refuses, adding nothing,
// when the user already holds maxConnsPerUser others.
func (s *Server) registerConn(uid string, c Conn) bool {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	cur := s.userConns[uid]
	for _, x := range cur {
		if x == c {
			return true
		}
	}
	if len(cur) >= maxConnsPerUser {
		return false
	}
	s.userConns[uid] = append(append([]Conn(nil), cur...), c)
	return true
}

// connsFull reports whether the user is already at the connection bound.
func (s *Server) connsFull(uid string) bool {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	return len(s.userConns[uid]) >= maxConnsPerUser
}
