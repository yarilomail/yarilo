package director

import (
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/cluster/ring"
)

// A removal tells every login client RING-CHANGE down before it kicks the
// sessions on that backend, a login with no session there included, both on
// the replica that removed the backend and on one the removal reached by
// gossip; a peer connection gets no plain line (#3049).
func TestARemovalTellsEveryLoginBeforeTheKicks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove func(s *Server)
	}{
		{"the replica that removes it", func(s *Server) { s.removeBackend("10.0.0.5", 0, nil) }},
		{"a replica the removal reaches by gossip", func(s *Server) {
			applyRingChangeFields(s, []string{"10.0.0.5", "down", "a", "7"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewWithOptions(testOptions(Options{AntiEntropyInterval: -1}))
			s.ring.AddBackend(&ring.Backend{IP: "10.0.0.5", Port: 10143, Tag: "a", Up: true, Vhosts: 100})
			s.ring.AddBackend(&ring.Backend{IP: "10.0.0.6", Port: 10143, Tag: "a", Up: true, Vhosts: 100})

			withSession := &recordConn{lines: make(chan string, 8)}
			noSession := &recordConn{lines: make(chan string, 8)}
			peer := &recordConn{lines: make(chan string, 8)}
			cs := &client{conn: withSession}
			s.addClient(cs)
			s.addClient(&client{conn: noSession})
			s.addClient(&client{conn: peer, isPeer: true})
			s.sessRecMu.Lock()
			s.sessByBE["10.0.0.5"] = map[string]bool{"sid1": true}
			s.sessById["sid1"] = &sessionRec{id: "sid1", user: "u", backend: "10.0.0.5", proto: "imap", cl: cs}
			s.sessRecMu.Unlock()

			tc.remove(s)

			read := func(c *recordConn) []string {
				var got []string
				for {
					select {
					case l := <-c.lines:
						got = append(got, strings.TrimRight(l, "\n"))
					default:
						return got
					}
				}
			}
			const down = "RING-CHANGE\t10.0.0.5\tdown\ta\t"
			got := read(withSession)
			if len(got) < 2 || !strings.HasPrefix(got[0], down) || !strings.HasPrefix(got[1], "USER-KICKED\tu\t") {
				t.Errorf("the login with a session got %q, want RING-CHANGE down then its kick", got)
			}
			if got := read(noSession); len(got) != 1 || !strings.HasPrefix(got[0], down) {
				t.Errorf("the login with no session got %q, want RING-CHANGE down alone", got)
			}
			for _, l := range read(peer) {
				if strings.HasPrefix(l, down) {
					t.Errorf("a peer got the plain line %q", l)
				}
			}
		})
	}
}
