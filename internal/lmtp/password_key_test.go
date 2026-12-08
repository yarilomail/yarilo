package lmtp

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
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

// A delivery to a folder whose key file's public half is not its private
// half's is deferred with 451, and nothing reaches the disk: a message sealed
// to that public half would open for nobody.
func TestADeliveryToAMismatchedFolderKeyIsDeferred(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "server", ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})
	home := t.TempDir()
	info := &mailbox.UserInfo{Username: "u@x", Home: home, Driver: "maildir"}
	be := maildir.New(maildir.WithCrypt(layer))
	box := be.OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
		t.Fatal(err)
	}
	dir := box.(interface{ CryptFolderDir(string) string }).CryptFolderDir("INBOX")
	box.Close() //nolint:errcheck
	f, _ := keyfile.ReadFolder(dir)
	other, _ := age.GenerateX25519Identity()
	f.Keys[0].Public = other.Recipient().String()
	if err := keyfile.WriteFolder(dir, f); err != nil {
		t.Fatal(err)
	}

	// A fresh process: no key cached.
	fresh := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "server", ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})
	box = maildir.New(maildir.WithCrypt(fresh)).OpenUser(info)
	defer box.Close() //nolint:errcheck
	idx := fileindex.New().OpenUser(info)
	defer idx.Close() //nolint:errcheck
	raw := []byte("From: a@b\r\nSubject: s\r\n\r\nthe body\r\n")
	_, _, _, err := deliverTest(mailboxbase.Open(box, idx), "INBOX", bytes.NewReader(raw), int64(len(raw)), info.Username, "a@b", nil)
	if !errors.Is(err, keyfile.ErrPublicMismatch) {
		t.Fatalf("delivery to a mismatched folder key: %v", err)
	}
	var se *goSmtp.SMTPError
	if !errors.As(deliveryError(err, false), &se) || se.Code != 451 {
		t.Fatalf("the answer: %v", deliveryError(err, false))
	}
	for _, d := range []string{"new", "cur", "tmp"} {
		entries, _ := os.ReadDir(filepath.Join(home, "Maildir", d))
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), ".") {
				t.Errorf("Maildir/%s/%s after a deferred delivery", d, e.Name())
			}
		}
	}
}

// mapKeyStore is a METADATA dict for user_key: none.
type mapKeyStore struct{ m map[string]string }

func (s *mapKeyStore) Get(u string) (string, bool, error) { v, ok := s.m[u]; return v, ok, nil }
func (s *mapKeyStore) Set(u, v string) error              { s.m[u] = v; return nil }
func (s *mapKeyStore) Delete(u string) error              { delete(s.m, u); return nil }

// One changed character in a folder key's stored public half is a key that
// does not parse: every delivery is deferred with 451 and nothing reaches the
// disk, for both key types under every user_key.
func TestADeliveryToADamagedPublicHalfIsDeferred(t *testing.T) {
	for _, kt := range []string{keyfile.X25519, keyfile.Hybrid} {
		for _, mode := range []string{"server", "none", "password"} {
			t.Run(kt+"/"+mode, func(t *testing.T) {
				server, _ := age.GenerateX25519Identity()
				store := &mapKeyStore{m: map[string]string{}}
				ring := func() *mailcrypt.Layer {
					return mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
						KeyType: kt, UserKey: mode, PasswordDerivations: 1, Store: store,
						ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})
				}
				home := t.TempDir()
				info := &mailbox.UserInfo{Username: "u@x", Home: home, Driver: "maildir"}
				box := maildir.New(maildir.WithCrypt(ring())).OpenUser(info)
				if err := box.Init(); err != nil {
					t.Fatal(err)
				}
				if mode == "password" {
					if _, err := box.(interface {
						UnlockUser([]byte, bool) (func(), error)
					}).UnlockUser([]byte("pw"), true); err != nil {
						t.Fatal(err)
					}
				}
				if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
					t.Fatal(err)
				}
				dir := box.(interface{ CryptFolderDir(string) string }).CryptFolderDir("INBOX")
				box.Close() //nolint:errcheck
				f, _ := keyfile.ReadFolder(dir)
				pub := []byte(f.Keys[0].Public)
				i := len(pub) - 10
				if pub[i] == 'q' {
					pub[i] = 'p'
				} else {
					pub[i] = 'q'
				}
				f.Keys[0].Public = string(pub)
				if err := keyfile.WriteFolder(dir, f); err != nil {
					t.Fatal(err)
				}

				box = maildir.New(maildir.WithCrypt(ring())).OpenUser(info)
				defer box.Close() //nolint:errcheck
				idx := fileindex.New().OpenUser(info)
				defer idx.Close() //nolint:errcheck
				raw := []byte("From: a@b\r\nSubject: s\r\n\r\nthe body\r\n")
				_, _, _, err := deliverTest(mailboxbase.Open(box, idx), "INBOX", bytes.NewReader(raw), int64(len(raw)), info.Username, "a@b", nil)
				if err == nil {
					t.Fatal("a delivery to a damaged public half went through")
				}
				var se *goSmtp.SMTPError
				if !errors.As(deliveryError(err, false), &se) || se.Code != 451 {
					t.Fatalf("the answer: %v", deliveryError(err, false))
				}
				for _, d := range []string{"new", "cur", "tmp"} {
					entries, _ := os.ReadDir(filepath.Join(home, "Maildir", d))
					for _, e := range entries {
						if !strings.HasPrefix(e.Name(), ".") {
							t.Errorf("Maildir/%s/%s after a deferred delivery", d, e.Name())
						}
					}
				}
			})
		}
	}
}
