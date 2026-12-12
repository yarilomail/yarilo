package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/agestream"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream/refkeytest"
	indexfile "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

const (
	testInboxGUID = "0123456789abcdef0123456789abcdef"
	userPrefix    = "vendor/vendor.dovecot/pvt/server/vendor/vendor.dovecot/pvt/crypt/privkeys/"
	boxPrefix     = "vendor/vendor.dovecot/pvt/crypt/privkeys/"
)

// sourceWithFolderKeys is a source home whose INBOX holds one body the
// reference sealed to a folder key, that folder key wrapped to the user's
// key, and the user key under userAttr's protection, in the attribute dict.
func sourceWithFolderKeys(t *testing.T, password []byte) (src string, body []byte) {
	t.Helper()
	dir := filepath.Join("..", "..", "internal", "mailcrypt", "refstream", "testdata", "reference")
	body, err := os.ReadFile(filepath.Join(dir, "prime256v1-gcm-1000.bin"))
	if err != nil {
		t.Fatal(err)
	}
	pemKey, _ := os.ReadFile(filepath.Join(dir, "prime256v1.pem"))
	folder, err := refstream.ParsePrivateKeyPEM(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	user, _ := ecdh.P256().GenerateKey(rand.Reader)
	src = t.TempDir()
	home := filepath.Join(src, "example.com", "alice")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	var dict strings.Builder
	for k, v := range map[string]string{
		"priv/" + testInboxGUID + "/" + userPrefix + refkeytest.ID(user.PublicKey()):  refkeytest.Private(user, password, nil, false),
		"priv/" + testInboxGUID + "/" + boxPrefix + refkeytest.ID(folder.PublicKey()): refkeytest.Private(folder, nil, user.PublicKey(), false),
	} {
		dict.WriteString(k + "\n" + v + "\n")
	}
	if err := os.WriteFile(filepath.Join(home, "dovecot-attributes"), []byte(dict.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return src, body
}

func copyInto(t *testing.T, src string, body []byte, skipped *skippedUsers) (migrated int, dst string, err error) {
	t.Helper()
	id, _ := age.GenerateX25519Identity()
	// The reference's global keys hold nothing that opens the folder key's mail:
	// only the user's own keys from the dict do.
	crypt := mailcrypt.New(mailcrypt.Options{Recipients: []age.Recipient{id.Recipient()}, Identities: []age.Identity{id}})
	box, err := pickBackend("mdbox", crypt)
	if err != nil {
		t.Fatal(err)
	}
	dst = t.TempDir()
	resolver := &mailbox.Resolver{Root: dst, HomeTemplate: "%d/%n"}
	w := stubWalker{msgs: []sourceMessage{{Folder: "INBOX", Body: body}}}
	migrated, _, err = migrateUser(w, src, box, indexfile.New(), resolver,
		importOpts{Driver: "mdbox", Crypt: crypt, RefDict: defaultAttributeDict, Skipped: skipped}, importUser)
	return migrated, dst, err
}

func sealedFilesUnder(dst string) int {
	n := 0
	_ = filepath.WalkDir(dst, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if b, rerr := os.ReadFile(p); rerr == nil && bytes.Contains(b, agestream.Magic) {
				n++
			}
		}
		return nil
	})
	return n
}

// The copy path opens the reference's folder keys with the same parser, in
// memory: the user's mail sealed to them is copied as its plaintext and
// sealed again in the destination.
func TestACopyOpensTheReferenceFolderKeys(t *testing.T) {
	src, body := sourceWithFolderKeys(t, nil)
	skipped := &skippedUsers{}
	m, dst, err := copyInto(t, src, body, skipped)
	if err != nil || m != 1 || skipped.Password != 0 {
		t.Fatalf("migrated %d, skipped %+v: %v", m, skipped, err)
	}
	if sealedFilesUnder(dst) == 0 {
		t.Fatal("the destination holds no sealed body")
	}
}

// A user whose reference key a password protects is skipped by the copy and
// counted; their mail stays where it is (§14.12).
func TestACopySkipsAndCountsAPasswordUser(t *testing.T) {
	src, body := sourceWithFolderKeys(t, []byte("login password"))
	skipped := &skippedUsers{}
	m, dst, err := copyInto(t, src, body, skipped)
	if err != nil || m != 0 || skipped.Password != 1 {
		t.Fatalf("migrated %d, skipped %+v: %v", m, skipped, err)
	}
	if n := sealedFilesUnder(dst); n != 0 {
		t.Fatalf("%d bodies written for a skipped user", n)
	}
	if _, err := os.Stat(filepath.Join(src, "example.com", "alice", "dovecot-attributes")); err != nil {
		t.Fatalf("the source was touched: %v", err)
	}
}

// --reference-keys and the copy refuse an attribute dict of another driver,
// by its name, before touching anything (§14.12).
func TestReferenceKeysRefuseAnotherDictDriver(t *testing.T) {
	err := runReferenceKeys(refKeysOpts{AttributeDict: "redis:host=127.0.0.1"})
	if err == nil || !strings.Contains(err.Error(), `"redis"`) {
		t.Fatalf("redis: %v", err)
	}
	if _, err := sourceKeys("sql:/etc/dict.conf", t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), `"sql"`) {
		t.Fatalf("sql: %v", err)
	}
}
