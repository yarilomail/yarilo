package protocol

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// slowPassdb holds a request until hold is closed, standing in for the
// deliberate waits on the AUTH path (auth-penalty tarpit, policy tarpit, failure delays).
type slowPassdb struct {
	user, pass string
	hold       <-chan struct{}
	// slowUser, when non-empty, holds only that username so a test can have
	// one slow and one fast request on the same connection.
	slowUser string
}

func (p *slowPassdb) Authenticate(req *Request) (Result, error) {
	if p.hold != nil && (p.slowUser == "" || req.Username == p.slowUser) {
		<-p.hold
	}
	if req.Username != p.user || req.Password != p.pass {
		return ResultFail, nil
	}
	req.Fields.Set("user", req.Username)
	return ResultOK, nil
}

// TestConcurrentCommandsOnOneConnection is the #887 acceptance test: a slow
// command must not delay an unrelated one queued behind it on the same
// connection. Before this change handleConn processed commands one at a time, so
// a single tarpitted request stalled every login behind it.
func TestConcurrentCommandsOnOneConnection(t *testing.T) {
	hold := make(chan struct{})
	srv := NewServer([]Passdb{&slowPassdb{user: "alice", pass: "secret", hold: hold, slowUser: "slowpoke"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvLn := listenLocal(t)
	addr := srvLn.Addr().String()
	go srv.Serve(ctx, srvLn) //nolint:errcheck

	conn, sc := dialAndHandshake(t, addr)
	defer conn.Close()

	// Send the slow request first, then the fast one, on the same connection.
	fmt.Fprintf(conn, "AUTH\t1\tPLAIN\tservice=imap\tresp=AHNsb3dwb2tlAG5vcGU=\n")
	fmt.Fprintf(conn, "AUTH\t2\tPLAIN\tservice=imap\tresp=AGFsaWNlAHNlY3JldA==\n")

	// The fast request answers while the slow one is still held: that is the
	// whole point of per-command goroutines.
	for _, want := range []string{"2", "1"} {
		if !sc.Scan() {
			t.Fatalf("no reply: %v", sc.Err())
		}
		fields := strings.Split(sc.Text(), "\t")
		if len(fields) < 2 {
			t.Fatalf("malformed reply %q", sc.Text())
		}
		if fields[1] != want {
			t.Fatalf("reply id = %q, want %q (the fast request waits behind the held one)", fields[1], want)
		}
		if want == "2" {
			close(hold)
		}
	}
}

// TestConcurrentRepliesAreNotInterleaved covers the write-serialisation half of
// the change: concurrent handlers each emit a whole line, so no reply may be cut
// in half by another.
func TestConcurrentRepliesAreNotInterleaved(t *testing.T) {
	const requests = 60

	hold := make(chan struct{})
	srv := NewServer([]Passdb{&slowPassdb{user: "alice", pass: "secret", hold: hold}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvLn := listenLocal(t)
	addr := srvLn.Addr().String()
	go srv.Serve(ctx, srvLn) //nolint:errcheck

	conn, sc := dialAndHandshake(t, addr)
	defer conn.Close()

	var wmu sync.Mutex
	var wg sync.WaitGroup
	for i := 1; i <= requests; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			wmu.Lock()
			defer wmu.Unlock()
			fmt.Fprintf(conn, "AUTH\t%d\tPLAIN\tservice=imap\tresp=AGFsaWNlAHNlY3JldA==\n", i)
		}(i)
	}
	wg.Wait()
	close(hold) // the handlers held so far answer together

	seen := make(map[string]bool, requests)
	for range requests {
		if !sc.Scan() {
			t.Fatalf("no reply after %d: %v", len(seen), sc.Err())
		}
		line := sc.Text()
		fields := strings.Split(line, "\t")
		if len(fields) < 2 {
			t.Fatalf("interleaved or malformed reply: %q", line)
		}
		if fields[0] != "OK" {
			t.Fatalf("reply %q: want OK", line)
		}
		if seen[fields[1]] {
			t.Fatalf("duplicate reply id %q", fields[1])
		}
		seen[fields[1]] = true
	}
	if len(seen) != requests {
		t.Fatalf("got %d distinct replies, want %d", len(seen), requests)
	}
}

// TestMaxConcurrentRequestsBound checks the backpressure knob: with a bound of 1
// the connection degrades to the old sequential behaviour rather than failing,
// which is what makes the bound safe to tune down.
func TestMaxConcurrentRequestsBound(t *testing.T) {
	tests := []struct {
		name  string
		bound int
		want  int
	}{
		{"explicit bound", 4, 4},
		// The key refuses 0 at load; the package reads it as no bound.
		{"zero bounds nothing", 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(nil, WithMaxConcurrentRequests(tc.bound))
			got := srv.maxConcurrentRequests
			if got != tc.want {
				t.Fatalf("maxConcurrentRequests = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestSerialisedConnectionStillAnswersEveryRequest(t *testing.T) {
	srv := NewServer(
		[]Passdb{&credPassdb{"alice", "secret"}},
		WithMaxConcurrentRequests(1),
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvLn := listenLocal(t)
	addr := srvLn.Addr().String()
	go srv.Serve(ctx, srvLn) //nolint:errcheck

	conn, sc := dialAndHandshake(t, addr)
	defer conn.Close()

	const requests = 10
	for i := 1; i <= requests; i++ {
		fmt.Fprintf(conn, "AUTH\t%d\tPLAIN\tservice=imap\tresp=AGFsaWNlAHNlY3JldA==\n", i)
	}
	for i := range requests {
		if !sc.Scan() {
			t.Fatalf("reply %d missing: %v", i, sc.Err())
		}
		if !strings.HasPrefix(sc.Text(), "OK\t") {
			t.Fatalf("reply %d = %q, want OK", i, sc.Text())
		}
	}
}
