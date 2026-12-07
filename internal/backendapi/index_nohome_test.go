package backendapi

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Every backend index command (reviewer, 2026-12-07): an account the userdb
// knows with no mail yet answers 200 "nothing to do", so a run over every
// account does not end with errors on sound ones; an account the userdb does
// not know stays an error, 404; an account with mail runs the command.
func TestIndexCommandsOnAnAccountWithoutMail(t *testing.T) {
	root := t.TempDir()
	udb := &stubIteratorUserdb{users: map[string]*protocol.UserInfo{
		"empty@example.com": {Username: "empty@example.com", Home: filepath.Join(root, "example.com", "empty")},
		"mail@example.com":  {Username: "mail@example.com", Home: filepath.Join(root, "example.com", "mail")},
	}}
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	info, _ := resolver.UserInfo("mail@example.com", filepath.Join(root, "example.com", "mail"))
	box := maildir.New().OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	box.Close() //nolint:errcheck
	s := New(Options{
		Mailbox: maildir.New(), Index: file.New(), Resolver: resolver, AuthClient: spawnAuthMaster(t, udb),
		Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	for _, route := range []string{"dump", "rebuild", "rebuild-storage", "check", "optimize", "cache-purge", "rebuild-guid-store"} {
		post := func(user string) (int, string) {
			code, b := doJSON(t, ts, http.MethodPost, "/api/backend/index/"+route, "", map[string]any{"user": user, "folder": "INBOX"})
			return code, string(b)
		}
		if code, body := post("empty@example.com"); code != http.StatusOK || !strings.Contains(body, `"nothing_to_do":true`) {
			t.Errorf("%s, a known account without mail: %d %s", route, code, body)
		}
		if code, body := post("nobody@example.com"); code != http.StatusNotFound || !strings.Contains(body, "user not found") {
			t.Errorf("%s, an account the userdb does not know: %d %s", route, code, body)
		}
		if _, body := post("mail@example.com"); strings.Contains(body, "nothing_to_do") {
			t.Errorf("%s, an account with mail was skipped: %s", route, body)
		}
	}
}
