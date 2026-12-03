package mailops

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// requestLog is the lock service's client, every request it sends recorded.
type requestLog struct {
	*locks.Client
	mu   sync.Mutex
	sent []string
}

func (r *requestLog) note(s string) {
	r.mu.Lock()
	r.sent = append(r.sent, s)
	r.mu.Unlock()
}

func (r *requestLog) requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sent...)
}

func (r *requestLog) Lock(ctx context.Context, res, owner string, ttl time.Duration) (locks.Lock, error) {
	r.note("LOCK " + res)
	return r.Client.Lock(ctx, res, owner, ttl)
}

func (r *requestLog) LockEmit(ctx context.Context, res, owner string, ttl time.Duration, ev locks.Event) (locks.Lock, error) {
	r.note("LOCK-EMIT " + res + " " + string(ev.Type))
	return r.Client.LockEmit(ctx, res, owner, ttl, ev)
}

func (r *requestLog) LockWaiting(ctx context.Context, res, owner string, ttl, limit time.Duration, shared bool) (locks.Lock, error) {
	r.note("LOCK-WAIT " + res)
	return r.Client.LockWaiting(ctx, res, owner, ttl, limit, shared)
}

func (r *requestLog) Unlock(ctx context.Context, id string) error {
	r.note("UNLOCK")
	return r.Client.Unlock(ctx, id)
}

func (r *requestLog) UnlockEmit(ctx context.Context, id string, ev locks.Event) error {
	r.note("UNLOCK-EMIT " + string(ev.Type))
	return r.Client.UnlockEmit(ctx, id, ev)
}

func (r *requestLog) Emit(ctx context.Context, res string, t locks.EventType, payload string) error {
	r.note("EMIT " + string(t))
	return r.Client.Emit(ctx, res, t, payload)
}

const lockEventsUser = "u@example.com"

// deliveryRig is a maildir account, a lock service, the account's channel and
// a mailops session whose requests are recorded.
func deliveryRig(t *testing.T, threaded bool) (*requestLog, *Ops, mailbox.Box, <-chan locks.Event, func() locks.Locker) {
	t.Helper()
	dial := lockstest.Server(t)
	info := &mailbox.UserInfo{Username: lockEventsUser, Home: t.TempDir(), Driver: "maildir", SessionID: "s1"}
	store, idx := maildir.New().OpenUser(info), file.New().OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(); _ = idx.Close() })
	box := mailboxbase.Open(store, idx)
	ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), "test"), 10*time.Second)
	t.Cleanup(cancel)
	ch, err := dial().Subscribe(ctx, locks.AccountKey(lockEventsUser))
	if err != nil {
		t.Fatal(err)
	}
	log := &requestLog{Client: dial().(*locks.Client)}
	cfg := Config{Protocol: "test", Locker: log}
	if threaded {
		cfg.Threads = threads.NewRecorder(nil)
	}
	return log, New(cfg, box, info), box, ch, dial
}

func deliver(t *testing.T, o *Ops, box mailbox.Box, n int) {
	t.Helper()
	body := fmt.Sprintf("Message-ID: <%d@x>\r\nSubject: s\r\n\r\nbody\r\n", n)
	if _, err := o.Save(box, "INBOX", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
}

// events waits for the account channel's first event, up to a bound a loaded
// runner still meets, then reads until it has been quiet for a while.
func events(ch <-chan locks.Event) []string {
	var out []string
	wait := 5 * time.Second
	for {
		select {
		case e := <-ch:
			kind := strings.SplitN(e.Resource, ":", 2)[0]
			out = append(out, kind+" "+string(e.Type))
			wait = 200 * time.Millisecond
		case <-time.After(wait):
			return out
		}
	}
}

func eq(a, b []string) bool { return strings.Join(a, "|") == strings.Join(b, "|") }

// A delivery's folder event goes with the thread lock's request and the
// threads event with its release (#2787): two requests where there were four,
// and the folder's event is still heard before the threads event.
func TestADeliveryCarriesItsEventsOnTheThreadLock(t *testing.T) {
	log, o, box, ch, _ := deliveryRig(t, true)
	deliver(t, o, box, 1)
	want := []string{"LOCK-EMIT threads:" + lockEventsUser + " delivered", "UNLOCK-EMIT threads"}
	if got := log.requests(); !eq(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
	if got := events(ch); !eq(got, []string{"mbox delivered", "threads threads"}) {
		t.Errorf("heard %q, want the folder event once, then the threads event", got)
	}
}

// With threads off no thread record carries the folder event, so it goes on
// its own, as before; the count summary row takes the thread lock by itself
// (#2812).
func TestAnUnthreadedSaveSendsItsEventAlone(t *testing.T) {
	log, o, box, ch, _ := deliveryRig(t, false)
	deliver(t, o, box, 1)
	want := []string{"EMIT delivered", "LOCK threads:" + lockEventsUser, "UNLOCK"}
	if got := log.requests(); !eq(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
	if got := events(ch); !eq(got, []string{"mbox delivered"}) {
		t.Errorf("heard %q, want the folder event once", got)
	}
}

// The thread lock held by another save: the first request is refused, but its
// event is out already, before the lock is had; the queued request that takes
// the lock does not send it again.
func TestAQueuedThreadLockSendsTheFolderEventOnce(t *testing.T) {
	log, o, box, ch, dial := deliveryRig(t, true)
	ctx := locks.WithSite(context.Background(), "test")
	other := dial()
	held, err := other.Lock(ctx, locks.ThreadsKey(lockEventsUser), locks.Owner(lockEventsUser, "other"), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		body := "Message-ID: <1@x>\r\nSubject: s\r\n\r\nbody\r\n"
		if _, err := o.Save(box, "INBOX", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
			t.Error(err)
		}
	}()
	// The delivery ends before the rig's store closes, whatever fails first.
	t.Cleanup(func() { _ = other.Unlock(ctx, held.ID); <-done })
	if got := events(ch); !eq(got, []string{"mbox delivered"}) {
		t.Fatalf("while the lock is held elsewhere, heard %q, want the folder event", got)
	}
	if err := other.Unlock(ctx, held.ID); err != nil {
		t.Fatal(err)
	}
	<-done
	if got := events(ch); !eq(got, []string{"threads threads"}) {
		t.Errorf("after the lock was had, heard %q, want only the threads event", got)
	}
	want := []string{"LOCK-EMIT threads:" + lockEventsUser + " delivered", "LOCK-WAIT threads:" + lockEventsUser, "UNLOCK-EMIT threads"}
	if got := log.requests(); !eq(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}

// The thread lock never had: the message stays outside its conversation, and
// the folder event went out all the same.
func TestTheFolderEventGoesOutWhenTheThreadLockIsNeverHad(t *testing.T) {
	_, o, box, ch, dial := deliveryRig(t, true)
	ctx := locks.WithSite(context.Background(), "test")
	if _, err := dial().Lock(ctx, locks.ThreadsKey(lockEventsUser), locks.Owner(lockEventsUser, "other"), time.Minute); err != nil {
		t.Fatal(err)
	}
	deliver(t, o, box, 1) // waits threadLockWait, then gives up on the record
	if got := events(ch); !eq(got, []string{"mbox delivered"}) {
		t.Errorf("heard %q, want the folder event", got)
	}
}
