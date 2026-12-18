package backendapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

const newUser = "new@example.com"

var createDrivers = map[string]func() mailbox.MailboxBackend{
	"maildir": func() mailbox.MailboxBackend { return maildir.New() },
	"sdbox":   func() mailbox.MailboxBackend { return dboxv2.New() },
	"mdbox":   func() mailbox.MailboxBackend { return mdbox.New() },
}

// createFixture is a backend API whose userdb knows newUser, on one driver.
type createFixture struct {
	ts   *httptest.Server
	udb  *stubIteratorUserdb
	info *mailbox.UserInfo
	mb   mailbox.MailboxBackend
}

func newCreateFixture(t *testing.T, driver string, locker locks.Locker) *createFixture {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "example.com", "new")
	udb := &stubIteratorUserdb{users: map[string]*protocol.UserInfo{newUser: {Username: newUser, Home: home}}}
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	info, err := resolver.UserInfo(newUser, home)
	if err != nil {
		t.Fatal(err)
	}
	mb := createDrivers[driver]()
	s := New(Options{
		Mailbox: mailbox.Validating(mb, mailbox.DefaultNameRules()), Index: file.New(), Resolver: resolver,
		AuthClient: spawnAuthMaster(t, udb), Locker: locker,
		Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &createFixture{ts: ts, udb: udb, info: info, mb: mb}
}

func (f *createFixture) create(t *testing.T, user string) (int, string) {
	t.Helper()
	code, body := doJSON(t, f.ts, http.MethodPost, "/api/backend/user/create", "", map[string]any{"user": user})
	return code, string(body)
}

// structure says whether the store has INBOX and the index has its entry.
func (f *createFixture) structure(t *testing.T) (inbox, index bool) {
	t.Helper()
	box := f.mb.OpenUser(f.info)
	defer box.Close() //nolint:errcheck
	inbox, err := box.FolderExists("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	st, err := idx.FolderStamp("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	return inbox, st.BaseSize >= 0 || st.LogSize >= 0
}

// On each driver a user the userdb knows gets INBOX and its index entry; a
// second call finds them and changes nothing.
func TestUserCreateMakesTheStructure(t *testing.T) {
	for driver := range createDrivers {
		t.Run(driver, func(t *testing.T) {
			f := newCreateFixture(t, driver, lockstest.Server(t)())
			if inbox, index := f.structure(t); inbox || index {
				t.Fatalf("before the call: INBOX %v, index %v", inbox, index)
			}
			if code, body := f.create(t, newUser); code != http.StatusOK {
				t.Fatalf("create: %d %s", code, body)
			}
			if inbox, index := f.structure(t); !inbox || !index {
				t.Fatalf("after the call: INBOX %v, index %v; want both", inbox, index)
			}
			if code, body := f.create(t, newUser); code != http.StatusConflict {
				t.Errorf("second call: %d %s, want 409", code, body)
			}
		})
	}
}

// An INBOX a login already made is answered 409 without taking any lock: the
// check comes first.
func TestUserCreateOnAnExistingInboxTakesNoLock(t *testing.T) {
	rec := &lockstest.Timing{}
	f := newCreateFixture(t, "sdbox", rec)
	box := f.mb.OpenUser(f.info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	box.Close() //nolint:errcheck
	if code, body := f.create(t, newUser); code != http.StatusConflict {
		t.Fatalf("INBOX a login made: %d %s, want 409", code, body)
	}
	if ttls := rec.TTLs(""); len(ttls) != 0 {
		t.Errorf("took %d locks for a structure already there, want none", len(ttls))
	}
}

// The create lock takes backend_api.user_lock_ttl and waits user_lock_wait.
func TestUserCreateLockTakesTheConfiguredTimes(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.UserTTL = 7 * time.Second
		lt.UserWait = 400 * time.Millisecond
	})
	lockstest.CheckTimes(t, locks.UserCreateKey(newUser), 7*time.Second, 400*time.Millisecond, func(l locks.Locker) error {
		f := newCreateFixture(t, "maildir", l)
		if code, body := f.create(t, newUser); code != http.StatusOK {
			return errors.New(body)
		}
		return nil
	})
}

// Two calls at once: one makes the structure, the other is told it is there.
func TestTwoUserCreatesAtOnce(t *testing.T) {
	for driver := range createDrivers {
		t.Run(driver, func(t *testing.T) {
			f := newCreateFixture(t, driver, lockstest.Server(t)())
			var wg sync.WaitGroup
			codes := make([]int, 2)
			start := make(chan struct{})
			for i := range codes {
				wg.Go(func() {
					<-start
					codes[i], _ = f.create(t, newUser)
				})
			}
			close(start)
			wg.Wait()
			got := map[int]int{}
			for _, c := range codes {
				got[c]++
			}
			if got[http.StatusOK] != 1 || got[http.StatusConflict] != 1 {
				t.Errorf("two calls at once answered %v, want one 200 and one 409", codes)
			}
		})
	}
}

// A user the userdb does not know is 404 and leaves nothing on disk; a userdb
// that does not answer is 503; no user is 400.
func TestUserCreateRefusals(t *testing.T) {
	f := newCreateFixture(t, "maildir", nil)
	if code, body := f.create(t, "nobody@example.com"); code != http.StatusNotFound {
		t.Errorf("unknown user: %d %s, want 404", code, body)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.info.Home), "nobody")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unknown user left a home: %v", err)
	}
	if code, body := f.create(t, ""); code != http.StatusBadRequest {
		t.Errorf("no user: %d %s, want 400", code, body)
	}
	f.udb.lookErr = errors.New("userdb down")
	if code, body := f.create(t, newUser); code != http.StatusServiceUnavailable {
		t.Errorf("userdb down: %d %s, want 503", code, body)
	}
	if inbox, index := f.structure(t); inbox || index {
		t.Errorf("refusals made INBOX %v, index %v", inbox, index)
	}
}

// failingRenewals fails every renewal once out is set.
type failingRenewals struct {
	locks.Locker
	out atomic.Bool
}

func (l *failingRenewals) Renew(ctx context.Context, id string, ttl time.Duration) error {
	if l.out.Load() {
		return errors.New("locks: service unavailable: down")
	}
	return l.Locker.Renew(ctx, id, ttl)
}

// A create whose lock was lost writes nothing.
func TestAUserCreateThatLostItsLockWritesNothing(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.UserTTL, lt.UserWait = 300*time.Millisecond, time.Second })
	l := &failingRenewals{Locker: lockstest.Server(t)()}
	f := newCreateFixture(t, "sdbox", l)
	t.Cleanup(func() { userCreateHeld = func() {} })
	userCreateHeld = func() {
		l.out.Store(true)
		time.Sleep(locktimes.Get().UserTTL + 300*time.Millisecond)
	}
	if code, body := f.create(t, newUser); code != http.StatusInternalServerError {
		t.Errorf("lock lost: %d %s, want 500", code, body)
	}
	if _, err := os.Stat(f.info.Home); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a create that lost its lock wrote the home: %v", err)
	}
}
