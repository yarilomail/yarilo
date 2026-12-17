package msgcache

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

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

// The cache window's lock is taken by the goroutine that opens it, and its
// fields are written by whichever goroutine has the handle. A field written
// from another goroutine after the window's lock was lost is dropped, not
// written: the check is the window's own hold, not the writer's goroutine
// (#2835). The same write with the lock still held lands.
func TestACacheWriteFromAnotherGoroutineSeesTheLostLock(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL = 300 * time.Millisecond })
	for _, lose := range []bool{false, true} {
		name := map[bool]string{false: "held", true: "lost"}[lose]
		t.Run(name, func(t *testing.T) {
			dial := lockServer(t)
			idx, fid := sharedFolder(t, dial())
			l := &failingRenewals{Locker: dial()}
			opened := make(chan *Handle, 1)
			go func() {
				opened <- Open(idx, fid, Options{Locker: l, User: "u@example.com", SessionID: "w", Folder: "INBOX"})
			}()
			h := <-opened
			if h == nil {
				t.Fatal("no cache handle")
			}
			if lose {
				l.out.Store(true)
				time.Sleep(locktimes.Get().MailTTL + 200*time.Millisecond)
			}
			m := &mailbox.MessageMeta{UID: 1}
			wrote := make(chan struct{})
			go func() { h.StoreSizes(m, 10, 20); close(wrote) }()
			<-wrote
			h.Close()
			// The record as the index has it now, with the stamp the close left.
			msgs, err := idx.GetMessages(fid, mailbox.SeqSet{{From: 1, To: 1}})
			if err != nil || len(msgs) != 1 {
				t.Fatalf("read the record back: %v", err)
			}
			r := Open(idx, fid, Options{Locker: dial(), User: "u@example.com", SessionID: "r", Folder: "INBOX"})
			defer r.Close()
			_, _, ok := r.Sizes(msgs[0])
			if ok == lose {
				t.Fatalf("lock %s: the field written from another goroutine is there: %v", name, ok)
			}
		})
	}
}
