package keyfile

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"

	"filippo.io/age"
)

// Under "password" the user key opens with the login password alone; a wrong
// one is ErrWrongPassword and says nothing of either password; each wrap takes
// a fresh salt; a file asking for more scrypt work than ours is refused
// (MAILCRYPT §14.4).
func TestTheUserKeyOpensWithItsPassword(t *testing.T) {
	id, pub, err := NewIdentity(X25519)
	if err != nil {
		t.Fatal(err)
	}
	pw := []byte("correct horse")
	wrapped, err := WrapIdentityWithPassword(id, pw)
	if err != nil {
		t.Fatal(err)
	}
	u := &UserKey{Protection: "password", Public: pub, Private: wrapped}
	got, err := u.IdentityWithPassword(pw)
	if err != nil || got.(interface{ String() string }).String() != id.(interface{ String() string }).String() {
		t.Fatalf("the password does not open the key: %v", err)
	}
	_, err = u.IdentityWithPassword([]byte("battery staple"))
	if !errors.Is(err, ErrWrongPassword) || strings.Contains(err.Error(), "battery") || strings.Contains(err.Error(), "horse") {
		t.Fatalf("a wrong password: %v", err)
	}
	if _, err := (&UserKey{Protection: "server", Private: wrapped}).IdentityWithPassword(pw); err == nil {
		t.Fatal("a server-wrapped key was opened by a password")
	}

	again, _ := WrapIdentityWithPassword(id, pw)
	if again == wrapped {
		t.Fatal("two wraps are the same: the salt is not fresh")
	}
	if strings.Contains(wrapped, "horse") || strings.Contains(string(mustB64(t, wrapped)), "horse") {
		t.Fatal("the wrapped key carries the password")
	}

	// A file that asks for 2^20 is refused, not derived.
	r, _ := age.NewScryptRecipient(string(pw))
	r.SetWorkFactor(PasswordWorkFactor + 5)
	var buf bytes.Buffer
	w, _ := age.Encrypt(&buf, r)
	io.WriteString(w, id.(interface{ String() string }).String()) //nolint:errcheck
	w.Close()                                                     //nolint:errcheck
	heavy := &UserKey{Protection: "password", Private: base64.StdEncoding.EncodeToString(buf.Bytes())}
	if _, err := heavy.IdentityWithPassword(pw); err == nil {
		t.Fatal("a key file asking for 2^20 scrypt work was derived")
	}
}

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
