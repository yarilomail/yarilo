package maildir

import (
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// SetUIDListLockWait shortens the wait a test spends proving that a held lock
// stops a write.
func SetUIDListLockWait(d time.Duration) func() {
	prev := locktimes.Get()
	next := prev
	next.MaildirUIDListWait = d
	locktimes.Set(next)
	return func() { locktimes.Set(prev) }
}
