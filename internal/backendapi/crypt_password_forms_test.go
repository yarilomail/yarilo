package backendapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// formsRig is one user's mail sealed under a folder key, behind a backend API
// whose layer runs user_key: password with the server key mounted or not.
type formsRig struct {
	t      *testing.T
	info   *mailbox.UserInfo
	root   string // the store root, where the user key file lives
	server *age.X25519Identity
	store  *memKeyStore
}

func (f *formsRig) layer(mode string, withServer bool) *mailcrypt.Layer {
	o := mailcrypt.RingOptions{KeyType: keyfile.X25519, UserKey: mode, PasswordDerivations: 1}
	if withServer {
		o.ServerRecipient, o.ServerIdentities = f.server.Recipient(), []age.Identity{f.server}
	}
	if f.store != nil {
		o.Store = f.store
	}
	return mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(o)})
}

// newFormsRig makes alice's key under keyMode (with "pw" under password) and
// seals one message to her INBOX's folder key.
func newFormsRig(t *testing.T, keyMode string) *formsRig {
	t.Helper()
	server, _ := age.GenerateX25519Identity()
	f := &formsRig{t: t, server: server}
	if keyMode == "none" {
		f.store = &memKeyStore{m: map[string]string{}}
	}
	resolver := &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"}
	f.info, _ = resolver.UserInfo("alice@example.com", "")
	l := f.layer(keyMode, true)
	box := maildir.New(maildir.WithCrypt(l)).OpenUser(f.info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	release := func() {}
	if keyMode == "password" {
		var err error
		if release, err = box.(interface {
			UnlockUser([]byte, bool) (func(), error)
		}).UnlockUser([]byte("pw"), true); err != nil {
			t.Fatal(err)
		}
	}
	if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
		t.Fatal(err)
	}
	release()
	f.root = box.(interface{ StoreRoot() string }).StoreRoot()
	box.Close() //nolint:errcheck
	saveInto(t, f.info, l, "Subject: before\r\n\r\nsealed before the form\r\n")
	return f
}

// api is a backend API over the rig's mail, user_key: password.
func (f *formsRig) api(withServer bool) func(map[string]any) (int, string) {
	s := New(Options{
		Mailbox: maildir.New(maildir.WithCrypt(f.layer("password", withServer))), Index: file.New(),
		Resolver: &mailbox.Resolver{Root: filepath.Dir(filepath.Dir(f.info.Home)), HomeTemplate: "%d/%n"},
		Locker:   lockstest.Server(f.t)(),
		Namespaces: []config.NamespaceConfig{
			{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true},
		},
	})
	ts := httptest.NewServer(s.Handler())
	f.t.Cleanup(ts.Close)
	return func(body map[string]any) (int, string) {
		body["user"] = "alice@example.com"
		code, out := doJSON(f.t, ts, http.MethodPost, "/api/backend/crypt/user-key/password", "", body)
		return code, string(out)
	}
}

// reads opens the sealed message with a fresh layer of mode; under password
// the login password opens the key first.
func (f *formsRig) reads(mode, password string) bool {
	f.t.Helper()
	b := maildir.New(maildir.WithCrypt(f.layer(mode, mode != "password"))).OpenUser(f.info)
	defer b.Close() //nolint:errcheck
	if mode == "password" {
		rel, err := b.(interface {
			UnlockUser([]byte, bool) (func(), error)
		}).UnlockUser([]byte(password), false)
		if err != nil {
			return false
		}
		defer rel()
	}
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	folder, _ := idx.OpenFolder("INBOX", 0)
	msgs, _ := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	rc, err := mailboxbaseOpen(b, idx).OpenMessage("INBOX", msgs[0])
	if err != nil {
		return false
	}
	defer rc.Close() //nolint:errcheck
	got, _ := io.ReadAll(rc)
	return strings.Contains(string(got), "sealed before the form")
}

