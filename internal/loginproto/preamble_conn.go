package loginproto

import (
	"bufio"
	"net"
)

// NewPreambleConn returns c as a session sees it after a verified preamble line
// for username: what a listener hands over, for session tests outside this package.
func NewPreambleConn(c net.Conn, username, home, sessionID string) *PreambleConn {
	return &PreambleConn{Conn: c, Username: username, Home: home, SessionID: sessionID,
		realAddr: c.RemoteAddr(), br: bufio.NewReader(c)}
}

// NewMuxPreambleConn is NewPreambleConn for a login pod that took the
// multiplexed stream: every write is framed.
func NewMuxPreambleConn(c net.Conn, username, home, sessionID string) *PreambleConn {
	pc := NewPreambleConn(c, username, home, sessionID)
	pc.mux = &muxWriter{w: c}
	return pc
}

// NewPreambleConnFrom is NewPreambleConn for a preamble that named the
// client's address: the session sees addr as the client, as a listener hands
// it over.
func NewPreambleConnFrom(c net.Conn, username, home, sessionID string, addr net.Addr) *PreambleConn {
	pc := NewPreambleConn(c, username, home, sessionID)
	pc.realAddr = addr
	return pc
}

// NewResumePreambleConn is NewMuxPreambleConn for a login pod that asks for
// snapshots (SNAP) and, with resume set, opens the session from one.
func NewResumePreambleConn(c net.Conn, username, home, sessionID string, resume []byte, cont *FetchCont) *PreambleConn {
	pc := NewMuxPreambleConn(c, username, home, sessionID)
	pc.Snap, pc.Resume, pc.Cont = true, resume, cont
	return pc
}
