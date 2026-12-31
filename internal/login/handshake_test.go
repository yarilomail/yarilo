package login

import (
	"net"
	"sync/atomic"
	"testing"
)

// Only a RING-CHANGE down is a removal, with or without the seq; up, flush,
// vhosts, the ring-envelope form and a line with no backend are not (#3049).
func TestOnlyARingChangeDownIsARemoval(t *testing.T) {
	for _, tc := range []struct {
		line   string
		wantIP string
		want   bool
	}{
		{"RING-CHANGE\t10.0.0.5\tdown\timap\t7", "10.0.0.5", true},
		{"RING-CHANGE\t10.0.0.5\tdown\timap", "10.0.0.5", true},
		{"RING-CHANGE\t10.0.0.5\tup\timap\t7", "", false},
		{"RING-CHANGE\t10.0.0.5\tup\timap\t7\t10143\t100", "", false},
		{"RING-CHANGE\t10.0.0.5\tflush\timap", "", false},
		{"RING-CHANGE\t10.0.0.5\tvhosts\timap\t40", "", false},
		{"RING-CHANGE\t10.0.0.1\t9090\t3\t10.0.0.5\tdown\timap", "", false},
		{"RING-CHANGE\t\tdown\timap", "", false},
	} {
		ip, ok := ringDownIP(tc.line)
		if ip != tc.wantIP || ok != tc.want {
			t.Errorf("%q: %q, %v; want %q, %v", tc.line, ip, ok, tc.wantIP, tc.want)
		}
	}
}

type closeCount struct {
	net.Conn
	n *atomic.Int32
}

func (c closeCount) Close() error { c.n.Add(1); return nil }

// A removal closes the handshake on that backend once; a second down for the
// same backend does nothing, and one for another backend leaves it alone. A
// handshake not dialled yet learns the removal (#3049).
func TestARemovalClosesItsHandshakeOnce(t *testing.T) {
	s := &Server{}
	shutdownAtEnd(t, s)
	var closed atomic.Int32
	on := s.beginHandshake()
	pending := s.beginHandshake()
	if !on.attach(closeCount{n: &closed}, "10.0.0.5:10143") {
		t.Fatal("attached to a backend no one removed: refused")
	}
	if n := s.backendRemoved("10.0.0.6"); n != 0 || closed.Load() != 0 {
		t.Fatalf("a removal of another backend closed %d (%d)", n, closed.Load())
	}
	if n := s.backendRemoved("10.0.0.5"); n != 1 || closed.Load() != 1 {
		t.Fatalf("the removal closed %d (%d), want 1", n, closed.Load())
	}
	if n := s.backendRemoved("10.0.0.5"); n != 0 || closed.Load() != 1 {
		t.Fatalf("a second down closed %d (%d), want nothing", n, closed.Load())
	}
	if pending.attach(closeCount{n: &closed}, "10.0.0.5:10143") {
		t.Fatal("a handshake that learned the removal before its dial went on")
	}
	s.endHandshake(on)
	s.endHandshake(pending)
	if len(s.handshakes) != 0 {
		t.Fatalf("%d handshakes left", len(s.handshakes))
	}
}
