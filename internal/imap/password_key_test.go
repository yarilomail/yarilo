package imap_test

import (
	"io/fs"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// passwordServer is one backend process under keys: folder, user_key:
// password, over root, whose passdb accepts pass; each has its own key ring,
// so its cache starts cold.
func passwordServer(t *testing.T, root, pass string) string {
	t.Helper()
	layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 2})})
	srv := imapserver.New(imapserver.Options{
		Mailbox:   maildir.New(maildir.WithCrypt(layer)),
		Index:     file.New(),
		Resolver:  &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
		AuthRelay: authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: pass}),
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}

// Under user_key: password (MAILCRYPT §14.4): the first login makes the key
// and the session reads what it wrote. A later login whose password no longer
// opens the key (changed in the passdb without the route) still writes, and
// reading answers NO [UNAVAILABLE] message key locked.
func TestPasswordModeSessions(t *testing.T) {
	root := t.TempDir()

	c := dialRaw(t, passwordServer(t, root, "testpass"))
	c.login()
	appendEnvelopeMsg(t, c)
	c.cmd(`SELECT INBOX`)
	if out := c.cmd(`FETCH 1 (BODY.PEEK[TEXT])`); !strings.Contains(out, "BODY[TEXT] {4}") {
		t.Fatalf("the first session does not read its own mail:\n%s", out)
	}
	c.cmd(`LOGOUT`)

	c2 := dialRaw(t, passwordServer(t, root, "changed"))
	if out := c2.cmd(`LOGIN "user@test.com" "changed"`); !strings.Contains(out, " OK") {
		t.Fatalf("a login the passdb accepts was refused:\n%s", out)
	}
	appendEnvelopeMsg(t, c2)
	c2.cmd(`SELECT INBOX`)
	if out := c2.cmd(`FETCH 2 (FLAGS)`); !strings.Contains(out, "* 2 FETCH") {
		t.Fatalf("the locked session did not write:\n%s", out)
	}
	out := c2.cmd(`FETCH 1 (BODY.PEEK[TEXT])`)
	if !strings.Contains(out, "NO [UNAVAILABLE] message key locked") {
		t.Fatalf("a locked read:\n%s", out)
	}
}

// One process, two sessions of one user: the one that brought the password
// reads; a master login by separator brings the master's password, makes no
// key with it, and reads nothing, both while the first session reads and
// after it ended (MAILCRYPT §14.4).
func TestTheUserKeyBelongsToTheSession(t *testing.T) {
	root := t.TempDir()
	layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 2})})
	srv := imapserver.New(imapserver.Options{
		Mailbox:   maildir.New(maildir.WithCrypt(layer)),
		Index:     file.New(),
		Resolver:  &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
		AuthRelay: authtest.RelayToMasterBySeparator(t, &stubPassdb{user: "user@test.com", pass: "testpass"}, "admin", "master-pass", "user@test.com"),
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	addr := ln.Addr().String()

	// A master login first, for a user with no key: it makes none.
	m0 := dialRaw(t, addr)
	if out := m0.cmd(`LOGIN "user@test.com*admin" "master-pass"`); !strings.Contains(out, " OK") {
		t.Fatalf("master login: %s", out)
	}
	m0.cmd(`LOGOUT`)
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == keyfile.UserFile {
			t.Fatalf("a master login made the user's key, wrapped with the master's password: %s", p)
		}
		return nil
	})

	owner := dialRaw(t, addr)
	owner.login()
	appendEnvelopeMsg(t, owner)
	owner.cmd(`SELECT INBOX`)

	master := dialRaw(t, addr)
	if out := master.cmd(`LOGIN "user@test.com*admin" "master-pass"`); !strings.Contains(out, " OK") {
		t.Fatalf("master login: %s", out)
	}
	master.cmd(`SELECT INBOX`)
	if out := owner.cmd(`FETCH 1 (BODY.PEEK[TEXT])`); !strings.Contains(out, "BODY[TEXT] {4}") {
		t.Fatalf("the owner's session does not read:\n%s", out)
	}
	if out := master.cmd(`FETCH 1 (BODY.PEEK[TEXT])`); !strings.Contains(out, "message key locked") {
		t.Fatalf("a master session read while the owner's was live:\n%s", out)
	}
	owner.cmd(`LOGOUT`)
	if out := master.cmd(`FETCH 1 (BODY.PEEK[TEXT])`); !strings.Contains(out, "message key locked") {
		t.Fatalf("a master session read after the owner's ended:\n%s", out)
	}
}
