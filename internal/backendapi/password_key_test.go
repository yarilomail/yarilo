package backendapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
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
