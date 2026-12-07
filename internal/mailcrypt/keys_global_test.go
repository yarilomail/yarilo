package mailcrypt

import (
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"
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
	k.Keys = "folder"
	if o, err = LoadKeys(k); err != nil || o.RingReadOnly || o.Ring == nil {
		t.Fatalf("keys: folder: read-only %v err %v", o.RingReadOnly, err)
	}
}
