package login

import (
	"errors"
	"net"
	"sync"
)

// errBackendRemoved ends a backend handshake whose backend the director
// removed: a RING-CHANGE down push named it (#3049).
var errBackendRemoved = errors.New("login: the director removed the backend during the handshake")

// handshake is a login from its director LOOKUP to the backend's greeting. A
// RING-CHANGE down push closes its connection to that backend, and one that
// comes before the dial, the LOOKUP answer included, keeps it from dialling
// there: the login looks up again instead of waiting out login_proxy_timeout.
type handshake struct {
	mu      sync.Mutex
	ip      string
	conn    net.Conn
	removed map[string]bool // backends removed since the handshake began
}

// beginHandshake registers a handshake; it is registered before its LOOKUP,
// so no removal between the LOOKUP's answer and the dial is missed.
func (s *Server) beginHandshake() *handshake {
	h := &handshake{}
	s.hsMu.Lock()
	if s.handshakes == nil {
		s.handshakes = map[*handshake]struct{}{}
	}
	s.handshakes[h] = struct{}{}
	s.hsMu.Unlock()
	return h
}

func (s *Server) endHandshake(h *handshake) {
	s.hsMu.Lock()
	delete(s.handshakes, h)
	s.hsMu.Unlock()
}

// attach gives the handshake the connection a dial to addr made, and says
// whether it goes on: false when the director removed that backend first.
func (h *handshake) attach(conn net.Conn, addr string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ip, h.conn = hostOf(addr), conn
	return !h.removed[h.ip]
}

// detach forgets the connection of an attempt that ended.
func (h *handshake) detach() {
	h.mu.Lock()
	h.ip, h.conn = "", nil
	h.mu.Unlock()
}

func (h *handshake) wasRemoved(addr string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.removed[hostOf(addr)]
}

// backendRemoved takes a RING-CHANGE down push: every handshake learns the
// removal, and one on that backend has its connection closed. A second push
// for the same backend changes nothing. It says how many it closed.
func (s *Server) backendRemoved(ip string) int {
	s.hsMu.Lock()
	list := make([]*handshake, 0, len(s.handshakes))
	for h := range s.handshakes {
		list = append(list, h)
	}
	s.hsMu.Unlock()
	closed := 0
	for _, h := range list {
		h.mu.Lock()
		if h.removed[ip] {
			h.mu.Unlock()
			continue
		}
		if h.removed == nil {
			h.removed = map[string]bool{}
		}
		h.removed[ip] = true
		if h.ip == ip && h.conn != nil {
			h.conn.Close() //nolint:errcheck
			closed++
		}
		h.mu.Unlock()
	}
	return closed
}

func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}
