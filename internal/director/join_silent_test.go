package director

import (
	"context"
	"net"
	"testing"
	"time"
)

// silentPeer accepts connections and never answers.
func silentPeer(t *testing.T) string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		var held []net.Conn
		for {
			c, err := ln.Accept()
			if err != nil {
				for _, c := range held {
					c.Close()
				}
				return
			}
			held = append(held, c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}

// A peer that does not answer holds up the join through no other, whether both
// are addresses of one seed name or seeds of their own (#3142).
func TestASilentPeerDoesNotHoldUpTheJoin(t *testing.T) {
	silent := silentPeer(t)
	_, live := domainNode(t)
	for _, tc := range []struct {
		name  string
		seeds []string
		names map[string][]string
	}{
		{"addresses of one name", []string{"ring:9102"}, map[string][]string{"ring": {silent, live}}},
		{"two seeds", []string{silent, live}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := startRingNodeWith(t, "domain-join", nil, 3, -1, func(o *Options) {
				o.Times.PeerDialTimeout = time.Hour // the silent peer is never given up
			})
			s.membership.resolveHost = func(_ context.Context, host string) ([]string, error) { return tc.names[host], nil }
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go s.membership.joinLoop(ctx, tc.seeds)
			waitFor(t, 10*time.Second, func() bool { return closedNow(s.membership.joined) })
			if n := len(s.membership.Members()); n < 2 {
				t.Errorf("joined with %d members", n)
			}
		})
	}
}

// A peer that accepts and says nothing is given up, so the seeds are polled
// again after it.
func TestASilentPeerIsGivenUp(t *testing.T) {
	s, _ := startRingNodeWith(t, "domain-join", nil, 3, -1, func(o *Options) {
		o.Times.PeerDialTimeout = 20 * time.Millisecond
	})
	done := make(chan error, 1)
	silent := silentPeer(t)
	go func() { done <- s.membership.pollSeed(t.Context(), silent) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a silent peer counts as a join")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waits for the silent peer")
	}
}

// deadlineConn counts the reads and the times a read deadline was set.
type deadlineConn struct {
	net.Conn
	reads, set int
}

func (c *deadlineConn) Read(p []byte) (int, error)      { c.reads++; return len(p), nil }
func (c *deadlineConn) SetReadDeadline(time.Time) error { c.set++; return nil }

// Each read has its own time, so a long snapshot is not cut while it comes.
func TestEachReadOfAJoinHasItsOwnTime(t *testing.T) {
	c := &deadlineConn{}
	r := stallReader{c, time.Second}
	for range 3 {
		if _, err := r.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
	}
	if c.reads != 3 || c.set != 3 {
		t.Errorf("%d reads with %d deadlines, want 3 and 3", c.reads, c.set)
	}
}
