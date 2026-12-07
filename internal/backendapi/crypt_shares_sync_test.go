package backendapi

import (
	"encoding/json"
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

// crypt shares sync (MAILCRYPT §14.7, §14.8): under server a reader with a
// mail key gets a copy of the folder's key, wrapped to their own key, and the
// copy opens the key; anyone and a reader without a key are listed as losing
// the folder; under password the sync is refused.
func TestSharesSyncMakesTheCopiesBeforeTheMove(t *testing.T) {
	root := t.TempDir()
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	server, _ := age.GenerateX25519Identity()
	roots := map[string]string{}
	readers := func(mailcrypt.FolderRef) ([]mailcrypt.Grantee, error) {
		return []mailcrypt.Grantee{
			{ID: "bob@example.com", Root: roots["bob@example.com"]},
			{ID: "carol@example.com", Root: roots["carol@example.com"]},
			{ID: "anyone"},
		}, nil
	}
	layer := func(mode string) *mailcrypt.Layer {
		return mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
			KeyType: keyfile.Hybrid, UserKey: mode, PasswordDerivations: 1, Readers: readers,
			ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})
	}
	open := func(user string, key bool) (string, string) {
		info, _ := resolver.UserInfo(user, "")
		box := maildir.New(maildir.WithCrypt(layer("server"))).OpenUser(info)
		if err := box.Init(); err != nil {
			t.Fatal(err)
		}
		defer box.Close() //nolint:errcheck
		if key {
			if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
				t.Fatal(err)
			}
		}
		return box.(interface{ StoreRoot() string }).StoreRoot(), box.(interface{ CryptFolderDir(string) string }).CryptFolderDir("INBOX")
	}
	roots["bob@example.com"], _ = open("bob@example.com", true)
	roots["carol@example.com"], _ = open("carol@example.com", false)
	_, dir := open("alice@example.com", true)

	serve := func(mode string) *httptest.Server {
		l := layer(mode)
		ts := httptest.NewServer(New(Options{
			Mailbox: maildir.New(maildir.WithCrypt(l)), Index: file.New(), Resolver: resolver, Crypt: l,
			Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}},
		}).Handler())
		t.Cleanup(ts.Close)
		return ts
	}

	pw := serve("password")
	if code, out := doJSON(t, pw, http.MethodPost, "/api/backend/crypt/shares/sync", "", map[string]any{"user": "alice@example.com"}); code != http.StatusConflict ||
		!strings.Contains(string(out), "sync before the move") {
		t.Fatalf("shares sync under password: %d %s", code, out)
	}

	ts := serve("server")
	if code, out := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/shares/sync", "", map[string]any{"user": "alice@example.com"}); code != http.StatusAccepted {
		t.Fatalf("shares sync: %d %s", code, out)
	}
	code, out := doJSON(t, ts, http.MethodGet, "/api/backend/crypt/job?user=alice@example.com&kind=shares&wait=10s", "", nil)
	var job struct {
		State  string `json:"state"`
		Synced int    `json:"synced"`
		Losing []struct {
			Folder, Grantee, Kind string
		} `json:"losing"`
	}
	if code != http.StatusOK || json.Unmarshal(out, &job) != nil || job.State != "done" || job.Synced < 1 {
		t.Fatalf("the job: %d %s", code, out)
	}
	lost := map[string]string{}
	for _, l := range job.Losing {
		lost[l.Grantee] = l.Kind
	}
	if len(lost) != 2 || lost["anyone"] != mailcrypt.KindAnyone || lost["carol@example.com"] != mailcrypt.KindKeyless {
		t.Fatalf("losing %+v, want anyone and carol (keyless)", job.Losing)
	}

	f, _ := keyfile.ReadFolder(dir)
	copies := f.SharesOf("bob@example.com")
	if len(copies) != 1 || copies[0].Key != f.Active || len(f.Shares) != 1 {
		t.Fatalf("copies after the sync %+v, want bob's of the active key alone", f.Shares)
	}
	bobKeys, _ := keyfile.ReadUser(roots["bob@example.com"])
	bobKey, err := bobKeys.ActiveKey().Identity([]age.Identity{server})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keyfile.UnwrapShare(copies[0], bobKey); err != nil {
		t.Fatalf("bob's copy does not open with bob's key: %v", err)
	}
}
