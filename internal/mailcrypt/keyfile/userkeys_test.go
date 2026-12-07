package keyfile

import (
	"os"
	"path/filepath"
	"testing"
)

// The user key file holds every key and names the active one (MAILCRYPT
// §14.2); a file written before, with one key, reads as that key, active, and
// so does the METADATA dict's single identity.
func TestUserKeysKeepEveryKey(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, UserFile), []byte(`{"v":1,"protection":"server","public":"age1old","private":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	u, err := ReadUser(root)
	if err != nil || u.Active != "age1old" || len(u.Keys) != 1 || u.ActiveKey().Protection != "server" {
		t.Fatalf("a one-key file reads as %+v (%v)", u, err)
	}
	u.Add(UserKey{Protection: "server", Public: "age1new", Private: "y"})
	if err := WriteUser(root, u); err != nil {
		t.Fatal(err)
	}
	back, err := ReadUser(root)
	if err != nil || back.Active != "age1new" || len(back.Keys) != 2 || back.Key("age1old") == nil {
		t.Fatalf("after Add the file reads %+v (%v), want both keys, the new one active", back, err)
	}

	id, pub, _ := NewIdentity(X25519)
	legacy, err := ParseUser(id.(interface{ String() string }).String())
	if err != nil || legacy.Active != pub || legacy.ActiveKey().Protection != "none" {
		t.Fatalf("a dict entry of one identity reads %+v (%v)", legacy, err)
	}
	if got, err := legacy.ActiveKey().IdentityNone(); err != nil || RecipientString(recipientOfIdentity(got)) != pub {
		t.Fatalf("its key opens as %v (%v)", got, err)
	}
	legacy.Add(UserKey{Protection: "none", Public: "age1second"})
	text, _ := legacy.Format()
	again, err := ParseUser(text)
	if err != nil || len(again.Keys) != 2 || again.Active != "age1second" {
		t.Fatalf("a dict entry round trip: %+v (%v)", again, err)
	}
}
