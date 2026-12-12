package mailcrypt

import (
	"crypto/ecdh"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
)

// A reference body that does not decrypt to its end has no size: SizeErr
// answers why and counts it, where Size used to answer 0 and nothing else.
func TestAReferenceBodyThatDoesNotDecryptHasNoSize(t *testing.T) {
	dir := filepath.Join("refstream", "testdata", "reference")
	body, err := os.ReadFile(filepath.Join(dir, "X25519-gcm-1000.bin"))
	if err != nil {
		t.Fatal(err)
	}
	pemKey, err := os.ReadFile(filepath.Join(dir, "X25519.pem"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := refstream.ParsePrivateKeyPEM(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	l := New(Options{ReferenceKeys: []*ecdh.PrivateKey{key}}).ForDriver("refsize-test")
	bad := append([]byte(nil), body...)
	bad[len(bad)-1] ^= 1 // the last chunk's tag: the header still opens
	o, err := l.Open(newBody(bad), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer o.Close()
	sr, ok := o.(interface{ SizeErr() (int64, error) })
	if !ok {
		t.Fatalf("%T has no SizeErr", o)
	}
	before := testutil.ToFloat64(metricFailed.WithLabelValues("refsize-test", "read", "integrity"))
	if n, err := sr.SizeErr(); err == nil {
		t.Fatalf("size %d, no error", n)
	}
	if d := testutil.ToFloat64(metricFailed.WithLabelValues("refsize-test", "read", "integrity")) - before; d != 1 {
		t.Fatalf("failed{read,integrity} +%v", d)
	}
	if n := o.Size(); n != 0 {
		t.Fatalf("Size %d", n)
	}

	good, err := l.Open(newBody(body), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer good.Close()
	if n, err := good.(interface{ SizeErr() (int64, error) }).SizeErr(); err != nil || n != good.Size() || n == 0 {
		t.Fatalf("intact body: %d, %v; Size %d", n, err, good.Size())
	}
}
