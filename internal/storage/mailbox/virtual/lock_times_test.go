package virtual

import (
	"context"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A virtual mailbox's sync lock asks for storage.virtual_sync_lock_ttl and
// waits storage.virtual_sync_lock_wait.
func TestTheSyncLockTakesItsTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.VirtualSyncTTL, lt.VirtualSyncWait = 7*time.Second, 300*time.Millisecond })
	u := &userMailbox{info: &mailbox.UserInfo{Username: "u@example.com", SessionID: "s"}}
	lockstest.CheckTimes(t, "vsync:", 7*time.Second, 300*time.Millisecond, func(l locks.Locker) error {
		return u.withSyncLock(l, "Virtual/All", func(context.Context) error { return nil })
	})
}
