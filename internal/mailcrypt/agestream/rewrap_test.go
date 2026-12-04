package agestream

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"strings"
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

// A header the library would refuse is not copied: a changed MAC, and a stanza
// body line longer than 64 columns. Nothing is written in either case, and the
// long line is refused for its length, not by a later check.
func TestRewrapRefusesAHeaderTheLibraryRefuses(t *testing.T) {
	// A recipient of the test's own whose stanza body takes several lines;
	// the shipped key types write one line, so no case of theirs has a full
	// line to lengthen.
	var owner age.Identity = padIdentity{}
	var sealed bytes.Buffer
	w, _ := NewWriter(&sealed, padRecipient{})
	w.Write([]byte("body"))
	w.Close()
	hdr, _ := age.ExtractHeader(bytes.NewReader(sealed.Bytes()))

	badMAC := append([]byte(nil), sealed.Bytes()...)
	macAt := bytes.LastIndex(hdr, []byte("--- ")) + 4
	if badMAC[macAt] == 'A' {
		badMAC[macAt] = 'B'
	} else {
		badMAC[macAt] = 'A'
	}

	// The stanza's first two 64-column body lines joined into one of 128.
	lines := bytes.SplitAfter(hdr, []byte("\n"))
	if len(lines[2]) != 65 || len(lines[3]) != 65 {
		t.Fatalf("setup: body lines of %d and %d bytes, want two full ones", len(lines[2]), len(lines[3]))
	}
	var long []byte
	long = append(long, lines[0]...)
	long = append(long, lines[1]...)
	long = append(long, bytes.TrimSuffix(lines[2], []byte("\n"))...)
	for _, l := range lines[3:] {
		long = append(long, l...)
	}
	long = append(long, sealed.Bytes()[len(hdr):]...)

	for _, tc := range []struct {
		name, why string
		file      []byte
	}{
		{"changed MAC", "MAC", badMAC},
		{"long body line", "columns", long},
	} {
		var out bytes.Buffer
		err := Rewrap(&out, bytes.NewReader(tc.file), []age.Identity{owner}, padRecipient{})
		if err == nil || out.Len() != 0 || !strings.Contains(err.Error(), tc.why) {
			t.Errorf("%s: err %v, %d bytes written; want a refusal naming %q and nothing", tc.name, err, out.Len(), tc.why)
		}
		if _, err := age.Decrypt(bytes.NewReader(tc.file), owner); err == nil {
			t.Errorf("%s: the library itself opens it, so the case proves nothing", tc.name)
		}
	}
}

// padRecipient wraps the file key in clear with padding, so its stanza body
// spans several 64-column lines. A test device only.
type padRecipient struct{}

func (padRecipient) Wrap(fileKey []byte) ([]*age.Stanza, error) {
	return []*age.Stanza{{Type: "test-pad", Body: append(append([]byte(nil), fileKey...), make([]byte, 120)...)}}, nil
}

type padIdentity struct{}

func (padIdentity) Unwrap(stanzas []*age.Stanza) ([]byte, error) {
	for _, s := range stanzas {
		if s.Type == "test-pad" && len(s.Body) >= 16 {
			return s.Body[:16], nil
		}
	}
	return nil, age.ErrIncorrectIdentity
}
