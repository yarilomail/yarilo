// Package refkeytest writes key attributes as the reference writes them, for
// tests: vectors made without the reference, every key in them made by the
// test.
package refkeytest

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
)

// OIDs of the curves, as the attribute names them.
var OIDs = map[ecdh.Curve]string{
	ecdh.P256():   "1.2.840.10045.3.1.7",
	ecdh.P384():   "1.3.132.0.34",
	ecdh.P521():   "1.3.132.0.35",
	ecdh.X25519(): "1.3.101.110",
}

var curveOIDs = map[ecdh.Curve]asn1.ObjectIdentifier{
	ecdh.P256(): {1, 2, 840, 10045, 3, 1, 7},
	ecdh.P384(): {1, 3, 132, 0, 34},
	ecdh.P521(): {1, 3, 132, 0, 35},
}

func mpi(b []byte) []byte {
	for len(b) > 0 && b[0] == 0 {
		b = b[1:]
	}
	if len(b) > 0 && b[0]&0x80 != 0 {
		b = append([]byte{0}, b...)
	}
	out := make([]byte, 4, 4+len(b))
	binary.BigEndian.PutUint32(out, uint32(len(b)))
	return append(out, b...)
}

func privateValue(k *ecdh.PrivateKey) []byte {
	if k.Curve() == ecdh.X25519() {
		return k.Bytes()
	}
	return mpi(k.Bytes())
}

func ctrWrap(secret, salt, data []byte) []byte {
	m, err := pbkdf2.Key(sha256.New, string(secret), salt, 2048, 32+aes.BlockSize)
	if err != nil {
		panic(err)
	}
	b, _ := aes.NewCipher(m[:32])
	out := make([]byte, len(data))
	cipher.NewCTR(b, m[32:]).XORKeyStream(out, data)
	return out
}

// Compressed is the SEC 1 compressed form of a NIST public key, X25519 raw.
func Compressed(pub *ecdh.PublicKey) []byte {
	b := pub.Bytes()
	if pub.Curve() == ecdh.X25519() {
		return b
	}
	n := (len(b) - 1) / 2
	out := make([]byte, 1+n)
	out[0] = 2 | b[len(b)-1]&1
	copy(out[1:], b[1:1+n])
	return out
}

// ID is a key's id, hex.
func ID(pub *ecdh.PublicKey) string {
	s, err := refstream.KeyIDHex(pub)
	if err != nil {
		panic(err)
	}
	return s
}

// Private writes k's private key attribute: with no protection, with
// password, or wrapped to wrap. compressed picks the ephemeral key's form.
func Private(k *ecdh.PrivateKey, password []byte, wrap *ecdh.PublicKey, compressed bool) string {
	oid := OIDs[k.Curve()]
	id := ID(k.PublicKey())
	v := privateValue(k)
	if password == nil && wrap == nil {
		return fmt.Sprintf("2:%s:0:%s:%s", oid, hex.EncodeToString(v), id)
	}
	salt := make([]byte, 8)
	_, _ = rand.Read(salt)
	if password != nil {
		return fmt.Sprintf("2:%s:2:aes-256-ctr:%s:sha256:2048:%s:%s", oid, hex.EncodeToString(salt), hex.EncodeToString(ctrWrap(password, salt, v)), id)
	}
	eph, err := wrap.Curve().GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	secret, err := eph.ECDH(wrap)
	if err != nil {
		panic(err)
	}
	peer := eph.PublicKey().Bytes()
	if compressed {
		peer = Compressed(eph.PublicKey())
	}
	return fmt.Sprintf("2:%s:1:aes-256-ctr:%s:sha256:2048:%s:%s:%s:%s", oid, hex.EncodeToString(salt), hex.EncodeToString(ctrWrap(secret, salt, v)), hex.EncodeToString(peer), ID(wrap), id)
}

// Public writes pub's public key attribute, the EC point compressed.
func Public(pub *ecdh.PublicKey) string {
	var der []byte
	if oid, ok := curveOIDs[pub.Curve()]; ok {
		params, _ := asn1.Marshal(oid)
		pt := Compressed(pub)
		der, _ = asn1.Marshal(struct {
			Algo pkix.AlgorithmIdentifier
			Key  asn1.BitString
		}{pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 840, 10045, 2, 1}, Parameters: asn1.RawValue{FullBytes: params}}, asn1.BitString{Bytes: pt, BitLength: 8 * len(pt)}})
	} else {
		der, _ = asn1.Marshal(struct {
			Algo pkix.AlgorithmIdentifier
			Key  asn1.BitString
		}{pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 3, 101, 110}}, asn1.BitString{Bytes: pub.Bytes(), BitLength: 8 * len(pub.Bytes())}})
	}
	return "2:" + hex.EncodeToString(der) + ":" + ID(pub)
}
