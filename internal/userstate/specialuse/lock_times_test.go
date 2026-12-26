package specialuse

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// The special-use lock takes storage.mail_lock_ttl and mail_lock_wait.
func TestTheSpecialUseLockTakesItsTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL, lt.MailWait = 7*time.Second, 300*time.Millisecond })
	home := t.TempDir()
	lockstest.CheckTimes(t, "", 7*time.Second, 300*time.Millisecond, func(l locks.Locker) error {
		return New(home, "u", locks.Owner("u", "s1"), l, nil).Set("Work", `\Archive`)
	})
}
