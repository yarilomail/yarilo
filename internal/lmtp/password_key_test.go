package lmtp

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	goSmtp "github.com/emersion/go-smtp"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Under user_key: password a delivery to a user who never logged in has no
// key to seal to: it is deferred with 451, and nothing reaches the disk, in
// clear or otherwise (MAILCRYPT §14.4).
func TestADeliveryToAUserWithNoKeyIsDeferred(t *testing.T) {
	layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1})})
	home := t.TempDir()
	info := &mailbox.UserInfo{Username: "new@x", Home: home, Driver: "maildir"}
	box := maildir.New(maildir.WithCrypt(layer)).OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	defer box.Close() //nolint:errcheck
	idx := fileindex.New().OpenUser(info)
	defer idx.Close() //nolint:errcheck

	raw := []byte("From: a@b\r\nSubject: early\r\n\r\nthe body\r\n")
	_, _, _, err := deliverTest(mailboxbase.Open(box, idx), "INBOX", bytes.NewReader(raw), int64(len(raw)), info.Username, "a@b", nil)
	if !errors.Is(err, mailcrypt.ErrNoUserKey) {
		t.Fatalf("delivery to a user with no key: %v", err)
	}
	var se *goSmtp.SMTPError
	if !errors.As(deliveryError(err, false), &se) || se.Code != 451 || !strings.Contains(se.Message, "mail key") {
		t.Fatalf("the answer: %v", deliveryError(err, false))
	}
	for _, d := range []string{"new", "cur", "tmp"} {
		entries, _ := os.ReadDir(filepath.Join(home, "Maildir", d))
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				continue // the store's own markers, not mail
			}
			b, _ := os.ReadFile(filepath.Join(home, "Maildir", d, e.Name()))
			t.Errorf("Maildir/%s/%s after a deferred delivery: %d bytes %q", d, e.Name(), len(b), b[:min(len(b), 60)])
		}
	}
}
