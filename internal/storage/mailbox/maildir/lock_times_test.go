package maildir

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/filelock"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The uidlist lock, the shared crypt lock and the crypt swap wait
// storage.maildir_uidlist_lock_wait and maildir_crypt_swap_lock_wait for a
// file another holder keeps.
func TestTheMaildirWaitsTakeTheirTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.MaildirUIDListWait, lt.MaildirCryptSwapWait = 300*time.Millisecond, 500*time.Millisecond
	})
	u := New().OpenUser(&mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir()}).(*userMailbox)
	if err := u.Init(); err != nil {
		t.Fatal(err)
	}
	waited := func(what, path string, want time.Duration, op func() (func(), error)) {
		t.Helper()
		h, err := filelock.Take(path, u.b.lockMethod, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release() //nolint:errcheck
		start := time.Now()
		release, err := op()
		if err == nil {
			release()
		}
		if took := time.Since(start); err == nil || took < want/2 || took > want+1500*time.Millisecond {
			t.Errorf("%s under a held lock: %v after %v, want refused after about the configured %v", what, err, took, want)
		}
	}
	list := filepath.Join(t.TempDir(), "yarilo-uidlist")
	waited("the uidlist", list+".lock", 300*time.Millisecond, func() (func(), error) { return u.dotlock(list) })
	waited("the shared crypt lock", u.cryptLockPath("INBOX"), 300*time.Millisecond, func() (func(), error) { return u.sharedCrypt("INBOX", "test") })
	waited("the crypt swap", u.cryptLockPath("INBOX"), 500*time.Millisecond, func() (func(), error) { return u.exclusiveCrypt("INBOX") })
}