func (f *formsRig) protection() string {
	f.t.Helper()
	u, err := keyfile.ReadUser(f.root)
	if err != nil {
		f.t.Fatal(err)
	}
	if u == nil && f.store != nil {
		if text, ok, _ := f.store.Get("alice@example.com"); ok {
			if u, err = keyfile.ParseUser(text); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	if a := u.ActiveKey(); a != nil {
		return a.Protection
	}
	return ""
}

// Clear and protect (MAILCRYPT §14.8): a password key is cleared to the
// server key, then protected with a new password; mail sealed before either
// opens after each, and a wrong password, a second protect and a clear with
// nowhere to put the key change nothing.
func TestThePasswordRouteClearsAndProtects(t *testing.T) {
	f := newFormsRig(t, "password")
	post := f.api(true)

	if code, out := post(map[string]any{"old": "wrong", "clear": true}); code != http.StatusForbidden {
		t.Fatalf("clear with a wrong password: %d %s", code, out)
	}
	if f.protection() != "password" {
		t.Fatal("a refused clear changed the key")
	}
	if code, out := f.api(false)(map[string]any{"old": "pw", "clear": true}); code != http.StatusConflict ||
		!strings.Contains(out, "needs the server key") {
		t.Fatalf("clear without the server key or the dict: %d %s", code, out)
	}
	if code, out := post(map[string]any{"old": "pw", "new": "x", "clear": true}); code != http.StatusBadRequest {
		t.Fatalf("clear with a new password: %d %s", code, out)
	}

	if code, out := post(map[string]any{"old": "pw", "clear": true}); code != http.StatusOK {
		t.Fatalf("clear: %d %s", code, out)
	}
	if p := f.protection(); p != "server" {
		t.Fatalf("after clear the key is %q, want server", p)
	}
	if !f.reads("server", "") {
		t.Fatal("after clear the server key does not open mail sealed before it")
	}
	if code, out := post(map[string]any{"old": "pw", "new": "pw2"}); code != http.StatusConflict ||
		!strings.Contains(out, "no key wrapped by a password") {
		t.Fatalf("a change of a cleared key: %d %s", code, out)
	}

	if code, out := post(map[string]any{"new": "pw2"}); code != http.StatusOK {
		t.Fatalf("protect: %d %s", code, out)
	}
	if p := f.protection(); p != "password" {
		t.Fatalf("after protect the key is %q, want password", p)
	}
	if !f.reads("password", "pw2") || f.reads("password", "pw") || f.reads("server", "") {
		t.Fatal("after protect only the new password opens mail sealed before it")
	}
	if code, out := post(map[string]any{"new": "pw3"}); code != http.StatusConflict || !strings.Contains(out, "already wrapped") {
		t.Fatalf("a second protect: %d %s", code, out)
	}
}

// A none key lives in the METADATA dict: protect moves it to the user key
// file and drops the dict's entry; a clear with no server key mounted puts it
// back there and removes the file (MAILCRYPT §14.8).
func TestThePasswordRouteMovesANoneKey(t *testing.T) {
	f := newFormsRig(t, "none")
	if _, err := os.Stat(filepath.Join(f.root, keyfile.UserFile)); !os.IsNotExist(err) {
		t.Fatalf("a none key on the mail volume: %v", err)
	}
	post := f.api(false)
	if code, out := post(map[string]any{"new": "pw"}); code != http.StatusOK {
		t.Fatalf("protect: %d %s", code, out)
	}
	if _, ok, _ := f.store.Get("alice@example.com"); ok {
		t.Fatal("protect left the dict's entry")
	}
	if p := f.protection(); p != "password" || !f.reads("password", "pw") {
		t.Fatalf("after protect: %q, or the password does not open the mail", p)
	}
	if code, out := post(map[string]any{"old": "pw", "clear": true}); code != http.StatusOK {
		t.Fatalf("clear: %d %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(f.root, keyfile.UserFile)); !os.IsNotExist(err) {
		t.Fatalf("clear into the dict left the user key file: %v", err)
	}
	if p := f.protection(); p != "none" || !f.reads("none", "") {
		t.Fatalf("after clear: %q, or the dict's key does not open the mail", p)
	}
}

// Protect rewraps the server and none keys only: an older password key, one
// a reset left, stays wrapped by its own password, and the protect succeeds.
func TestProtectLeavesAnOldPasswordKey(t *testing.T) {
	f := newFormsRig(t, "password")
	u, err := keyfile.ReadUser(f.root)
	if err != nil {
		t.Fatal(err)
	}
	old := u.Active
	box := maildir.New(maildir.WithCrypt(f.layer("server", true))).OpenUser(f.info)
	if _, _, err := box.(mailbox.UserKeyGenerator).GenerateUserKey(nil, nil); err != nil {
		t.Fatal(err)
	}
	box.Close() //nolint:errcheck
	if p := f.protection(); p != "server" {
		t.Fatalf("the new key is %q, want server", p)
	}
	if code, out := f.api(true)(map[string]any{"new": "pw2"}); code != http.StatusOK {
		t.Fatalf("protect beside an old password key: %d %s", code, out)
	}
	u, err = keyfile.ReadUser(f.root)
	if err != nil {
		t.Fatal(err)
	}
	k := u.Key(old)
	if k == nil || k.Protection != "password" {
		t.Fatalf("the old key after protect: %+v", k)
	}
	if _, err := k.IdentityWithPassword([]byte("pw")); err != nil {
		t.Fatalf("the old key no longer opens with its own password: %v", err)
	}
	if a := u.ActiveKey(); a.Protection != "password" || a.Public == old {
		t.Fatalf("the active key after protect: %+v", a)
	}
}
