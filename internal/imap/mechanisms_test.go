package imap_test

import (
	"net"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A backend serving logins itself offers auth.mechanisms and refuses what is
// outside it: without PLAIN, no AUTH=PLAIN, and LOGIN and AUTHENTICATE PLAIN
// are refused (#2830).
func TestTheBackendOffersAuthMechanisms(t *testing.T) {
	srv := imapserver.New(imapserver.Options{
		Mailbox:    maildir.New(),
		Index:      file.New(),
		Resolver:   &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"},
		AuthRelay:  authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: "testpass"}),
		Mechanisms: []string{"SCRAM-SHA-256"},
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	c := dialRaw(t, ln.Addr().String())
	if out := c.cmd(`CAPABILITY`); strings.Contains(out, "AUTH=PLAIN") {
		t.Fatalf("PLAIN offered outside the list:\n%s", out)
	}
	if out := c.cmd(`LOGIN "user@test.com" "testpass"`); !strings.Contains(out, " NO ") {
		t.Fatalf("LOGIN without PLAIN:\n%s", out)
	}
	if out := c.cmd(`AUTHENTICATE PLAIN AHVzZXJAdGVzdC5jb20AdGVzdHBhc3M=`); !strings.Contains(out, " NO ") {
		t.Fatalf("AUTHENTICATE PLAIN outside the list:\n%s", out)
	}
}
