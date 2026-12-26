package acl

import (
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// An ACL write held longer than the lock's TTL keeps a second writer out
// until it ends: the hold is renewed (#2835). Before, the lock expired under
// the first writer and let the second in.
func TestAnACLHoldPastItsTTLKeepsTheSecondWriterOut(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL, lt.MailWait = 300*time.Millisecond, 5*time.Second })

	dial := lockstest.WarmServer(t)
	home := t.TempDir()
	first := New(home, "", "maildir", "/", "", "u", locks.Owner("u", "s1"), Policy{}, dial())
	second := New(home, "", "maildir", "/", "", "u", locks.Owner("u", "s2"), Policy{}, dial())
	bob := mailbox.ACL{{Identifier: mailbox.Identifier{Type: mailbox.IDUser, Name: "bob"}, Rights: "lr"}}

	var mu sync.Mutex
	var firstEnd, secondIn time.Time
	inFirst := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- first.Update("Work", func(mailbox.ACL) (mailbox.ACL, error) {
			close(inFirst)
			time.Sleep(4 * locktimes.Get().MailTTL)
			mu.Lock()
			firstEnd = time.Now()
			mu.Unlock()
			return bob, nil
		})
	}()
	<-inFirst
	if err := second.Update("Work", func(acl mailbox.ACL) (mailbox.ACL, error) {
		mu.Lock()
		secondIn = time.Now()
		mu.Unlock()
		return acl, nil
	}); err != nil {
		t.Fatalf("second writer: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("first writer, held past its TTL: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if firstEnd.IsZero() || secondIn.Before(firstEnd) {
		t.Fatalf("the second writer got in %v before the first ended its hold", firstEnd.Sub(secondIn))
	}
}
