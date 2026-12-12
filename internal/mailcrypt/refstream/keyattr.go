package refstream

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"
	"strings"
)

// Protection is what wraps a key attribute's private value.
type Protection int

const (
	// ProtectNone is a value kept as it is.
	ProtectNone Protection = 0
	// ProtectKey is a value wrapped to another key (ECDH): a folder key to the
	// user key, a user key to the global key, a copy to the reader's key.
	ProtectKey Protection = 1
	// ProtectPassword is a value wrapped with a password.
	ProtectPassword Protection = 2
)

func (p Protection) String() string {
	switch p {
	case ProtectNone:
		return "none"
	case ProtectKey:
		return "key"
	case ProtectPassword:
		return "password"
	}
	return "protection(" + strconv.Itoa(int(p)) + ")"
}

var (
	// ErrPasswordNeeded is a password-protected key opened without one.
	ErrPasswordNeeded = errors.New("refstream/key: the key is protected by a password")
	// ErrWrongWrapKey is a key-protected value opened with a key other than
	// the one it names.
	ErrWrongWrapKey = errors.New("refstream/key: the value is wrapped to another key")
	// ErrKeyIDMismatch is a value that opened to a key other than the one it
	// names: a wrong password, or a damaged value.
	ErrKeyIDMismatch = errors.New("refstream/key: the opened key is not the one the value names")
)

// curveByOID maps the curve OIDs a key attribute names to the curves read.
var curveByOID = map[string]ecdh.Curve{
	"1.2.840.10045.3.1.7": ecdh.P256(),
	"1.3.132.0.34":        ecdh.P384(),
	"1.3.132.0.35":        ecdh.P521(),
	"1.3.101.110":         ecdh.X25519(),
}

// unsupportedCurve names the curves the reference makes and yarilo does not
// read.
var unsupportedCurve = map[string]string{
	"1.3.101.111": "X448",
}

// KeyAttr is a private key attribute in the reference's own text format,
// version 2: "2:<curve OID>:<protection>:…:<key id>".
type KeyAttr struct {
	Curve      ecdh.Curve
	Protection Protection
	// ID is the key's id, hex: the SHA-256 of its public key, as the mail
	// sealed to it names it.
	ID string
	// WrapID is the id of the key a ProtectKey value is wrapped to, hex.
	WrapID string

	data                  string
	cipher, salt, hashAlg string
	rounds                int
	peer                  string
}

// ParseKeyAttr reads a private key attribute value without opening it.
func ParseKeyAttr(value string) (*KeyAttr, error) {
	f := strings.Split(strings.TrimSpace(value), ":")
	if len(f) < 1 || f[0] != "2" {
		if len(f) > 0 && f[0] == "1" {
			return nil, fmt.Errorf("refstream/key: version 1 key attribute: %w", ErrUnsupported)
		}
		return nil, fmt.Errorf("refstream/key: not a version 2 key attribute: %w", ErrCorrupt)
	}
	if len(f) < 5 {
		return nil, fmt.Errorf("refstream/key: %d fields: %w", len(f), ErrCorrupt)
	}
	curve, ok := curveByOID[f[1]]
	if !ok {
		if name, known := unsupportedCurve[f[1]]; known {
			return nil, fmt.Errorf("refstream/key: %s keys: %w", name, ErrUnsupported)
		}
		return nil, fmt.Errorf("refstream/key: curve %s: %w", f[1], ErrUnsupported)
	}
	p, err := strconv.Atoi(f[2])
	if err != nil {
		return nil, fmt.Errorf("refstream/key: protection %q: %w", f[2], ErrCorrupt)
	}
	k := &KeyAttr{Curve: curve, Protection: Protection(p), ID: strings.ToLower(f[len(f)-1])}
	want := map[Protection]int{ProtectNone: 5, ProtectPassword: 9, ProtectKey: 11}
	n, ok := want[k.Protection]
	if !ok {
		return nil, fmt.Errorf("refstream/key: protection %d: %w", p, ErrCorrupt)
	}
	if len(f) != n {
		return nil, fmt.Errorf("refstream/key: %d fields for protection %s: %w", len(f), k.Protection, ErrCorrupt)
	}
	if k.Protection == ProtectNone {
		k.data = f[3]
		return k, nil
	}
	k.cipher, k.salt, k.hashAlg, k.data = f[3], f[4], f[5], f[7]
	if k.rounds, err = strconv.Atoi(f[6]); err != nil || k.rounds < 1 || k.rounds > maxRounds {
		return nil, fmt.Errorf("refstream/key: rounds %q: %w", f[6], ErrCorrupt)
	}
	if k.Protection == ProtectKey {
		k.peer, k.WrapID = f[8], strings.ToLower(f[9])
	}
	return k, nil
}

