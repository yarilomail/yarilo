package mdbox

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

// The folder lock asks for storage.mail_lock_ttl and waits
// storage.mail_lock_wait: values no constant had.
func TestTheFolderLockTakesItsTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL, lt.MailWait = 7*time.Second, 150*time.Millisecond })
	rec := &lockstest.Timing{}
	mb := New(WithLocker(rec)).OpenUser(&mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir()}).(*userMailbox)
	if err := mb.Init(); err != nil {
		t.Fatal(err)
	}
	if err := mb.HoldFolder("INBOX", "test", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	ttls := rec.TTLs("mbox:")
	if len(ttls) == 0 {
		t.Fatal("no folder lock was asked for")
	}
	for _, ttl := range ttls {
		if ttl != 7*time.Second {
			t.Errorf("folder lock lease %v, want storage.mail_lock_ttl 7s", ttl)
		}
	}
	rec.Busy = true
	start := time.Now()
	err := mb.HoldFolder("INBOX", "test", func() error { return nil })
	if took := time.Since(start); err == nil || took < 100*time.Millisecond || took > 2*time.Second {
		t.Errorf("a held folder: %v after %v, want refused after about storage.mail_lock_wait 150ms", err, took)
	}
}

// The map lock of a storage rebuild asks for storage.mdbox_rebuild_lock_ttl and
// waits storage.mdbox_rebuild_lock_wait.
func TestTheRebuildLockTakesItsTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.MdboxRebuildTTL, lt.MdboxRebuildWait = 7*time.Second, 300*time.Millisecond
	})
	home := t.TempDir()
	lockstest.CheckTimes(t, "mdboxmap:", 7*time.Second, 300*time.Millisecond, func(l locks.Locker) error {
		u := New(WithLocker(l)).OpenUser(&mailbox.UserInfo{Username: "u@example.com", Home: home}).(*userMailbox)
		return u.withMapLock(func(context.Context) error { return nil })
	})
}
