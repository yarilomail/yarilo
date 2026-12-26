package jmaplogin

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/warden"
)

// shortTTL is the session TTL of the test warden: long enough for a renewal
// round trip, short enough that a connection outlives it several times.
const shortTTL = 600 * time.Millisecond

// startShortWarden runs a real warden whose sessions expire after shortTTL
// and whose sweep reaps them as it goes, a pool dialled to it and its address.
func startShortWarden(t *testing.T, limits warden.ConnLimits) (*warden.Server, *warden.Pool, string) {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := warden.NewServer(0, warden.WithSessionTTL(shortTTL), warden.WithSweepInterval(50*time.Millisecond), warden.WithConnLimits(limits))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Serve(ctx, ln) //nolint:errcheck
	pool := warden.NewPool(ln.Addr().String(), nil, 2, warden.PoolOptions{DialTimeout: time.Second, Attempts: 2, SessionTTL: time.Minute})
	t.Cleanup(pool.Close)
	return srv, pool, ln.Addr().String()
}

func jmapSessions(srv *warden.Server) int {
	n := 0
	for _, s := range srv.Sessions() {
		if s.Service == "jmap" {
			n++
		}
	}
	return n
}

// status makes one request and closes its body.
func status(t *testing.T, c *http.Client, base string) int {
	t.Helper()
	resp := get(t, c, base, basic("u1", "pw"))
	resp.Body.Close() //nolint:errcheck
	return resp.StatusCode
}

// A JMAP connection that lives past the session TTL keeps its session and its
// slot in both counters, and gives both back when it closes (#2820).
func TestALongJMAPConnectionStaysCounted(t *testing.T) {
	one := 1
	for _, tc := range []struct {
		name   string
		limits warden.ConnLimits
		auth   fakeAuth
	}{
		{name: "per address", limits: warden.ConnLimits{Default: 1}, auth: fakeAuth{users: map[string]string{"u1": "pw"}}},
		{name: "per user", auth: fakeAuth{users: map[string]string{"u1": "pw"}, userLimits: map[string]int{"u1": one}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, pool, _ := startShortWarden(t, tc.limits)
			base := startProxy(t, Options{Warden: pool, Auth: tc.auth})

			held := keepAliveClient()
			if code := status(t, held, base); code != http.StatusOK {
				t.Fatalf("first connection: %d", code)
			}
			time.Sleep(3 * shortTTL)
			if n := jmapSessions(srv); n != 1 {
				t.Fatalf("%d jmap sessions after three TTLs on an open connection, want 1", n)
			}
			if code := status(t, keepAliveClient(), base); code != http.StatusTooManyRequests {
				t.Fatalf("a second connection at a limit of 1 got %d after three TTLs, want 429", code)
			}

			held.CloseIdleConnections()
			deadline := time.Now().Add(2 * time.Second)
			for jmapSessions(srv) != 0 && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if n := jmapSessions(srv); n != 0 {
				t.Fatalf("%d jmap sessions after the connection closed, want 0", n)
			}
			if code := status(t, keepAliveClient(), base); code != http.StatusOK {
				t.Fatalf("a new connection after the close got %d, want 200", code)
			}
		})
	}
}
