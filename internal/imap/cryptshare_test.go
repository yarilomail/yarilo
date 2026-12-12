package imap_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	mailboxpkg "github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Sharing a folder over IMAP under user_key: password (MAILCRYPT §14.7):
// SETACL gives bob his copy and he reads alice's mail with his own password;
// a grant to anyone is NO [CANNOT] and leaves the ACL; a right without a copy
// reads NO [NOPERM] asking for the access again.
func TestSharingAFolderOverIMAP(t *testing.T) {
	root := t.TempDir()
	layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 2})})
	lookup := func(_ context.Context, owner string) (*mailboxpkg.UserInfo, error) {
		if owner != "alice" && owner != "bob" {
			return nil, &notFoundError{owner}
		}
		home := filepath.Join(root, owner)
		return &mailboxpkg.UserInfo{Username: owner, Home: home, MailPath: filepath.Join(home, "Maildir"), Driver: "maildir"}, nil
	}
	srv := imapserver.New(imapserver.Options{
		Mailbox:      maildir.New(maildir.WithCrypt(layer)),
		Index:        file.New(),
		Resolver:     &mailboxpkg.Resolver{Root: root, HomeTemplate: "%n"},
		AuthRelay:    authtest.RelayTo(t, &enforcePassdb{users: map[string]string{"alice": "pw", "bob": "pw"}}),
		ACLEnabled:   true,
		UserdbLookup: lookup,
		Namespaces: []imapserver.NamespaceSpec{
			{Type: imapserver.NamespacePersonal, Prefix: "", Separator: '/', List: imapserver.ListYes},
			{Type: imapserver.NamespaceShared, Prefix: "user/%u/", Separator: '/', List: imapserver.ListChildren, Location: "maildir:%h/Maildir"},
		},
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go srv.Serve(ln) //nolint:errcheck
	login := func(user string) *rawConn {
		c := dialRaw(t, ln.Addr().String())
		if out := c.cmd(`LOGIN "` + user + `" "pw"`); !strings.Contains(out, " OK") {
			t.Fatalf("login %s:\n%s", user, out)
		}
		return c
	}

	bob := login("bob")
	bob.appendMsg("INBOX") // bob's key
	alice := login("alice")
	alice.appendMsg("INBOX")

	if out := alice.cmd(`SETACL user/alice/INBOX anyone lr`); !strings.Contains(out, "NO [CANNOT]") || !strings.Contains(out, "under user_key: password") {
		t.Fatalf("SETACL anyone:\n%s", out)
	}
	if out := alice.cmd(`GETACL user/alice/INBOX`); strings.Contains(out, "anyone") {
		t.Fatalf("the refused grant is in the ACL:\n%s", out)
	}
	if out := alice.cmd(`SETACL user/alice/INBOX bob lr`); !strings.Contains(out, " OK") {
		t.Fatalf("SETACL bob:\n%s", out)
	}
	if out := bob.cmd(`SELECT user/alice/INBOX`); !strings.Contains(out, " OK") {
		t.Fatalf("bob selects alice's INBOX:\n%s", out)
	}
	if out := bob.cmd(`FETCH 1 (BODY.PEEK[TEXT])`); !strings.Contains(out, "BODY[TEXT]") || strings.Contains(out, " NO ") {
		t.Fatalf("bob reads alice's INBOX:\n%s", out)
	}

	// A right given before this release: in the ACL, with no copy.
	if _, err := os.Stat(filepath.Join(root, "alice", "Maildir", "yarilo-acl")); err != nil {
		t.Fatalf("alice's ACL file: %v", err)
	}
	f, _ := keyfile.ReadFolder(filepath.Join(root, "alice", "Maildir"))
	f.Shares = nil
	if err := keyfile.WriteFolder(filepath.Join(root, "alice", "Maildir"), f); err != nil {
		t.Fatal(err)
	}
	bob2 := login("bob")
	bob2.cmd(`SELECT user/alice/INBOX`)
	if out := bob2.cmd(`FETCH 1 (BODY.PEEK[TEXT])`); !strings.Contains(out, "NO [NOPERM] no copy of this folder's key for you: ask the owner to share the folder again") {
		t.Fatalf("a right without a copy:\n%s", out)
	}
}
