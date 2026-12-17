package file

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// waited runs op and checks it gave up after about want.
func waited(t *testing.T, what string, want time.Duration, op func() error) {
	t.Helper()
	start := time.Now()
	err := op()
	if took := time.Since(start); took < want/2 || took > want+1500*time.Millisecond {
		t.Errorf("%s under a held lock: %v after %v, want about the configured %v", what, err, took, want)
	}
}

// The journal's three waits are storage.index_log_lock_wait,
// index_stump_lock_wait_ms and index_guid_rebuild_lock_wait: values no
// default has, against a lock another instance holds.
func TestTheIndexWaitsTakeTheirTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.IndexLogWait, lt.IndexStumpWait, lt.IndexGUIDRebuildWait = 300*time.Millisecond, 400*time.Millisecond, 500*time.Millisecond
	})
	home := t.TempDir()
	holder, inbox := instance(t, home)
	waiter, _ := instance(t, home)
	held, err := holder.state(inbox)
	must(t, err)
	mine, err := waiter.state(inbox)
	must(t, err)
	release, err := held.holdJournalFor("test", time.Second)
	must(t, err)
	waited(t, "the mutation log", 300*time.Millisecond, func() error {
		r, err := mine.holdJournal("test")
		if err == nil {
			r()
		}
		return err
	})
	waited(t, "a stump", 400*time.Millisecond, func() error { mine.dropStump(0, 0); return nil })
	release()

	id, err := holder.openGUIDStore()
	must(t, err)
	store, err := holder.state(id)
	must(t, err)
	release, err = store.holdJournalFor("test", time.Second)
	must(t, err)
	defer release()
	wid, err := waiter.openGUIDStore()
	must(t, err)
	wstore, err := waiter.state(wid)
	must(t, err)
	waited(t, "the GUID store rebuild", 500*time.Millisecond, func() error {
		r, err := waiter.holdGUIDStoreForRebuild(wstore)
		if err == nil {
			r()
		}
		return err
	})
}

// The index lock of a foreign-name adoption and the folder lock of a cache
// expunge take storage.mail_lock_ttl and mail_lock_wait.
func TestTheIndexServiceLocksTakeTheirTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL, lt.MailWait = 7*time.Second, 300*time.Millisecond })
	open := func(l locks.Locker) *userIndex {
		return New(WithLocker(l)).OpenUser(&mailbox.UserInfo{Username: testUser, Home: t.TempDir()}).(*userHandle).ui
	}
	t.Run("adoption", func(t *testing.T) {
		lockstest.CheckTimes(t, "idx:", 7*time.Second, 300*time.Millisecond, func(l locks.Locker) error {
			return open(l).AdoptForeignNames()
		})
	})
	t.Run("cache expunge", func(t *testing.T) {
		lockstest.CheckTimes(t, "mbox:", 7*time.Second, 300*time.Millisecond, func(l locks.Locker) error {
			release, err := open(l).holdCachePair(filepath.Join(t.TempDir(), "cache"), "INBOX")
			if err == nil {
				release()
			}
			return err
		})
	})
}
