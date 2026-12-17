package acl

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The ACL file and list locks take storage.mail_lock_ttl and mail_lock_wait.
func TestTheACLLocksTakeTheirTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL, lt.MailWait = 7*time.Second, 300*time.Millisecond })
	bob := mailbox.ACL{{Identifier: mailbox.Identifier{Type: mailbox.IDUser, Name: "bob"}, Rights: "lr"}}
	t.Run("file", func(t *testing.T) {
		home := t.TempDir()
		lockstest.CheckTimes(t, "", 7*time.Second, 300*time.Millisecond, func(l locks.Locker) error {
			s := New(home, "", "maildir", "/", "", "u", locks.Owner("u", "s1"), Policy{}, l)
			return s.Update("Work", func(mailbox.ACL) (mailbox.ACL, error) { return bob, nil })
		})
	})
	t.Run("list", func(t *testing.T) {
		home := t.TempDir()
		lockstest.CheckTimes(t, "", 7*time.Second, 300*time.Millisecond, func(l locks.Locker) error {
			return New(home, "", "maildir", "/", "", "u", locks.Owner("u", "s1"), Policy{}, l).ListUpdate("Work", bob)
		})
	})
}
