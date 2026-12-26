package dboxv2

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
)

func shortFolderLock(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL = 300 * time.Millisecond })
}

func openLocked(t *testing.T, home string, l locks.Locker) *userMailbox {
	t.Helper()
	return lockedUser(t, home, l).(*userMailbox)
}

// A folder hold longer than the lock's TTL keeps a second writer out until
// it ends: the hold is renewed (#2835).
func TestAFolderHoldPastItsTTLKeepsTheSecondWriterOut(t *testing.T) {
	shortFolderLock(t)
	dial := lockstest.WarmServer(t)
	home := t.TempDir()
	p1, p2 := openLocked(t, home, dial()), openLocked(t, home, dial())
	var mu sync.Mutex
	var firstEnd, secondIn time.Time
	in := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- p1.withMailboxLockSite("INBOX", "test", func() error {
			close(in)
			time.Sleep(4 * locktimes.Get().MailTTL)
			mu.Lock()
			firstEnd = time.Now()
			mu.Unlock()
			return nil
		})
	}()
	<-in
	if err := p2.withMailboxLockSite("INBOX", "test", func() error {
		mu.Lock()
		secondIn = time.Now()
		mu.Unlock()
		return nil
	}); err != nil {
		t.Fatalf("second writer: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("first writer, held past its TTL: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if secondIn.Before(firstEnd) {
		t.Fatalf("the second writer got in %v before the first ended its hold", firstEnd.Sub(secondIn))
	}
}

// failingRenewals fails every renewal once out is set.
type failingRenewals struct {
	locks.Locker
	out atomic.Bool
}

func (f *failingRenewals) Renew(ctx context.Context, id string, ttl time.Duration) error {
	if f.out.Load() {
		return errors.New("locks: service unavailable: down")
	}
	return f.Locker.Renew(ctx, id, ttl)
}

// A writer whose folder lock was lost under it changes nothing on disk: the
// folder it goes on to remove is refused and stays as it was (#2835).
func TestAWriterThatLostItsLockChangesNothingOnDisk(t *testing.T) {
	shortFolderLock(t)
	l := &failingRenewals{Locker: lockstest.Server(t)()}
	u := openLocked(t, t.TempDir(), l)
	if err := u.Create("Doomed"); err != nil {
		t.Fatal(err)
	}
	var delErr error
	err := u.withMailboxLockSite("Doomed", "test", func() error {
		l.out.Store(true)
		time.Sleep(locktimes.Get().MailTTL + 200*time.Millisecond)
		delErr = u.deleteOnDiskHeld("Doomed")
		return nil
	})
	if !errors.Is(delErr, locks.ErrHoldLost) {
		t.Fatalf("a delete under a lost lock: %v, want refused", delErr)
	}
	if err == nil {
		t.Fatal("the hold's loss was not reported")
	}
	if _, serr := os.Stat(u.folderPath("Doomed")); serr != nil {
		t.Fatalf("the refused delete changed the disk: %v", serr)
	}
}
