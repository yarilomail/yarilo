package locks_test

import (
	"context"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// A caller whose context ends after its answer was read, before the exchange
// let go of the context, had its connection closed under it; the slot went
// back as reusable, and the next waiting call wrote into the closed connection
// and failed with ErrUnavailable (yarilo#2922).
func TestAContextEndingAfterTheAnswerDoesNotPoisonThePool(t *testing.T) {
	l, cleanup := memoryFactoryOpts(t, locks.WithWaitPoolSize(1))
	defer cleanup()
	client := l.(*locks.Client)
	site := locks.WithSite(context.Background(), "wait-pool-row")

	ctx, cancel := context.WithCancel(site)
	locks.SetWaitAnswered(func() {
		cancel()
		// The close runs in the AfterFunc's own goroutine.
		time.Sleep(100 * time.Millisecond)
	})
	first, err := client.LockWaiting(ctx, "res-a", locks.Owner("u1@d.test", "first"), time.Minute, time.Second, false)
	locks.SetWaitAnswered(func() {})
	if err != nil {
		t.Fatalf("the first waiting acquire: %v", err)
	}
	if err := client.Unlock(site, first.ID); err != nil {
		t.Fatal(err)
	}
	if n := locks.WaitPoolOpen(client); n != 0 {
		t.Fatalf("the pool kept %d connections its context closed, want none", n)
	}

	next, err := client.LockWaiting(site, "res-b", locks.Owner("u1@d.test", "next"), time.Minute, time.Second, false)
	if err != nil {
		t.Fatalf("the waiting acquire after a context that ended past its answer: %v", err)
	}
	_ = client.Unlock(site, next.ID)
}

// A kept waiting connection that broke while idle fails the write and nothing
// reaches the server: the request goes once more on a new connection, as on
// the control pool.
func TestAKeptWaitConnectionThatBrokeIsReplacedOnce(t *testing.T) {
	l, cleanup := memoryFactoryOpts(t, locks.WithWaitPoolSize(1))
	defer cleanup()
	client := l.(*locks.Client)
	site := locks.WithSite(context.Background(), "wait-pool-row")
	lock := func(res string) error {
		lk, err := client.LockWaiting(site, res, locks.Owner("u1@d.test", "w"), time.Minute, time.Second, false)
		if err == nil {
			_ = client.Unlock(site, lk.ID)
		}
		return err
	}
	if err := lock("res-a"); err != nil {
		t.Fatal(err)
	}
	if n := locks.WaitPoolOpen(client); n != 1 {
		t.Fatalf("%d kept connections after one wait, want one", n)
	}
	locks.CloseWaitPoolConns(client)
	before := locks.Dials("wait")
	if err := lock("res-b"); err != nil {
		t.Fatalf("the wait on a connection that broke while kept: %v", err)
	}
	if d := locks.Dials("wait") - before; d != 1 {
		t.Errorf("%v new connections for the resend, want one", d)
	}
}
