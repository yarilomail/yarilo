package locks_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
)

const fastTTL = 300 * time.Millisecond

// lostHold takes resource on a locker whose renewals fail once out is set,
// and waits until the hold is lost.
func lostHold(t *testing.T, l locks.Locker, resource string) *locks.Held {
	t.Helper()
	var out atomic.Bool
	f := &failingRenewals{Locker: l, err: errors.New("locks: service unavailable: down"), fail: out.Load}
	h, err := locks.Take(locks.WithSite(context.Background(), "test"), f, resource, locks.Owner("a@example.com", "s1"), fastTTL, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	out.Store(true)
	select {
	case <-h.Lost():
	case <-time.After(5 * fastTTL):
		t.Fatal("the hold was not lost")
	}
	return h
}

// A lost hold still refuses its holder's next write.
func TestCheckRefusesALostHold(t *testing.T) {
	h := lostHold(t, lockstest.Server(t)(), "test:fast-lost")
	defer func() { _ = h.Release() }()
	if err := locks.Check(); !errors.Is(err, locks.ErrHoldLost) {
		t.Fatalf("a lost hold: %v, want ErrHoldLost", err)
	}
}

// A lost hold, once released, lets the next write through, and leaves no
// count behind for the fast path.
func TestCheckPassesOnceTheLostHoldIsReleased(t *testing.T) {
	h := lostHold(t, lockstest.Server(t)(), "test:fast-released")
	if locks.LostOpen() == 0 {
		t.Fatal("a lost hold not counted")
	}
	_ = h.Release()
	if n := locks.LostOpen(); n != 0 {
		t.Fatalf("lost holds open after the release: %d, want 0", n)
	}
	if err := locks.Check(); err != nil {
		t.Fatalf("after the release: %v", err)
	}
}

// Of two holds one lost: Check refuses while the lost one is open, and
// passes with the other still held once it is released.
func TestCheckWithTwoHoldsOneLost(t *testing.T) {
	dial := lockstest.Server(t)
	ok, err := locks.Take(locks.WithSite(context.Background(), "test"), dial(), "test:fast-kept", locks.Owner("a@example.com", "s1"), fastTTL, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ok.Release() }()
	lost := lostHold(t, dial(), "test:fast-dropped")
	if err := locks.Check(); !errors.Is(err, locks.ErrHoldLost) {
		t.Fatalf("one of two lost: %v, want ErrHoldLost", err)
	}
	_ = lost.Release()
	if err := locks.Check(); err != nil {
		t.Fatalf("the kept hold alone: %v", err)
	}
	if err := ok.Check(); err != nil {
		t.Fatalf("the kept hold: %v", err)
	}
}

// Without a lost hold Check does not read the goroutine, and a hold taken
// on the client reads it once.
func TestCheckWithoutALostHoldDoesNotUnwindTheStack(t *testing.T) {
	l := lockstest.Server(t)()
	before := locks.GoIDReads()
	h, err := locks.Take(locks.WithSite(context.Background(), "test"), l, "test:fast-reads", locks.Owner("a@example.com", "s1"), fastTTL, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if n := locks.GoIDReads() - before; n != 1 {
		t.Errorf("reads to take the lock: %d, want 1", n)
	}
	if locks.LostOpen() != 0 {
		t.Fatalf("lost holds open before the test: %d", locks.LostOpen())
	}
	before = locks.GoIDReads()
	for range 100 {
		if err := locks.Check(); err != nil {
			t.Fatal(err)
		}
	}
	_ = h.Release()
	if n := locks.GoIDReads() - before; n != 0 {
		t.Fatalf("reads by Check and the release: %d, want 0", n)
	}
}
