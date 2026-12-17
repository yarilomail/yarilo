package msgcache

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// The cache window's lock asks for storage.mail_lock_ttl and waits
// storage.mail_lock_wait before it serves uncached.
func TestTheCacheLockTakesItsTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL, lt.MailWait = 7*time.Second, 300*time.Millisecond })
	idx, fid := sharedFolder(t, lockServer(t)())
	rec := &lockstest.Timing{}
	Open(idx, fid, Options{Locker: rec, User: "u@example.com", SessionID: "s", Folder: "INBOX"}).Close()
	ttls := rec.TTLs("mbox:")
	if len(ttls) == 0 {
		t.Fatal("no cache lock was asked for")
	}
	for _, ttl := range ttls {
		if ttl != 7*time.Second {
			t.Errorf("cache lock lease %v, want storage.mail_lock_ttl 7s", ttl)
		}
	}
	start := time.Now()
	Open(idx, fid, Options{Locker: &lockstest.Timing{Busy: true}, User: "u@example.com", SessionID: "s", Folder: "INBOX"}).Close()
	if took := time.Since(start); took < 150*time.Millisecond || took > 2*time.Second {
		t.Errorf("a held cache lock was waited for %v, want about storage.mail_lock_wait 300ms", took)
	}
}
