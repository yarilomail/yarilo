package backendapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbuild"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/file" // the file driver
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The re-encryption job and the key routes, built as backend-api builds them:
// keys: folder, user_key: server, the METADATA dict a file in the user's home.
// A user with no key yet gets one from the job and from folder-key generate;
// neither asks the dict, which a request carrying no home cannot read
// (docs-internal#397).
func TestTheJobAndKeyRoutesDoNotAskAHomeDict(t *testing.T) {
	dir := t.TempDir()
	server, _ := age.GenerateX25519Identity()
	write := func(name, data string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := config.Defaults()
	sc := cfg.Storage
	sc.MailCrypt.Write, sc.MailCrypt.PublicKey, sc.MailCrypt.PrivateKeys = "age", "", ""
	sc.MailCrypt.Keys, sc.MailCrypt.KeyType, sc.MailCrypt.UserKey = "folder", keyfile.X25519, "server"
	sc.MailCrypt.ServerPublicKey = write("spub", server.Recipient().String())
	sc.MailCrypt.ServerPrivateKeys = write("spriv", server.String())
	sc.MailTempDir = filepath.Join(dir, "tmp")
	cfg.Storage = sc
	const path = "%h/yarilo-metadata.json"
	cfg.Dicts = map[string]config.DictConfig{"metadata": {Driver: "file", Settings: map[string]any{"path": path}}}
	d, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": path}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	mailboxbuild.SetMetadataDict(cfg, d)
	t.Cleanup(func() { mailboxbuild.SetMetadataDict(&config.Config{}, nil) })

	root := filepath.Join(dir, "mail")
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	// A plaintext message for a user with no key, saved before folder keys.
	plainUser, _ := resolver.UserInfo("plain@example.com", "")
	saveWith(t, maildir.New(), plainUser, "Subject: p\r\n\r\nin the clear\r\n")
	keyless, _ := resolver.UserInfo("keyless@example.com", "")
	saveWith(t, maildir.New(), keyless, "Subject: k\r\n\r\nalso clear\r\n")

	locker := lockstest.Server(t)()
	s := New(Options{
		Mailbox: mailboxbuild.ByDriver("maildir", sc, locker), Index: file.New(), Crypt: mailboxbuild.CryptLayer(sc),
		Resolver: resolver, Locker: locker,
		Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	if code, out := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/reencrypt", "", map[string]any{"user": "plain@example.com", "to": "age"}); code != http.StatusAccepted {
		t.Fatalf("reencrypt: %d %s", code, out)
	}
	if v := pollCryptJob(t, ts.URL, "plain@example.com"); v.Rewritten != 1 || v.Failed != 0 {
		t.Fatalf("the job for a user with no key: %+v", v)
	}
	code, out := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/folder-key/generate", "", map[string]any{"user": "keyless@example.com", "folders": []string{"INBOX"}})
	if code != http.StatusOK || strings.Contains(string(out), "home") {
		t.Fatalf("folder-key generate for a user with no key: %d %s", code, out)
	}
}
