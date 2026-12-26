package backendapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// The admin index rebuild, optimise and cache purge take the folder lock for
// backend_api.index_rebuild_lock_ttl and wait index_rebuild_lock_wait.
func TestTheAdminIndexLockTakesTheConfiguredTimes(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.IndexRebuildTTL = 7 * time.Second
		lt.IndexRebuildWait = 400 * time.Millisecond
	})
	const user = "alice@example.com"
	for _, route := range []string{"rebuild", "optimize", "cache-purge"} {
		t.Run(route, func(t *testing.T) {
			lockstest.CheckTimes(t, locks.MailboxKey(user, "INBOX"), 7*time.Second, 400*time.Millisecond, func(l locks.Locker) error {
				ts, root := storageTestServer(t, func(o *Options) { o.Locker = l })
				uc, err := newAdminUserContext(t, ts, root, user)
				if err != nil {
					return err
				}
				defer uc.cleanup()
				if st, body := doJSON(t, ts, http.MethodPost, "/api/backend/index/"+route, "", map[string]any{"user": user, "folder": "INBOX"}); st != http.StatusOK {
					return fmt.Errorf("%s: %d %s", route, st, body)
				}
				return nil
			})
		})
	}
}

// A crypt job takes its lease for backend_api.crypt_job_lock_ttl and waits
// crypt_job_lock_wait for one another pod holds.
func TestACryptJobTakesTheConfiguredTimes(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.CryptJobTTL = 7 * time.Second
		lt.CryptJobWait = 400 * time.Millisecond
	})
	const user = "alice@example.com"
	lockstest.CheckTimes(t, locks.CryptJobKey(user), 7*time.Second, 400*time.Millisecond, func(l locks.Locker) error {
		ts, root := storageTestServer(t, func(o *Options) { o.Locker = l })
		uc, err := newAdminUserContext(t, ts, root, user)
		if err != nil {
			return err
		}
		defer uc.cleanup()
		if st, body := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/reencrypt", "", map[string]any{"user": user, "to": "plain"}); st != http.StatusAccepted {
			return fmt.Errorf("start: %d %s", st, body)
		}
		if v := waitCryptJob(t, ts.URL, user); v.State != "done" {
			return fmt.Errorf("job %s: %s", v.State, v.Error)
		}
		return nil
	})
}
