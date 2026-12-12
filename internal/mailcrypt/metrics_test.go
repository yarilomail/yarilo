package mailcrypt

import (
	"bytes"
	"crypto/ecdh"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
)

func TestMetrics(t *testing.T) {
	enc, _ := ageLayer(t)
	l := enc.ForDriver("metrics-test")
	other, _ := ageLayer(t)
	stranger := other.ForDriver("metrics-test")

	sealedBefore := testutil.ToFloat64(metricSealed.WithLabelValues("metrics-test"))
	body := sealed(t, l, bytes.Repeat([]byte("x"), 70000))
	if d := testutil.ToFloat64(metricSealed.WithLabelValues("metrics-test")) - sealedBefore; d != 1 {
		t.Fatalf("sealed +%v", d)
	}
	failed := func(op, reason string) float64 {
		return testutil.ToFloat64(metricFailed.WithLabelValues("metrics-test", op, reason))
	}
	cases := []struct {
		name, op, reason string
		run              func()
	}{
		{"planted", "seal", "planted", func() { _ = l.Seal(io.Discard, bytes.NewReader(body)) }},
		{"wrong key", "open", "no-key", func() { _, _ = stranger.Open(newBody(body), nil) }},
		{"corrupt chunk", "read", "integrity", func() {
			bad := append([]byte(nil), body...)
			bad[400] ^= 1 // the first chunk: the last is checked at Open, to learn the size
			if o, err := l.Open(newBody(bad), nil); err == nil {
				_, _ = io.ReadAll(o)
			}
		}},
	}
	for _, c := range cases {
		before := failed(c.op, c.reason)
		c.run()
		if d := failed(c.op, c.reason) - before; d != 1 {
			t.Errorf("%s: failed{%s,%s} +%v", c.name, c.op, c.reason, d)
		}
	}
	openedBefore := testutil.ToFloat64(metricOpened.WithLabelValues("metrics-test", "age"))
	open(t, l, body)
	if d := testutil.ToFloat64(metricOpened.WithLabelValues("metrics-test", "age")) - openedBefore; d != 1 {
		t.Errorf("opened{age} +%v", d)
	}

	stream, key, _ := referenceVector(t)
	cache, err := NewCache(t.TempDir(), 100)
	if err != nil {
		t.Fatal(err)
	}
	ref := New(Options{ReferenceKeys: []*ecdh.PrivateKey{key}, Cache: cache})
	bypassBefore := testutil.ToFloat64(metricCacheBypass)
	open(t, ref, stream)
	if d := testutil.ToFloat64(metricCacheBypass) - bypassBefore; d != 1 {
		t.Errorf("cache bypass +%v", d)
	}
}

// Each refusal is counted under its own reason: a locked user key and a
// reader without a copy are locked, not integrity, which is left to a body
// that opened and did not verify (docs-internal#402).
func TestTheFailureReasons(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{ErrUserKeyLocked, "locked"},
		{fmt.Errorf("view: %w", ErrNoShareCopy), "locked"},
		{ErrNoKey, "no-key"},
		{refstream.ErrIntegrity, "integrity"},
		{refstream.ErrTruncated, "truncated"},
		{ErrPlanted, "planted"},
	} {
		if got := reason(c.err); got != c.want {
			t.Errorf("%v: %s, want %s", c.err, got, c.want)
		}
	}
}

// A password view without the session's key counts the open of its mail as
// locked; a body whose payload was damaged counts as integrity.
func TestALockedOpenIsNotIntegrity(t *testing.T) {
	ring := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "password"})
	l := New(Options{Ring: ring}).ForDriver("maildir")
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	key, err := l.UnlockUser(inbox, []byte("pw"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	with := inbox
	with.Key = key
	v, _ := l.For(with)
	sealed := sealOpen(t, v, strings.Repeat("mail ", 100))

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	locked0 := testutil.ToFloat64(metricFailed.WithLabelValues("maildir", "open", "locked"))
	integrity0 := testutil.ToFloat64(metricFailed.WithLabelValues("maildir", "open", "integrity"))
	bare, _ := l.For(inbox)
	if _, err := openView(bare, sealed); !errors.Is(err, ErrUserKeyLocked) {
		t.Fatalf("no session key: %v", err)
	}
	if d := testutil.ToFloat64(metricFailed.WithLabelValues("maildir", "open", "locked")) - locked0; d != 1 {
		t.Fatalf("%v locked opens counted, want 1", d)
	}
	damaged := append([]byte(nil), sealed...)
	damaged[len(damaged)-5] ^= 0xff
	if _, err := openView(v, damaged); err == nil {
		t.Fatal("a damaged body opened")
	}
	if d := testutil.ToFloat64(metricFailed.WithLabelValues("maildir", "open", "integrity")) +
		testutil.ToFloat64(metricFailed.WithLabelValues("maildir", "read", "integrity")) - integrity0; d < 1 {
		t.Fatal("a damaged body was not counted integrity")
	}
	var lockedLine, integrityLine string
	for _, l := range strings.Split(logs.String(), "\n") {
		switch {
		case strings.Contains(l, "reason=locked"):
			lockedLine = l
		case strings.Contains(l, "reason=integrity"):
			integrityLine = l
		}
	}
	if !strings.Contains(lockedLine, "level=DEBUG") || !strings.Contains(lockedLine, "user=u@x") || !strings.Contains(lockedLine, inbox.Dir) {
		t.Fatalf("the locked open's line: %q", lockedLine)
	}
	if !strings.Contains(integrityLine, "level=ERROR") || !strings.Contains(integrityLine, "user=u@x") {
		t.Fatalf("the damaged body's line: %q", integrityLine)
	}
}
