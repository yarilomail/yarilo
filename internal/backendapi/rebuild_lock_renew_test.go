package backendapi

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
)

// An index rebuild held longer than its lock's TTL keeps a second writer of
// the folder out until it ends: the hold is renewed. Before, a 90 s lease ran
// out under a long rebuild (#2835).
func TestARebuildHeldPastItsTTLKeepsTheSecondWriterOut(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.IndexRebuildTTL = 300 * time.Millisecond })
	t.Cleanup(func() { rebuildHeld = func() {} })
	dial := lockstest.WarmServer(t)
	ts, root := storageTestServer(t, func(o *Options) { o.Locker = dial() })
	const user = "alice@example.com"
	uc, err := newAdminUserContext(t, ts, root, user)
	if err != nil {
		t.Fatal(err)
	}
	defer uc.cleanup()
	uc.deliver(t, "Subject: one\r\n\r\nbody\r\n")

	var mu sync.Mutex
	var firstEnd, secondIn time.Time
	held := make(chan struct{})
	rebuildHeld = func() {
		close(held)
		time.Sleep(4 * locktimes.Get().IndexRebuildTTL)
		mu.Lock()
		firstEnd = time.Now()
		mu.Unlock()
	}
	done := make(chan int, 1)
	go func() {
		status, _ := doJSON(t, ts, http.MethodPost, "/api/backend/index/rebuild", "", map[string]any{"user": user, "folder": "INBOX"})
		done <- status
	}()
	<-held
	h, err := locks.Take(locks.WithSite(context.Background(), "test"), dial(), locks.MailboxKey(user, "INBOX"),
		locks.Owner(user, "second"), time.Second, 10*time.Second)
	if err != nil {
		t.Fatalf("second writer: %v", err)
	}
	mu.Lock()
	secondIn = time.Now()
	mu.Unlock()
	_ = h.Release()
	if status := <-done; status != http.StatusOK {
		t.Fatalf("rebuild held past its TTL: status %d", status)
	}
	mu.Lock()
	defer mu.Unlock()
	if secondIn.Before(firstEnd) {
		t.Fatalf("the second writer got in %v before the rebuild ended its hold", firstEnd.Sub(secondIn))
	}
}