// Open unwraps the key: a ProtectNone value with neither argument, a
// ProtectPassword one with password, a ProtectKey one with wrap, the key whose
// id is WrapID. The opened key is checked against ID.
func (k *KeyAttr) Open(password []byte, wrap *ecdh.PrivateKey) (*ecdh.PrivateKey, error) {
	raw, err := hex.DecodeString(k.data)
	if err != nil {
		return nil, fmt.Errorf("refstream/key: value: %w", ErrCorrupt)
	}
	switch k.Protection {
	case ProtectPassword:
		if password == nil {
			return nil, ErrPasswordNeeded
		}
		if raw, err = k.unwrap(password, raw); err != nil {
			return nil, err
		}
	case ProtectKey:
		if wrap == nil {
			return nil, ErrWrongWrapKey
		}
		id, err := keyID(wrap.PublicKey())
		if err != nil {
			return nil, err
		}
		if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(id)), []byte(k.WrapID)) != 1 {
			return nil, ErrWrongWrapKey
		}
		pb, err := hex.DecodeString(k.peer)
		if err != nil {
			return nil, fmt.Errorf("refstream/key: peer key: %w", ErrCorrupt)
		}
		peer, err := peerKey(wrap.Curve(), pb)
		if err != nil {
			return nil, fmt.Errorf("refstream/key: peer key: %w", ErrCorrupt)
		}
		secret, err := wrap.ECDH(peer)
		if err != nil {
			return nil, fmt.Errorf("refstream/key: key agreement: %w", ErrCorrupt)
		}
		if raw, err = k.unwrap(secret, raw); err != nil {
			return nil, err
		}
	}
	priv, err := privateFrom(k.Curve, raw)
	if err != nil {
		if k.Protection == ProtectPassword {
			return nil, ErrKeyIDMismatch
		}
		return nil, err
	}
	id, err := keyID(priv.PublicKey())
	if err != nil {
		return nil, err
	}
	if hex.EncodeToString(id) != k.ID {
		return nil, ErrKeyIDMismatch
	}
	return priv, nil
}

var keyHashes = map[string]func() hash.Hash{
	"sha256": sha256.New,
	"sha384": sha512.New384,
	"sha512": sha512.New,
}

// unwrap is the reference's key cipher: PBKDF2 of secret and salt gives the
// cipher key and IV; the only cipher it writes is aes-256-ctr.
func (k *KeyAttr) unwrap(secret, data []byte) ([]byte, error) {
	keyLen := map[string]int{"aes-128-ctr": 16, "aes-192-ctr": 24, "aes-256-ctr": 32}[strings.ToLower(k.cipher)]
	if keyLen == 0 {
		return nil, fmt.Errorf("refstream/key: cipher %s: %w", k.cipher, ErrUnsupported)
	}
	h, ok := keyHashes[strings.ToLower(k.hashAlg)]
	if !ok {
		return nil, fmt.Errorf("refstream/key: hash %s: %w", k.hashAlg, ErrUnsupported)
	}
	salt, err := hex.DecodeString(k.salt)
	if err != nil {
		return nil, fmt.Errorf("refstream/key: salt: %w", ErrCorrupt)
	}
	t, err := pbkdf2.Key(h, string(secret), salt, k.rounds, keyLen+aes.BlockSize)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(t[:keyLen])
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCTR(block, t[keyLen:]).XORKeyStream(out, data)
	return out, nil
}

// privateFrom reads the private value: an MPI (a 32-bit big-endian length,
// then the magnitude) for the NIST curves, the raw 32 bytes for X25519.
func privateFrom(curve ecdh.Curve, raw []byte) (*ecdh.PrivateKey, error) {
	if curve == ecdh.X25519() {
		k, err := curve.NewPrivateKey(raw)
		if err != nil {
			return nil, fmt.Errorf("refstream/key: %w", ErrCorrupt)
		}
		return k, nil
	}
	if len(raw) < 4 {
		return nil, fmt.Errorf("refstream/key: private value: %w", ErrCorrupt)
	}
	n := binary.BigEndian.Uint32(raw)
	b := raw[4:]
	if uint64(n) != uint64(len(b)) || (len(b) > 0 && b[0]&0x80 != 0) {
		return nil, fmt.Errorf("refstream/key: private value: %w", ErrCorrupt)
	}
	for len(b) > 0 && b[0] == 0 {
		b = b[1:]
	}
	size := (ellipticOf[curve].Params().BitSize + 7) / 8
	if len(b) > size {
		return nil, fmt.Errorf("refstream/key: private value: %w", ErrCorrupt)
	}
	scalar := make([]byte, size)
	copy(scalar[size-len(b):], b)
	k, err := curve.NewPrivateKey(scalar)
	if err != nil {
		return nil, fmt.Errorf("refstream/key: %w", ErrCorrupt)
	}
	return k, nil
}

