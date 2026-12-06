package imap_test

import (
	"net"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// keyedServer serves root sealing to id and opening with it alone.
func keyedServer(t *testing.T, root string, id *age.X25519Identity) string {
	t.Helper()
	layer := mailcrypt.New(mailcrypt.Options{Recipients: []age.Recipient{id.Recipient()}, Identities: []age.Identity{id}})
	srv := imapserver.New(imapserver.Options{
		Mailbox:   maildir.New(maildir.WithCrypt(layer)),
		Index:     file.New(),
		Resolver:  &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
		AuthRelay: authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: "testpass"}),
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}

// A message that is there and whose body this process holds no key for:
// every attribute that needs the body ends the FETCH NO, after the readable
// message of the range is sent (reviewer, 2026-12-06). RFC822.SIZE comes from
// the index without reading the body, so nothing fails and the FETCH is OK.
func TestFetchOfAnUnreadableAttributeEndsNO(t *testing.T) {
	for _, tc := range []struct {
		item string
		no   bool
	}{
		{"ENVELOPE", true},
		{"BODYSTRUCTURE", true},
		{"BODY.PEEK[]", true},
		{"BODY.PEEK[TEXT]", true},
		{"BODY.PEEK[HEADER]", true},
		{"RFC822", true},
		{"BINARY.PEEK[1]", true},
		{"BINARY.SIZE[1]", true},
		{"RFC822.SIZE", false},
	} {
		t.Run(tc.item, func(t *testing.T) {
			root := t.TempDir()
			a, _ := age.GenerateX25519Identity()
			b, _ := age.GenerateX25519Identity()
			c := dialRaw(t, keyedServer(t, root, a))
			c.login()
			appendEnvelopeMsg(t, c) // sealed to a
			c.cmd(`LOGOUT`)
			c = dialRaw(t, keyedServer(t, root, b))
			c.login()
			appendEnvelopeMsg(t, c) // sealed to b
			c.cmd(`SELECT INBOX`)
			out := c.cmd(`FETCH 1:2 (` + tc.item + `)`)
			if !strings.Contains(out, "* 2 FETCH") {
				t.Fatalf("the readable message was not sent:\n%s", out)
			}
			if got := strings.Contains(out, " NO Message UID 1 could not be read"); got != tc.no {
				t.Fatalf("FETCH %s: NO = %v, want %v:\n%s", tc.item, got, tc.no, out)
			}
		})
	}
}

// Under user_key: password a locked key ends a BODYSTRUCTURE FETCH NO
// [UNAVAILABLE] as it ends a body section's (reviewer, 2026-12-06).
func TestALockedBodystructureEndsNO(t *testing.T) {
	root := t.TempDir()
	c := dialRaw(t, passwordServer(t, root, "testpass"))
	c.login()
	appendEnvelopeMsg(t, c)
	c.cmd(`LOGOUT`)
	c2 := dialRaw(t, passwordServer(t, root, "changed"))
	if out := c2.cmd(`LOGIN "user@test.com" "changed"`); !strings.Contains(out, " OK") {
		t.Fatalf("login:\n%s", out)
	}
	c2.cmd(`SELECT INBOX`)
	if out := c2.cmd(`FETCH 1 (BODYSTRUCTURE)`); !strings.Contains(out, "NO [UNAVAILABLE] message key locked") {
		t.Fatalf("a locked BODYSTRUCTURE:\n%s", out)
	}
}
