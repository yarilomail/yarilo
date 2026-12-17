package uidvalidity

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// The uidvalidity lock takes storage.mail_lock_ttl and mail_lock_wait.
func TestTheUIDValidityLockTakesItsTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL, lt.MailWait = 7*time.Second, 300*time.Millisecond })
	dir := t.TempDir()
	lockstest.CheckTimes(t, "", 7*time.Second, 300*time.Millisecond, func(l locks.Locker) error {
		_, err := New(dir, "u", locks.Owner("u", "s1"), l).Next(0)
		return err
	})
}
