package locks

import (
	"context"
	"testing"
	"time"
)

// A release with no renewal in flight does not wait for the renewer: here
// none runs at all, and the release still returns.
func TestReleaseDoesNotWaitForTheRenewer(t *testing.T) {
	h := &Held{stop: make(chan struct{}), done: make(chan struct{}), lost: make(chan struct{})}
	openHolds.add(h)
	returned := make(chan struct{})
	go func() { h.stopRenewing(); close(returned) }()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("stopRenewing waited for a renewer that never ran")
	}
}

// gatedRenew holds every renewal until it is let go, then answers err.
type gatedRenew struct {
	Locker
	entered chan struct{}
	letGo   chan struct{}
	err     error
}

func (g *gatedRenew) Renew(ctx context.Context, id string, ttl time.Duration) error {
	g.entered <- struct{}{}
	<-g.letGo
	return g.err
}

func (g *gatedRenew) Unlock(context.Context, string) error { return nil }

// A release during a renewal returns after it, and a renewal answered as
// expired reads as a lost hold (#2445).
func TestReleaseWaitsForARenewalInFlight(t *testing.T) {
	lock := Lock{ID: "id-1"}
	g := &gatedRenew{entered: make(chan struct{}), letGo: make(chan struct{}), err: ErrExpired}
	h := startHold(t.Context(), g, lock, "mailbox:u/INBOX", time.Minute, 10*time.Millisecond)
	<-g.entered
	released := make(chan error, 1)
	go func() { released <- h.Release() }()
	select {
	case <-released:
		t.Fatal("Release returned while a renewal was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(g.letGo)
	select {
	case err := <-released:
		if err == nil {
			t.Fatal("Release after an expired renewal answered nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Release did not return after the renewal")
	}
}
