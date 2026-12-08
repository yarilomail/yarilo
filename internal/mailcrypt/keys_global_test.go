package mailcrypt

import (
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

// Under keys: global the loader builds a read-only ring when the server's
// private keys are mounted, and none when they are not (MAILCRYPT §14.6).
func TestKeysGlobalLoadsAReadRing(t *testing.T) {
	dir := t.TempDir()
	g, _ := age.GenerateX25519Identity()
	s, _ := age.GenerateX25519Identity()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	k := KeyFiles{Write: "age", Keys: "global", UserKey: "server",
		PublicKey: write("pub", g.Recipient().String()), PrivateKeys: write("priv", g.String()),
		ServerPublicKey: write("spub", s.Recipient().String()), ServerPrivateKeys: filepath.Join(dir, "spriv")}

	o, err := LoadKeys(k)
	if err != nil || o.Ring != nil || o.RingReadOnly {
		t.Fatalf("no server private keys: ring %v read-only %v err %v", o.Ring, o.RingReadOnly, err)
	}
	write("spriv", s.String())
	o, err = LoadKeys(k)
	if err != nil || o.Ring == nil || !o.RingReadOnly || len(o.Recipients) != 1 {
		t.Fatalf("server private keys mounted: ring %v read-only %v recipients %d err %v", o.Ring, o.RingReadOnly, len(o.Recipients), err)
	}
	l := New(o)
	if l.FolderKeys() || !l.HasKey() || l.KeyRing() != nil {
		t.Fatal("a read ring under global made the layer a folder-key layer")
	}
	// none and password read with the user's key: no server key needed.
	for _, mode := range []string{"none", "password"} {
		kk := k
		kk.UserKey, kk.ServerPublicKey, kk.ServerPrivateKeys = mode, "", ""
		kk.UserKeyStore = nilStore{}
		if o, err := LoadKeys(kk); err != nil || o.Ring == nil || !o.RingReadOnly {
			t.Fatalf("user_key: %s without a server key: ring %v read-only %v err %v", mode, o.Ring, o.RingReadOnly, err)
		}
	}
	k.Keys = "folder"
	if o, err = LoadKeys(k); err != nil || o.RingReadOnly || o.Ring == nil {
		t.Fatalf("keys: folder: read-only %v err %v", o.RingReadOnly, err)
	}
}

// nilStore is a METADATA dict with no user keys.
type nilStore struct{}

func (nilStore) Get(string) (string, bool, error) { return "", false, nil }
func (nilStore) Set(string, string) error         { return nil }
func (nilStore) Delete(string) error              { return nil }

// Under keys: global a first login under user_key: password makes no user
// key: the user never had folder keys to read (MAILCRYPT §14.6).
func TestKeysGlobalLoginMakesNoUserKey(t *testing.T) {
	root := t.TempDir()
	ref := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	l := New(Options{RingReadOnly: true, Ring: NewRing(RingOptions{KeyType: "x25519", UserKey: "password", PasswordDerivations: 1})})
	if !l.PasswordMode() {
		t.Fatal("a read ring under password is not password mode")
	}
	id, err := l.UnlockUser(ref, []byte("pw"), true)
	if err != nil || id != nil {
		t.Fatalf("first login under global: %v %v", id, err)
	}
	if _, err := os.Stat(filepath.Join(root, keyfile.UserFile)); !os.IsNotExist(err) {
		t.Fatalf("a login under global made a user key: %v", err)
	}
}
