package jmap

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

// Uploads, identities and submissions take protocol.jmap.jmap_lock_ttl and
// wait jmap_lock_wait.
func TestTheJMAPLocksTakeTheConfiguredTimes(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.JMAPTTL = 7 * time.Second
		lt.JMAPWait = 400 * time.Millisecond
	})
	ctx := locks.WithSite(context.Background(), "test")
	h := &userHandle{user: "u", info: &mailbox.UserInfo{Username: "u", Home: t.TempDir()}}
	server := func(l locks.Locker) *Server {
		return &Server{opts: Options{Storage: &Storage{Locker: l}, Submission: &Submission{}}}
	}

	t.Run("upload", func(t *testing.T) {
		lockstest.CheckTimes(t, "jmapblobs:u", 7*time.Second, 400*time.Millisecond, func(l locks.Locker) error {
			st := &uploadStore{dir: t.TempDir(), user: "u", owner: locks.Owner("u", "test"), locker: l}
			return st.locked(ctx, func() error { return nil })
		})
	})
	t.Run("identities", func(t *testing.T) {
		lockstest.CheckTimes(t, locks.IdentitiesKey("u"), 7*time.Second, 400*time.Millisecond, func(l locks.Locker) error {
			return server(l).withIdentities(ctx, h, func(*storedIdentities) (bool, error) { return false, nil })
		})
	})
	t.Run("submissions", func(t *testing.T) {
		lockstest.CheckTimes(t, locks.SubmissionsKey("u"), 7*time.Second, 400*time.Millisecond, func(l locks.Locker) error {
			return server(l).withRecords(ctx, h, func(*submissionRecords) (bool, error) { return false, nil })
		})
	})
}