// PublicAttr is a public key attribute: "2:<DER SubjectPublicKeyInfo>:<id>".
type PublicAttr struct {
	Key *ecdh.PublicKey
	ID  string
}

// ParsePublicAttr reads a public key attribute and checks its id.
func ParsePublicAttr(value string) (*PublicAttr, error) {
	f := strings.Split(strings.TrimSpace(value), ":")
	if len(f) != 3 || f[0] != "2" {
		return nil, fmt.Errorf("refstream/key: public key attribute: %w", ErrCorrupt)
	}
	der, err := hex.DecodeString(f[1])
	if err != nil {
		return nil, fmt.Errorf("refstream/key: public key: %w", ErrCorrupt)
	}
	pub, err := publicFromSPKI(der)
	if err != nil {
		return nil, err
	}
	id, err := keyID(pub)
	if err != nil {
		return nil, err
	}
	if hex.EncodeToString(id) != strings.ToLower(f[2]) {
		return nil, ErrKeyIDMismatch
	}
	return &PublicAttr{Key: pub, ID: hex.EncodeToString(id)}, nil
}

// KeyIDHex is a key's id as attributes and mail name it.
func KeyIDHex(pub *ecdh.PublicKey) (string, error) {
	id, err := keyID(pub)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(id), nil
}

var oidX25519 = asn1.ObjectIdentifier{1, 3, 101, 110}

// publicFromSPKI reads a DER SubjectPublicKeyInfo: an EC point compressed or
// not, or an X25519 key.
func publicFromSPKI(der []byte) (*ecdh.PublicKey, error) {
	var spki struct {
		Algo pkix.AlgorithmIdentifier
		Key  asn1.BitString
	}
	if rest, err := asn1.Unmarshal(der, &spki); err != nil || len(rest) != 0 {
		return nil, fmt.Errorf("refstream/key: public key: %w", ErrCorrupt)
	}
	switch {
	case spki.Algo.Algorithm.Equal(oidX25519):
		pub, err := ecdh.X25519().NewPublicKey(spki.Key.Bytes)
		if err != nil {
			return nil, fmt.Errorf("refstream/key: public key: %w", ErrCorrupt)
		}
		return pub, nil
	case spki.Algo.Algorithm.Equal(oidX448):
		return nil, fmt.Errorf("refstream/key: X448 keys: %w", ErrUnsupported)
	case spki.Algo.Algorithm.Equal(oidECPublicKey):
		var curveOID asn1.ObjectIdentifier
		if _, err := asn1.Unmarshal(spki.Algo.Parameters.FullBytes, &curveOID); err != nil {
			return nil, fmt.Errorf("refstream/key: public key curve: %w", ErrCorrupt)
		}
		curve, ok := curveByOID[curveOID.String()]
		if !ok {
			return nil, fmt.Errorf("refstream/key: curve %s: %w", curveOID, ErrUnsupported)
		}
		pub, err := peerKey(curve, spki.Key.Bytes)
		if err != nil {
			return nil, fmt.Errorf("refstream/key: public key: %w", ErrCorrupt)
		}
		return pub, nil
	}
	return nil, fmt.Errorf("refstream/key: public key algorithm %s: %w", spki.Algo.Algorithm, ErrUnsupported)
}

// CurveName is a curve's name as lists show it.
func CurveName(c ecdh.Curve) string {
	switch c {
	case ecdh.P256():
		return "P-256"
	case ecdh.P384():
		return "P-384"
	case ecdh.P521():
		return "P-521"
	case ecdh.X25519():
		return "X25519"
	}
	return "unknown"
}

// NoneAttr writes k as an unprotected version 2 key attribute, the form a
// reference key takes inside our own wrapping once a password change
// carried it (§14.2).
func NoneAttr(k *ecdh.PrivateKey) (string, error) {
	var oid string
	for o, c := range curveByOID {
		if c == k.Curve() {
			oid = o
		}
	}
	if oid == "" {
		return "", fmt.Errorf("refstream/key: curve: %w", ErrUnsupported)
	}
	v := k.Bytes()
	if k.Curve() != ecdh.X25519() {
		b := v
		for len(b) > 0 && b[0] == 0 {
			b = b[1:]
		}
		if len(b) > 0 && b[0]&0x80 != 0 {
			b = append([]byte{0}, b...)
		}
		v = binary.BigEndian.AppendUint32(nil, uint32(len(b)))
		v = append(v, b...)
	}
	id, err := KeyIDHex(k.PublicKey())
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("2:%s:0:%s:%s", oid, hex.EncodeToString(v), id), nil
}
