package backendapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The ACL routes and the key copies (MAILCRYPT §14.7): under server the ACL
// alone decides, so a grant to bob or to anyone writes no copy and is not
// refused; under password the API holds no key and every grant that names a
// reader is 409 (reviewer, 2026-12-06).
func TestTheACLRoutesKeepTheKeyCopies(t *testing.T) {
	for _, mode := range []string{"server", "password"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
			server, _ := age.GenerateX25519Identity()
			layer := func() *mailcrypt.Layer {
				return mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
					KeyType: keyfile.X25519, UserKey: mode, PasswordDerivations: 1,
					ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})
			}
			keyed := func(user string) *mailbox.UserInfo {
				info, _ := resolver.UserInfo(user, "")
				box := maildir.New(maildir.WithCrypt(layer())).OpenUser(info)
				if err := box.Init(); err != nil {
					t.Fatal(err)
				}
				defer box.Close() //nolint:errcheck
				if mode == "password" {
					release, err := box.(interface {
						UnlockUser([]byte, bool) (func(), error)
					}).UnlockUser([]byte("pw"), true)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
				}
				if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
					t.Fatal(err)
				}
				return info
			}
			alice := keyed("alice@example.com")
			keyed("bob@example.com")
			s := New(Options{
				Mailbox: maildir.New(maildir.WithCrypt(layer())), Index: file.New(), Resolver: resolver,
				Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}},
			})
			ts := httptest.NewServer(s.Handler())
			t.Cleanup(ts.Close)
			apply := func(id string) (int, string) {
				code, b := doJSON(t, ts, http.MethodPost, "/api/backend/acl/apply", "", map[string]any{
					"user": "alice@example.com", "folder": "INBOX", "identifier": id, "rights": "lr", "mode": "add"})
				return code, string(b)
			}
			dir := maildir.New(maildir.WithCrypt(layer())).OpenUser(alice).(interface{ CryptFolderDir(string) string }).CryptFolderDir("INBOX")

			code, body := apply("bob@example.com")
			if mode == "password" {
				if code != http.StatusConflict || !strings.Contains(body, "holds no user key") {
					t.Fatalf("a grant under password: %d %s", code, body)
				}
				return
			}
			f, _ := keyfile.ReadFolder(dir)
			if code != http.StatusOK || len(f.Shares) != 0 {
				t.Fatalf("a grant to bob under server: %d %s, copies %+v", code, body, f.Shares)
			}
			if code, body := apply("anyone"); code != http.StatusOK {
				t.Fatalf("a grant to anyone under server: %d %s", code, body)
			}
		})
	}
}
