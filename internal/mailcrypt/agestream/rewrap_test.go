package agestream

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"testing"

	"filippo.io/age"
)

// A body re-wrapped to another key opens with the library itself under that
// key, byte for byte, and no longer under the old one; the payload is copied
// as it was (MAILCRYPT §14.5).
func TestRewrapOpensWithTheLibraryUnderTheNewKey(t *testing.T) {
	newX25519 := func() (age.Identity, age.Recipient) {
		id, err := age.GenerateX25519Identity()
		if err != nil {
			t.Fatal(err)
		}
		return id, id.Recipient()
	}
	newHybrid := func() (age.Identity, age.Recipient) {
		id, err := age.GenerateHybridIdentity()
		if err != nil {
			t.Fatal(err)
		}
		return id, id.Recipient()
	}
	for _, tc := range []struct {
		name     string
		from, to func() (age.Identity, age.Recipient)
		size     int
	}{
		{"x25519, small", newX25519, newX25519, 100},
		{"x25519, several chunks", newX25519, newX25519, 3*chunkSize + 17},
		{"x25519 to hybrid", newX25519, newHybrid, 5000},
		{"hybrid to x25519", newHybrid, newX25519, 5000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldID, oldR := tc.from()
			newID, newR := tc.to()
			plain := make([]byte, tc.size)
			if _, err := rand.Read(plain); err != nil {
				t.Fatal(err)
			}
			var sealed bytes.Buffer
			w, err := NewWriter(&sealed, oldR)
			if err != nil {
				t.Fatal(err)
			}
			w.Write(plain)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}

			var moved bytes.Buffer
			if err := Rewrap(&moved, bytes.NewReader(sealed.Bytes()), []age.Identity{oldID}, newR); err != nil {
				t.Fatal(err)
			}
			r, err := age.Decrypt(bytes.NewReader(moved.Bytes()), newID)
			if err != nil {
				t.Fatalf("the library does not open the re-wrapped body: %v", err)
			}
			got, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(got, plain) {
				t.Fatalf("plaintext differs after re-wrap (err %v)", err)
			}
			if _, err := age.Decrypt(bytes.NewReader(moved.Bytes()), oldID); err == nil {
				t.Fatal("the old key still opens the re-wrapped body")
			}
			// The payload is the old one, byte for byte.
			oldHdr, _ := age.ExtractHeader(bytes.NewReader(sealed.Bytes()))
			newHdr, _ := age.ExtractHeader(bytes.NewReader(moved.Bytes()))
			if !bytes.Equal(sealed.Bytes()[len(oldHdr):], moved.Bytes()[len(newHdr):]) {
				t.Fatal("the payload was not copied as it was")
			}
		})
	}
}

// A header no given identity opens is refused, and nothing is written.
func TestRewrapRefusesAForeignHeader(t *testing.T) {
	owner, _ := age.GenerateX25519Identity()
	stranger, _ := age.GenerateX25519Identity()
	var sealed bytes.Buffer
	w, _ := NewWriter(&sealed, owner.Recipient())
	w.Write([]byte("x"))
	w.Close()
	var out bytes.Buffer
	err := Rewrap(&out, bytes.NewReader(sealed.Bytes()), []age.Identity{stranger}, stranger.Recipient())
	if !errors.Is(err, ErrNoFileKey) || out.Len() != 0 {
		t.Fatalf("err %v, %d bytes written; want ErrNoFileKey and nothing", err, out.Len())
	}
}
