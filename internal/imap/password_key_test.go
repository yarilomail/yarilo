package imap_test

import (
	"fmt"
	"io/fs"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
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

// Under user_key: password no index is built (owner, 2026-12-05): SEARCH
// TEXT and BODY read the mail in the session, with its key, and the answer is
// complete, whether nothing was indexed or part of the folder was indexed
// before the mode was turned on (MAILCRYPT §14.4).
func TestPasswordModeSearchScans(t *testing.T) {
	for _, tc := range []struct {
		name string
		fake *fakeFTS
	}{
		// The indexer never moves: through the index this is "still being
		// indexed" for ever.
		{"nothing indexed", &fakeFTS{behind: map[string]bool{"INBOX": true}}},
		// Indexed through uid 1 before: through the index the answer is uid 1.
		{"part indexed before", &fakeFTS{lastUID: 1, lookup: fts.Result{Definite: []uint32{1}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := language.DefaultSettings()
			chain, err := language.NewMultiChain([]string{set.Language}, set.Filters, nil, set.TokenMaxLen, set.AddressMaxLen, 0)
			if err != nil {
				t.Fatal(err)
			}
			layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
				KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 2})})
			srv := imapserver.New(imapserver.Options{
				Mailbox:   maildir.New(maildir.WithCrypt(layer)),
				Index:     file.New(),
				Resolver:  &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"},
				AuthRelay: authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: "testpass"}),
				FTS: imapserver.FTSOptions{Client: tc.fake, Chain: chain, AddMissing: "body-search-only",
					Timeout: 500 * time.Millisecond, FirstIndexGrace: 200 * time.Millisecond, SearchEnabled: true},
			})
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go srv.Serve(ln) //nolint:errcheck
			t.Cleanup(func() { ln.Close() })

			c := dialRaw(t, ln.Addr().String())
			c.login()
			for _, body := range []string{"a needle here", "nothing", "another needle"} {
				c.cmd(fmt.Sprintf("APPEND INBOX {%d+}\r\nSubject: s\r\n\r\n%s", len("Subject: s\r\n\r\n"+body), body))
			}
			c.cmd(`SELECT INBOX`)
			for _, q := range []string{`SEARCH BODY needle`, `SEARCH TEXT needle`} {
				out := c.cmd(q)
				if !strings.Contains(out, "* SEARCH 1 3\n") || !strings.Contains(out, " OK") {
					t.Fatalf("%s:\n%s", q, out)
				}
			}
		})
	}
}

// A user whose own passdb record carries master_user=yes, the flag that lets
// them act as a master, logs in to their own mailbox with their own password:
// that is not a master login, and they read their mail (MAILCRYPT §14.4).
func TestAFlaggedMasterReadsTheirOwnMail(t *testing.T) {
	layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 2})})
	srv := imapserver.New(imapserver.Options{
		Mailbox:   maildir.New(maildir.WithCrypt(layer)),
		Index:     file.New(),
		Resolver:  &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"},
		AuthRelay: authtest.RelayToFlaggedMaster(t, "user@test.com", "testpass"),
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	c := dialRaw(t, ln.Addr().String())
	c.login()
	appendEnvelopeMsg(t, c)
	c.cmd(`SELECT INBOX`)
	if out := c.cmd(`FETCH 1 (BODY.PEEK[TEXT])`); !strings.Contains(out, "BODY[TEXT] {4}") {
		t.Fatalf("a flagged master does not read their own mail:\n%s", out)
	}
}
