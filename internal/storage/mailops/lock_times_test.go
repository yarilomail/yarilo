package mailops

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The thread lock takes components.backend.threading.threading_lock_ttl and
// waits threading_lock_wait.
func TestTheThreadLockTakesTheConfiguredTimes(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.ThreadTTL = 7 * time.Second
		lt.ThreadWait = 400 * time.Millisecond
	})
	lockstest.CheckTimes(t, locks.ThreadsKey("u"), 7*time.Second, 400*time.Millisecond, func(l locks.Locker) error {
		return withThreadLock(locks.WithSite(context.Background(), "test"), l, "u", locks.Owner("u", "test"), func(context.Context) error { return nil })
	})
}

// A writer outside mailops gives up on the thread lock after
// threading_lock_timeout, the bound of the whole hold.
func TestAThreadLockHoldEndsAfterTheConfiguredTimeout(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.ThreadWait = 5 * time.Second
		lt.ThreadTimeout = 300 * time.Millisecond
	})
	start := time.Now()
	err := DropSummary(&lockstest.Timing{Busy: true}, "u", filepath.Join(t.TempDir(), "box"))
	if took := time.Since(start); err == nil || took < 150*time.Millisecond || took > 2*time.Second {
		t.Errorf("thread lock held: %v after %v, want refused after about the configured 300ms", err, took)
	}
}

// The merge of the thread log waits threading_merge_lock_wait_ms for its
// own lock and takes it for threading_lock_ttl.
func TestTheMergeLockTakesTheConfiguredTimes(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.ThreadTTL = 7 * time.Second
		lt.ThreadMergeWait = 300 * time.Millisecond
	})
	if mergeLockWait() != 300*time.Millisecond || threadLockTTL() != 7*time.Second ||
		threadLockRenew() != locktimes.Renew(7*time.Second) || threadLockTimeout() != locktimes.Get().ThreadTimeout {
		t.Errorf("merge %v ttl %v renew %v timeout %v, want the configured values",
			mergeLockWait(), threadLockTTL(), threadLockRenew(), threadLockTimeout())
	}
}

// stalledLock never grants the thread lock: a request ends with its context.
type stalledLock struct{ lockstest.Timing }

func (s *stalledLock) Lock(ctx context.Context, _, _ string, _ time.Duration) (locks.Lock, error) {
	<-ctx.Done()
	return locks.Lock{}, ctx.Err()
}

// leftOut saves n replies the thread lock turns away, so they wait for a read.
func leftOut(t *testing.T, a *threadAccount, n int) []*mailbox.MessageMeta {
	t.Helper()
	a.save(t, "Message-ID: <root@x>\r\nSubject: s")
	a.lock.refuse = true
	defer func() { a.lock.refuse = false }()
	var out []*mailbox.MessageMeta
	for i := range n {
		out = append(out, a.save(t, fmt.Sprintf("Message-ID: <r%d@x>\r\nIn-Reply-To: <root@x>\r\nSubject: Re: s", i)))
	}
	return out
}

// A read waits threading_late_lock_wait_ms for the thread lock, not a write's
// threading_lock_wait.
func TestALateReadWaitsTheConfiguredTime(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.ThreadWait = 5 * time.Second
		lt.ThreadLateWait = 1500 * time.Millisecond
	})
	a := newThreadAccount(t)
	msgs := leftOut(t, a, 1)
	a.o.cfg.Locker = &stalledLock{}
	start := time.Now()
	_, err := a.o.ThreadLate("INBOX", msgs)
	// Neither the old second nor the write's five: the configured 1.5 s.
	if took := time.Since(start); err == nil || took < 1300*time.Millisecond || took > 3*time.Second {
		t.Errorf("thread lock never granted: %v after %v, want refused after about the configured 1.5s", err, took)
	}
}

// A read threads at most threading_late_max of the messages left out.
func TestALateReadThreadsTheConfiguredMost(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.ThreadLateMax = 2 })
	a := newThreadAccount(t)
	got, err := a.o.ThreadLate("INBOX", leftOut(t, a, 3))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Errorf("a read threaded %d of 3, want the configured 2", len(got))
	}
}
