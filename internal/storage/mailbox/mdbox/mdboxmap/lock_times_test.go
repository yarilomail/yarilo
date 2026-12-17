package mdboxmap

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// The map lock asks for storage.mail_lock_ttl and waits storage.mail_lock_wait.
func TestTheMapLockTakesItsTimesFromTheConfig(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL, lt.MailWait = 7*time.Second, 150*time.Millisecond })
	rec := &lockstest.Timing{}
	m, err := Open(t.TempDir(), "alice@example.com", WithLocker(rec), WithOwner("test.bin/1/alice@example.com/s1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AppendRecord(1, 0, 10, [16]byte{1}); err != nil {
		t.Fatal(err)
	}
	ttls := rec.TTLs("mdboxmap:")
	if len(ttls) == 0 {
		t.Fatal("no map lock was asked for")
	}
	for _, ttl := range ttls {
		if ttl != 7*time.Second {
			t.Errorf("map lock lease %v, want storage.mail_lock_ttl 7s", ttl)
		}
	}
	rec.Busy = true
	start := time.Now()
	_, err = m.AppendRecord(1, 0, 10, [16]byte{2})
	if took := time.Since(start); err == nil || took < 100*time.Millisecond || took > 2*time.Second {
		t.Errorf("a held map: %v after %v, want refused after about storage.mail_lock_wait 150ms", err, took)
	}
}
