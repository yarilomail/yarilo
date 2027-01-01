package warden

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func startRenewWarden(t *testing.T, ttl time.Duration) (*Server, string) {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(0, WithSessionTTL(ttl), WithSweepInterval(20*time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Serve(ctx, ln) //nolint:errcheck
	return srv, ln.Addr().String()
}

// The renewal interval comes from the TTL the warden itself names in its
// CONNECT reply, not from a constant the client holds (#2820).
func TestTheClientLearnsTheSessionTTLFromTheWarden(t *testing.T) {
	_, addr := startRenewWarden(t, 1234*time.Millisecond)
	c, err := Dial(addr, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := c.SessionTTL(); got != 0 {
		t.Errorf("before a CONNECT: %v, want 0", got)
	}
	if err := c.Connect("s1", "u", "10.0.0.1", "imap"); err != nil {
		t.Fatal(err)
	}
	if got := c.SessionTTL(); got != 1234*time.Millisecond {
		t.Errorf("after a CONNECT: %v, want the warden's 1.234s", got)
	}
	p := NewPool(addr, nil, 1, PoolOptions{DialTimeout: time.Second, Attempts: 2, SessionTTL: 7 * time.Second})
	defer p.Close()
	// Before any reply the configured TTL stands, so a session let in while
	// the warden is unreachable is renewed.
	if got := p.SessionTTL(); got != 7*time.Second {
		t.Errorf("pool before a CONNECT: %v, want the configured 7s", got)
	}
	if err := p.Connect("s2", "u", "10.0.0.1", "imap"); err != nil {
		t.Fatal(err)
	}
	if got := p.SessionTTL(); got != 1234*time.Millisecond {
		t.Errorf("pool after a CONNECT: %v, want the warden's 1.234s", got)
	}
}

// A session the warden lost while its connection lives is registered again
// under the same id, so the connection does not leave the count.
func TestARenewalRegistersALostSessionAgain(t *testing.T) {
	const ttl = 300 * time.Millisecond
	srv, addr := startRenewWarden(t, ttl)
	p := NewPool(addr, nil, 1, PoolOptions{DialTimeout: time.Second, Attempts: 2, SessionTTL: time.Minute})
	defer p.Close()
	connect := func() error { return p.Connect("s1", "u", "10.0.0.1", "imap") }
	if err := connect(); err != nil {
		t.Fatal(err)
	}
	// The warden forgets it, as after an outage longer than the TTL.
	srv.state.SessionDisconnect("s1", "u", "10.0.0.1")
	r := Renew(p.SessionTTL(), func() (bool, error) { return p.Heartbeat("s1") }, connect)
	defer r.Stop()
	deadline := time.Now().Add(2 * time.Second)
	for srv.SessionCount() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := srv.SessionCount(); n != 1 {
		t.Fatalf("%d sessions after the renewal, want the lost one back", n)
	}
}

// Once Stop returns, no renewal runs, so the caller's DISCONNECT is the last
// word on the session.
func TestNoRenewalAfterStop(t *testing.T) {
	var beats, after atomic.Int32
	var stopped atomic.Bool
	beat := func() (bool, error) {
		beats.Add(1)
		if stopped.Load() {
			after.Add(1)
		}
		time.Sleep(5 * time.Millisecond) // a round trip Stop must wait out
		return true, nil
	}
	r := Renew(30*time.Millisecond, beat, func() error { return nil })
	deadline := time.Now().Add(time.Second)
	for beats.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	r.Stop()
	stopped.Store(true)
	r.tick() // a timer that fires after Stop
	if beats.Load() < 3 {
		t.Fatalf("%d renewals before Stop, want at least 3", beats.Load())
	}
	if n := after.Load(); n != 0 {
		t.Fatalf("%d renewals after Stop returned", n)
	}
	r.Stop() // a second Stop is harmless
	var none *Renewal
	none.Stop()
}
