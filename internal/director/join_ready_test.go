package director

import (
	"net"
	"testing"
	"time"
)

// closedNow reports whether ch is closed at this moment.
func closedNow(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// A director with peers is ready once the join answer is merged, and a failed
// attempt does not count (#3140).
func TestADirectorIsReadyAfterItsFirstJoin(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	ln.Close()
	a, addrA := domainNode(t)
	ringLookup(a, "1", "u1@one.test")
	b, _ := domainNode(t)

	ready := b.ReadyAfterJoin(t.Context(), []string{dead, addrA}, time.Hour)
	if _, err := b.membership.pollSeed(t.Context(), dead); err == nil {
		t.Fatal("the dead seed answered")
	}
	if closedNow(b.membership.joined) || closedNow(ready) {
		t.Fatal("ready after a failed join")
	}
	if _, err := b.membership.pollSeed(t.Context(), addrA); err != nil {
		t.Fatalf("join: %v", err)
	}
	waitFor(t, 10*time.Second, func() bool { return closedNow(ready) })
	if len(b.domainDir.List()) != 1 {
		t.Error("ready without the domain placements of the ring")
	}
	// The seeds are polled again for as long as the director runs.
	if _, err := b.membership.pollSeed(t.Context(), addrA); err != nil {
		t.Fatalf("second poll: %v", err)
	}
}

// Without a join a director still becomes ready: at once when it has nothing to
// wait for, else when the wait ends.
func TestADirectorThatCannotJoinBecomesReady(t *testing.T) {
	for _, tc := range []struct {
		name  string
		seeds []string
		wait  time.Duration
		now   bool
	}{
		{"no peers", nil, time.Hour, true},
		{"the wait is off", []string{"127.0.0.1:1"}, 0, true},
		{"the wait ends", []string{"127.0.0.1:1"}, time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := domainNode(t)
			ready := s.ReadyAfterJoin(t.Context(), tc.seeds, tc.wait)
			if tc.now && !closedNow(ready) {
				t.Fatal("not ready at once")
			}
			waitFor(t, 10*time.Second, func() bool { return closedNow(ready) })
		})
	}
}
