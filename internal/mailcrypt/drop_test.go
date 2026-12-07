package mailcrypt

import (
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

// A drop removes the key and every sharee's copy of it, and nothing else:
// the active key's copies stay (MAILCRYPT §14.9).
func TestADropRemovesTheKeysCopies(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	ring := NewRing(RingOptions{KeyType: keyfile.Hybrid, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})
	root := t.TempDir()
	ref := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	if err := os.MkdirAll(ref.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ring.EnsureFolderKey(ref); err != nil {
		t.Fatal(err)
	}
	f, _ := keyfile.ReadFolder(ref.Dir)
	old := f.Active
	active, err := ring.GenerateFolderKey(ref)
	if err != nil {
		t.Fatal(err)
	}
	f, _ = keyfile.ReadFolder(ref.Dir)
	f.Shares = []keyfile.Share{
		{Grantee: "a@x", Key: old, Wrap: keyfile.WrapUser},
		{Grantee: "b@x", Key: old, Wrap: keyfile.WrapUser},
		{Grantee: "a@x", Key: active, Wrap: keyfile.WrapUser},
	}
	if err := keyfile.WriteFolder(ref.Dir, f); err != nil {
		t.Fatal(err)
	}
	var opened age.Identity
	if err := ring.DropFolderKey(ref, old, nil, func(id age.Identity) (int, error) { opened = id; return 0, nil }); err != nil {
		t.Fatal(err)
	}
	if opened == nil {
		t.Fatal("the count was not handed the key")
	}
	f, _ = keyfile.ReadFolder(ref.Dir)
	if len(f.Keys) != 1 || f.Keys[0].ID != active || f.Active != active {
		t.Fatalf("keys after the drop %+v, want only %s", f.Keys, active)
	}
	if len(f.Shares) != 1 || f.Shares[0].Key != active || f.Shares[0].Grantee != "a@x" {
		t.Fatalf("copies after the drop %+v, want a@x's of the active key", f.Shares)
	}
}
