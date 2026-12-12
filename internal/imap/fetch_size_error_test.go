package imap_test

import (
	"crypto/ecdh"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A reference body that does not decrypt to its end has no size: FETCH
// answers NO for it, not an OK with an empty body.
func TestFetchOfABodyWithNoSizeIsNO(t *testing.T) {
	dir := filepath.Join("..", "mailcrypt", "refstream", "testdata", "reference")
	body, err := os.ReadFile(filepath.Join(dir, "X25519-gcm-1000.bin"))
	if err != nil {
		t.Fatal(err)
	}
	pemKey, err := os.ReadFile(filepath.Join(dir, "X25519.pem"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := refstream.ParsePrivateKeyPEM(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	layer := mailcrypt.New(mailcrypt.Options{ReferenceKeys: []*ecdh.PrivateKey{key}})
	root := t.TempDir()
	srv := imapserver.New(imapserver.Options{
		Mailbox: maildir.New(maildir.WithCrypt(layer)), Index: file.New(),
		Resolver:  &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
		AuthRelay: authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: "testpass"}),
	})
	ln, _ := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	c := dialRaw(t, ln.Addr().String())
	c.login()
	c.cmd(`SELECT INBOX`)
	c.cmd(`LOGOUT`)
	bad := append([]byte(nil), body...)
	bad[len(bad)-1] ^= 1 // the last chunk's tag: the header still opens
	if err := os.WriteFile(filepath.Join(root, "test.com", "user", "Maildir", "new", "m1"), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	c = dialRaw(t, ln.Addr().String())
	c.login()
	c.cmd(`SELECT INBOX`)
	for _, item := range []string{"BODY.PEEK[]", "RFC822", "BODY.PEEK[TEXT]", "BINARY.PEEK[]", "BINARY.SIZE[]"} {
		out := c.cmd(`FETCH 1 (` + item + `)`)
		if strings.Contains(out, "OK FETCH") || strings.Contains(out, "{0}") {
			t.Errorf("%s: %q", item, out)
		}
	}
}
