package keyfile

import (
	"errors"
	"testing"

	"filippo.io/age"
)

// Every unwrap checks the private half against the public half on file: a
// folder key, a user key under the server key and under a password, and a
// reader's copy; a matching pair opens.
func TestUnwrapChecksThePublicHalf(t *testing.T) {
	user, _ := age.GenerateX25519Identity()
	server, _ := age.GenerateX25519Identity()
	other, _ := age.GenerateX25519Identity()
	wrong := other.Recipient().String()

	fk, _, err := NewFolderKey(X25519, user.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fk.Identity(user); err != nil {
		t.Fatalf("a matching folder key: %v", err)
	}
	bad := fk
	bad.Public = wrong
	if _, err := bad.Identity(user); !errors.Is(err, ErrPublicMismatch) {
		t.Fatalf("a folder key with another public half: %v", err)
	}

	id, pub, _ := NewIdentity(X25519)
	wrapped, _ := WrapIdentity(id, server.Recipient())
	uk := UserKey{Protection: "server", Public: pub, Private: wrapped}
	if _, err := uk.Identity([]age.Identity{server}); err != nil {
		t.Fatalf("a matching server user key: %v", err)
	}
	uk.Public = wrong
	if _, err := uk.Identity([]age.Identity{server}); !errors.Is(err, ErrPublicMismatch) {
		t.Fatalf("a server user key with another public half: %v", err)
	}

	pw, _ := WrapIdentityWithPassword(id, []byte("pw"))
	pk := UserKey{Protection: "password", Public: pub, Private: pw}
	if _, err := pk.IdentityWithPassword([]byte("pw")); err != nil {
		t.Fatalf("a matching password user key: %v", err)
	}
	pk.Public = wrong
	if _, err := pk.IdentityWithPassword([]byte("pw")); !errors.Is(err, ErrPublicMismatch) {
		t.Fatalf("a password user key with another public half: %v", err)
	}

	reader, _ := age.GenerateX25519Identity()
	fid, _ := fk.Identity(user)
	copyPriv, _ := WrapIdentity(fid, reader.Recipient())
	f := &Folder{Keys: []FolderKey{fk}}
	sh := Share{Grantee: "r@x", Key: fk.ID, Wrap: WrapUser, Private: copyPriv}
	if _, err := f.UnwrapShare(sh, reader); err != nil {
		t.Fatalf("a matching copy: %v", err)
	}
	f.Keys[0].Public = wrong
	if _, err := f.UnwrapShare(sh, reader); !errors.Is(err, ErrPublicMismatch) {
		t.Fatalf("a copy of a key with another public half: %v", err)
	}
}
