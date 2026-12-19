package jmaplogin

import (
	"context"
	"net"
	"testing"
	"time"
)

// A connection that has sent no request, such as the spare one a client's
// pool dials, does not hold the shutdown: net/http alone would wait 5 s on it
// (#2462).
func TestAConnectionWithoutARequestDoesNotHoldShutdown(t *testing.T) {
	opts := Options{Router: StaticRouter{Addr: "127.0.0.1:1"}, Auth: fakeAuth{}}
	bound := bindZero(&opts)
	s := New(opts)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	addr := boundAddr(t, bound, done)

	idle, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("proxy at %s never accepted: %v", addr, err)
	}
	defer idle.Close()                //nolint:errcheck
	time.Sleep(50 * time.Millisecond) // accepted and in StateNew

	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("Serve took %v to return", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return within 3 s with an idle connection open")
	}
}
