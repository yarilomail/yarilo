package pop3

import (
	"crypto/ecdh"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
)

// TOP does not serve part of a body: a reference body whose last chunk tag
// fails answers -ERR, as RETR does.
func TestTopOfABodyThatDoesNotReadIsERR(t *testing.T) {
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
	home := t.TempDir()
	newDir := filepath.Join(home, "Maildir", "new")
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), body...)
	bad[len(bad)-1] ^= 1 // the last chunk's tag: the header still opens
	if err := os.WriteFile(filepath.Join(newDir, "m1"), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	layer := mailcrypt.New(mailcrypt.Options{ReferenceKeys: []*ecdh.PrivateKey{key}})
	o := newTestOpts(t, &mockAuth{users: map[string]string{"u@x": "p"}, home: home},
		maildir.New(maildir.WithCrypt(layer)), fileindex.New())
	c, r := newPOP3Session(t, o)
	login(t, c, r, "u@x", "p")
	send(t, c, "STAT")
	if stat := readline(t, r); !strings.HasPrefix(stat, "+OK 1 ") {
		t.Fatalf("STAT: %q", stat)
	}
	send(t, c, "TOP 1 0")
	top := readline(t, r)
	if strings.HasPrefix(top, "+OK") {
		t.Errorf("TOP served a body that does not read: %q, %d lines", top, len(readUntilDot(t, r)))
	} else if !strings.HasPrefix(top, "-ERR") {
		t.Errorf("TOP: %q", top)
	}
	send(t, c, "QUIT")
	readline(t, r)
}
