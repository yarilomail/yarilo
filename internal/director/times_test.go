package director

import (
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/cluster/ring"
)

// A server is not built with a bound missing: the director has no value of
// its own for any of them, so a missing one is named, not replaced.
func TestANewServerRefusesAMissingTimeBound(t *testing.T) {
	names := reflect.TypeFor[Times]().NumField()
	for i := range names {
		name := reflect.TypeFor[Times]().Field(i).Name
		t.Run(name, func(t *testing.T) {
			o := testOptions(Options{})
			reflect.ValueOf(&o.Times).Elem().Field(i).SetInt(0)
			defer func() {
				r := recover()
				if r == nil || !strings.Contains(r.(error).Error(), name) {
					t.Errorf("Times.%s left at 0: recovered %v, want a refusal naming it", name, r)
				}
			}()
			NewWithOptions(o)
		})
	}
}

// The peer ring fetch gives up at Times.PeerFetchTimeout.
func TestThePeerFetchEndsAtItsTimeout(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer ts.Close()
	defer close(release)
	s := &Server{apiToken: "x", opts: testOptions(Options{Times: Times{PeerFetchTimeout: 100 * time.Millisecond}})}
	start := time.Now()
	if _, err := s.fetchPeerRing(ts.URL[len("http://"):]); err == nil {
		t.Fatal("a peer that never answers gave no error")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the fetch took %v with a 100ms timeout", took)
	}
}

// A ring line to a peer that reads nothing is cut off at
// Times.PeerWriteDeadline.
func TestARingLineEndsAtThePeerWriteDeadline(t *testing.T) {
	srv := NewWithOptions(testOptions(Options{Times: Times{PeerWriteDeadline: 100 * time.Millisecond}}))
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan struct{})
	go func() {
		srv.membership.writeRingLine(a, "BACKEND-SYNC-REQ")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the write to a peer that reads nothing did not end at the 100ms deadline")
	}
}

// A removed backend's tombstone lives Times.BackendTombTTL past the backend
// lease.
func TestTheBackendTombstoneLivesItsKeyPastTheLease(t *testing.T) {
	s := NewWithOptions(testOptions(Options{BackendExpire: 7 * time.Second, Times: Times{BackendTombTTL: 11 * time.Second}}))
	if got, want := s.tombTTL(), 18*time.Second; got != want {
		t.Errorf("tombTTL = %v, want %v", got, want)
	}
}

// A server is not built with a limit missing, named like a missing time bound.
func TestANewServerRefusesAMissingLimit(t *testing.T) {
	for i := range reflect.TypeFor[Limits]().NumField() {
		name := reflect.TypeFor[Limits]().Field(i).Name
		t.Run(name, func(t *testing.T) {
			o := testOptions(Options{})
			reflect.ValueOf(&o.Limits).Elem().Field(i).SetInt(0)
			defer func() {
				r := recover()
				if r == nil || !strings.Contains(r.(error).Error(), name) {
					t.Errorf("Limits.%s left at 0: recovered %v, want a refusal naming it", name, r)
				}
			}()
			NewWithOptions(o)
		})
	}
}

// A backend-set mismatch pulls a snapshot only once it has lasted
// Limits.BackendSyncMismatchTicks ticks.
func TestASnapshotIsPulledAfterTheConfiguredMismatchTicks(t *testing.T) {
	s := NewWithOptions(testOptions(Options{Limits: Limits{BackendSyncMismatchTicks: 4}}))
	conn := &captureConn{}
	for tick := 1; tick <= 3; tick++ {
		s.membership.onBackendHash(conn, "deadbeef")
		if len(conn.written) != 0 {
			t.Fatalf("tick %d of 4 pulled a snapshot: %q", tick, conn.written)
		}
	}
	s.membership.onBackendHash(conn, "deadbeef")
	if got := string(conn.written); got != "BACKEND-SYNC-REQ\n" {
		t.Errorf("the fourth mismatch wrote %q, want a snapshot pull", got)
	}
}

// A left neighbour whose connection dropped is probed
// Limits.PeerProbeAttempts times before it is declared dead.
func TestADeadNeighbourIsProbedTheConfiguredTimes(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var probes atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			probes.Add(1)
			_ = c.Close()
		}
	}()
	srv := NewWithOptions(testOptions(Options{LocalIP: "127.0.0.2", LocalPort: 9102,
		Limits: Limits{PeerProbeAttempts: 2}, Times: Times{Tick: 10 * time.Millisecond}}))
	m := srv.membership
	m.probeTimeout = 500 * time.Millisecond
	left := Member{IP: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port}
	m.mu.Lock()
	m.members = []Member{left, m.self}
	m.mu.Unlock()

	m.onLeftConnLost(t.Context(), left)
	if got := probes.Load(); got != 2 {
		t.Errorf("the dead neighbour was probed %d times, want 2", got)
	}
	for _, mem := range m.Members() {
		if mem.equal(left) {
			t.Error("the neighbour is still a member after its probes failed")
		}
	}
}

// An unreachable right neighbour is dialled Limits.PeerDialAttempts times
// before it is declared dead.
func TestAnUnreachableRightNeighbourIsDialledTheConfiguredTimes(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var dials atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			_ = c.Close()
		}
	}()
	srv := NewWithOptions(testOptions(Options{LocalIP: "127.0.0.2", LocalPort: 9102,
		Limits: Limits{PeerDialAttempts: 4}, Times: Times{Tick: 10 * time.Millisecond}}))
	m := srv.membership
	right := Member{IP: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port}
	m.mu.Lock()
	m.members = []Member{right, m.self}
	m.mu.Unlock()

	m.dialRight(t.Context(), right)
	if got := dials.Load(); got != 4 {
		t.Errorf("the unreachable neighbour was dialled %d times, want 4", got)
	}
}

// When every pick under the domain policy loses its claim to a placement
// elsewhere, assignAndPin stops after Limits.DomainAssignAttempts picks and
// still pins the user.
func TestADomainAssignmentStopsAfterTheConfiguredPicks(t *testing.T) {
	s := NewWithOptions(testOptions(Options{
		AssignmentPolicy: policyDomain, UserExpire: 15 * time.Minute, DomainExpire: 15 * time.Minute,
		LocalIP: "10.9.9.9", LocalPort: 9090, Limits: Limits{DomainAssignAttempts: 5},
	}))
	s.ring.AddBackend(&ring.Backend{IP: "10.0.0.1", Port: 10143, Tag: "a", Up: true, Vhosts: 100})
	// Between every pick and its claim a move places the domain on another
	// backend, so every claim is lost.
	picks := 0
	domainAssignPicked = func(s *Server, user string) {
		picks++
		s.domainDir.Set(DomainOf(user), "10.0.0.99:10143")
	}
	t.Cleanup(func() { domainAssignPicked = func(*Server, string) {} })

	if b := s.assignAndPin("u@example.com", "a", "imap"); b == nil {
		t.Fatal("the user was not pinned")
	}
	if picks != 5 {
		t.Errorf("assignAndPin picked %d times, want 5", picks)
	}
}

// The membership's two dedup guards take Limits.RingSeenWindow.
func TestTheRingDedupGuardsTakeTheConfiguredWindow(t *testing.T) {
	s := NewWithOptions(testOptions(Options{Limits: Limits{RingSeenWindow: 17}}))
	if got := s.membership.seen.window; got != 17 {
		t.Errorf("seen window %d, want 17", got)
	}
	if got := s.membership.order.window; got != 17 {
		t.Errorf("order window %d, want 17", got)
	}
}
