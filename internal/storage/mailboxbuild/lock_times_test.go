package mailboxbuild

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// A key repair takes the thread lock as mailops does: threading_lock_ttl,
// waiting threading_lock_wait.
func TestTheKeyLockTakesTheThreadTimes(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.ThreadTTL = 7 * time.Second
		lt.ThreadWait = 400 * time.Millisecond
	})
	lockstest.CheckTimes(t, locks.ThreadsKey("u"), 7*time.Second, 400*time.Millisecond, func(l locks.Locker) error {
		SetKeyLocker(l)
		defer SetKeyLocker(nil)
		return keyLock("u", func() error { return nil })
	})
}

// threading_lock_timeout bounds the whole hold, the wait included.
func TestTheKeyLockEndsAfterTheThreadTimeout(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.ThreadWait = 5 * time.Second
		lt.ThreadTimeout = 300 * time.Millisecond
	})
	SetKeyLocker(&lockstest.Timing{Busy: true})
	defer SetKeyLocker(nil)
	start := time.Now()
	err := keyLock("u", func() error { return nil })
	if took := time.Since(start); err == nil || took < 150*time.Millisecond || took > 2*time.Second {
		t.Errorf("key lock held: %v after %v, want refused after about the configured 300ms", err, took)
	}
}
