package refstream_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream/refkeytest"
)

var testCurves = []struct {
	name  string
	curve ecdh.Curve
	oid   string
}{
	{"P-256", ecdh.P256(), "1.2.840.10045.3.1.7"},
	{"P-384", ecdh.P384(), "1.3.132.0.34"},
	{"P-521", ecdh.P521(), "1.3.132.0.35"},
	{"X25519", ecdh.X25519(), "1.3.101.110"},
}

func encodeAttr(_ *testing.T, _ string, k *ecdh.PrivateKey, password []byte, wrap *ecdh.PublicKey, compressed bool) string {
	return refkeytest.Private(k, password, wrap, compressed)
}

func encodePublic(_ *testing.T, pub *ecdh.PublicKey) string { return refkeytest.Public(pub) }

func idHex(_ *testing.T, pub *ecdh.PublicKey) string { return refkeytest.ID(pub) }

func TestKeyAttrOpensEachProtectionOnEachCurve(t *testing.T) {
	for _, c := range testCurves {
		for _, compressed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/compressed=%v", c.name, compressed), func(t *testing.T) {
				global, _ := c.curve.GenerateKey(rand.Reader)
				user, _ := c.curve.GenerateKey(rand.Reader)
				folder, _ := c.curve.GenerateKey(rand.Reader)
				pw := []byte("login password")

				rows := []struct {
					name     string
					attr     string
					password []byte
					wrap     *ecdh.PrivateKey
					want     *ecdh.PrivateKey
					prot     refstream.Protection
				}{
					{"user none", encodeAttr(t, c.oid, user, nil, nil, compressed), nil, nil, user, refstream.ProtectNone},
					{"user password", encodeAttr(t, c.oid, user, pw, nil, compressed), pw, nil, user, refstream.ProtectPassword},
					{"user to global", encodeAttr(t, c.oid, user, nil, global.PublicKey(), compressed), nil, global, user, refstream.ProtectKey},
					{"folder to user", encodeAttr(t, c.oid, folder, nil, user.PublicKey(), compressed), nil, user, folder, refstream.ProtectKey},
				}
				for _, r := range rows {
					a, err := refstream.ParseKeyAttr(r.attr)
					if err != nil {
						t.Fatalf("%s: parse: %v", r.name, err)
					}
					if a.Protection != r.prot || a.Curve != c.curve || a.ID != idHex(t, r.want.PublicKey()) {
						t.Fatalf("%s: parsed %v %v %s", r.name, a.Protection, a.Curve, a.ID)
					}
					got, err := a.Open(r.password, r.wrap)
					if err != nil {
						t.Fatalf("%s: open: %v", r.name, err)
					}
					if !got.Equal(r.want) {
						t.Fatalf("%s: opened another key", r.name)
					}
				}
				p, err := refstream.ParsePublicAttr(encodePublic(t, folder.PublicKey()))
				if err != nil || !p.Key.Equal(folder.PublicKey()) {
					t.Fatalf("public: %v", err)
				}
			})
		}
	}
}

func TestKeyAttrRefusals(t *testing.T) {
	c := testCurves[0]
	user, _ := c.curve.GenerateKey(rand.Reader)
	other, _ := c.curve.GenerateKey(rand.Reader)
	pw := []byte("right")
	byPW, _ := refstream.ParseKeyAttr(encodeAttr(t, c.oid, user, pw, nil, false))
	wrapped, _ := refstream.ParseKeyAttr(encodeAttr(t, c.oid, user, nil, other.PublicKey(), false))

	if _, err := byPW.Open(nil, nil); !errors.Is(err, refstream.ErrPasswordNeeded) {
		t.Fatalf("no password: %v", err)
	}
	if _, err := byPW.Open([]byte("wrong"), nil); !errors.Is(err, refstream.ErrKeyIDMismatch) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := wrapped.Open(nil, user); !errors.Is(err, refstream.ErrWrongWrapKey) {
		t.Fatalf("wrong wrap key: %v", err)
	}
	if _, err := wrapped.Open(nil, nil); !errors.Is(err, refstream.ErrWrongWrapKey) {
		t.Fatalf("no wrap key: %v", err)
	}
	for name, v := range map[string]string{
		"X448":      "2:1.3.101.111:0:00:00",
		"version 1": "1:415:0:00:00",
	} {
		_, err := refstream.ParseKeyAttr(v)
		if !errors.Is(err, refstream.ErrUnsupported) || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, v := range []string{"2:1.2.840.10045.3.1.7:2:aes-256-ctr:00:00", "2:1.2.840.10045.3.1.7:7:00:00", "x"} {
		if _, err := refstream.ParseKeyAttr(v); !errors.Is(err, refstream.ErrCorrupt) {
			t.Fatalf("%q: %v", v, err)
		}
	}
	// A value naming a key id other than the one it holds does not open.
	none := encodeAttr(t, c.oid, user, nil, nil, false)
	bad := none[:strings.LastIndex(none, ":")+1] + idHex(t, other.PublicKey())
	a, _ := refstream.ParseKeyAttr(bad)
	if _, err := a.Open(nil, nil); !errors.Is(err, refstream.ErrKeyIDMismatch) {
		t.Fatalf("id mismatch: %v", err)
	}
}
