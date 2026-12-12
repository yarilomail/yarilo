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

// A reader under user_key: none keeps their key in the METADATA dict, not on
// the mail volume: shares sync finds it there and gives them a copy.
func TestSharesSyncFindsADictKey(t *testing.T) {
	store := &memStore{m: map[string]string{}}
	root := t.TempDir()
	bob := FolderRef{User: "bob@x", Root: filepath.Join(root, "bob"), Dir: filepath.Join(root, "bob", "INBOX")}
	alice := FolderRef{User: "alice@x", Root: filepath.Join(root, "alice"), Dir: filepath.Join(root, "alice", "INBOX")}
	ring := NewRing(RingOptions{KeyType: keyfile.Hybrid, UserKey: "none", Store: store,
		Readers: func(FolderRef) ([]Grantee, error) { return []Grantee{{ID: bob.User, Root: bob.Root}}, nil }})
	for _, ref := range []FolderRef{bob, alice} {
		if err := os.MkdirAll(ref.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := ring.EnsureFolderKey(ref); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(bob.Root, keyfile.UserFile)); !os.IsNotExist(err) {
		t.Fatalf("bob's none key on the mail volume: %v", err)
	}
	losses, err := ring.SyncSharesForMove(alice)
	if err != nil || len(losses) != 0 {
		t.Fatalf("sync: %v, losses %+v", err, losses)
	}
	f, _ := keyfile.ReadFolder(alice.Dir)
	if len(f.SharesOf(bob.User)) != 1 {
		t.Fatalf("bob's copies %+v, want one", f.Shares)
	}
}
