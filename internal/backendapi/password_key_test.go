package backendapi

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func passwordLayer() *mailcrypt.Layer {
	return mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1})})
}

// Under user_key: password the backend API brings no password: a message
// read answers 409 naming the cause, not 500 (MAILCRYPT §14.4).
func TestAMessageReadUnderALockedKeyAnswers409(t *testing.T) {
	root := t.TempDir()
	const user = "alice@example.com"
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	info, _ := resolver.UserInfo(user, "")

	// The user's session, in another process: it holds the key and writes.
	writer := passwordLayer()
	box := maildir.New(maildir.WithCrypt(writer)).OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	release, err := box.(interface {
		UnlockUser([]byte, bool) (func(), error)
	}).UnlockUser([]byte("pw"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
		t.Fatal(err)
	}
	box.Close() //nolint:errcheck
	saveInto(t, info, writer, "Subject: sealed\r\n\r\nbody\r\n")

	s := New(Options{
		Mailbox:  maildir.New(maildir.WithCrypt(passwordLayer())),
		Index:    file.New(),
		Resolver: resolver,
		Namespaces: []config.NamespaceConfig{
			{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true},
		},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	code, out := getMessage(t, ts, map[string]any{"user": user, "folder": "INBOX", "uid": 1, "mode": "raw"})
	if code != http.StatusConflict || !strings.Contains(out, "the user's key is locked") {
		t.Fatalf("a read under a locked key: %d %s", code, out)
	}
}

// Under user_key: password the re-encryption job is refused for the user: it
// opens each body, and nothing here holds the key (MAILCRYPT §14.4).
func TestReencryptIsRefusedInPasswordMode(t *testing.T) {
	root := t.TempDir()
	layer := passwordLayer()
	s := New(Options{
		Mailbox:  maildir.New(maildir.WithCrypt(layer)),
		Index:    file.New(),
		Resolver: &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
		Crypt:    layer,
		Locker:   lockstest.Server(t)(),
		Namespaces: []config.NamespaceConfig{
			{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true},
		},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	code, out := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/reencrypt", "", map[string]any{"user": "alice@example.com"})
	if code != http.StatusConflict || !strings.Contains(string(out), "password mode") {
		t.Fatalf("reencrypt in password mode: %d %s", code, out)
	}
}

// POST /crypt/user-key/password (MAILCRYPT §14.8): a wrong old password is
// 403 and changes nothing; the right one re-wraps the key, and the new
// password then opens mail sealed before the change, the old one no longer;
// a user with no password-wrapped key is 409, and so is one whose key a job
// is using. Neither password reaches a log line or an answer.
func TestTheUserKeyPasswordRoute(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	root := t.TempDir()
	const user = "alice@example.com"
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	info, _ := resolver.UserInfo(user, "")
	locker := lockstest.Server(t)()

	// The first login, in a session's process, makes the key; mail is sealed.
	writer := passwordLayer()
	box := maildir.New(maildir.WithCrypt(writer)).OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	release, err := box.(interface {
		UnlockUser([]byte, bool) (func(), error)
	}).UnlockUser([]byte("old-secret"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
		t.Fatal(err)
	}
	release()
	box.Close() //nolint:errcheck
	saveInto(t, info, writer, "Subject: before\r\n\r\nsealed before the change\r\n")

	s := New(Options{
		Mailbox:  maildir.New(maildir.WithCrypt(passwordLayer())),
		Index:    file.New(),
		Resolver: resolver,
		Locker:   locker,
		Namespaces: []config.NamespaceConfig{
			{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true},
		},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	post := func(body any) (int, string) {
		code, out := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/user-key/password", "", body)
		return code, string(out)
	}
	opens := func(password string) bool {
		t.Helper()
		l := passwordLayer()
		b := maildir.New(maildir.WithCrypt(l)).OpenUser(info)
		defer b.Close() //nolint:errcheck
		rel, err := b.(interface {
			UnlockUser([]byte, bool) (func(), error)
		}).UnlockUser([]byte(password), false)
		if err != nil {
			return false
		}
		defer rel()
		idx := file.New().OpenUser(info)
		defer idx.Close() //nolint:errcheck
		f, _ := idx.OpenFolder("INBOX", 0)
		msgs, _ := idx.GetMessages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
		rc, err := mailboxbaseOpen(b, idx).OpenMessage("INBOX", msgs[0])
		if err != nil {
			return false
		}
		got, _ := io.ReadAll(rc)
		rc.Close() //nolint:errcheck
		return strings.Contains(string(got), "sealed before the change")
	}

	if code, out := post(map[string]any{"user": user, "old": "wrong-secret", "new": "new-secret"}); code != http.StatusForbidden {
		t.Fatalf("a wrong old password: %d %s", code, out)
	}
	if !opens("old-secret") || opens("new-secret") {
		t.Fatal("a refused change changed the key")
	}
	if code, out := post(map[string]any{"user": user, "old": "old-secret", "new": "new-secret"}); code != http.StatusOK {
		t.Fatalf("the change: %d %s", code, out)
	}
	if !opens("new-secret") || opens("old-secret") {
		t.Fatal("after the change the new password does not open mail sealed before it, or the old one still does")
	}

	if code, out := post(map[string]any{"user": "nokey@example.com", "old": "a", "new": "b"}); code != http.StatusConflict ||
		!strings.Contains(out, "no key wrapped by a password") {
		t.Fatalf("a user with no key: %d %s", code, out)
	}

	s.crypt.mu.Lock()
	s.crypt.byUser = map[string]*cryptJob{jobKey(user, cryptStatus): {State: "running"}}
	s.crypt.mu.Unlock()
	if code, out := post(map[string]any{"user": user, "old": "new-secret", "new": "third-secret"}); code != http.StatusConflict ||
		!strings.Contains(out, "busy") {
		t.Fatalf("a key a job is using: %d %s", code, out)
	}
	s.crypt.mu.Lock()
	s.crypt.byUser = nil
	s.crypt.mu.Unlock()

	// A body that is not JSON, holding what could be a password, is refused
	// without being quoted back.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/backend/crypt/user-key/password",
		strings.NewReader(`{"user":"a","old":"x`+"\x01"+`zzsecret`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusBadRequest || strings.Contains(string(b), "zzsecret") || strings.Contains(string(b), "\\u0001") {
		t.Fatalf("a malformed body: %d %s", resp.StatusCode, b)
	}

	for _, secret := range []string{"old-secret", "new-secret", "wrong-secret", "third-secret", "zzsecret"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("a password reached the log: %s", secret)
		}
	}
}

func mailboxbaseOpen(store mailbox.UserMailbox, idx mailbox.UserIndex) *mailboxbase.Box {
	return mailboxbase.Open(store, idx)
}
