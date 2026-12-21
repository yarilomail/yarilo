package loginproto

import (
	"net"
	"testing"
)

// A session handed a preamble's address sees it as the client, not the peer
// that carried the preamble.
func TestAPreambleConnFromAnAddressReportsIt(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close() //nolint:errcheck
	defer b.Close() //nolint:errcheck
	want := &net.TCPAddr{IP: net.ParseIP("203.0.113.5")}
	pc := NewPreambleConnFrom(a, "u@x", "/h", "sid", want)
	if pc.RemoteAddr() != want || pc.Username != "u@x" || pc.SessionID != "sid" {
		t.Fatalf("RemoteAddr %v, user %q, session %q", pc.RemoteAddr(), pc.Username, pc.SessionID)
	}
}
