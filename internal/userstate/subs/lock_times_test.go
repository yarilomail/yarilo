package subs

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// The subscriptions lock takes storage.mail_lock_ttl and mail_lock_wait.
func TestTheSubscriptionsLockTakesItsTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL, lt.MailWait = 7*time.Second, 300*time.Millisecond })
	home := t.TempDir()
	lockstest.CheckTimes(t, "", 7*time.Second, 300*time.Millisecond, func(l locks.Locker) error {
		return New(home, "subscriptions", "u", locks.Owner("u", "s1"), l).Add("Work")
	})
}
