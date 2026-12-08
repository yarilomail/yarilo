package mailcrypt

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

func cacheCount(result string) float64 {
	return testutil.ToFloat64(metricKeyCache.WithLabelValues(result))
}

func folderRef(t *testing.T, root, user, name string) FolderRef {
	t.Helper()
	ref := FolderRef{User: user, Root: root, Dir: filepath.Join(root, name), Folder: name}
	if err := os.MkdirAll(ref.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return ref
}

// Under user_key: server a folder's view keeps the file keys it unwraps: the
// second open of a body is a cache hit. Another folder's view, through the
// same process store, is not answered with them: the entries are scoped by
// the folder's key ids, so a body of A presented to B's view stays closed
// (docs-internal#398).
func TestAFolderViewCachesItsFileKeysScopedToTheFolder(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	l := New(Options{Ring: newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}}, 16, time.Now)})
	root := t.TempDir()
	a, b := folderRef(t, root, "u@x", "A"), folderRef(t, root, "u@x", "B")
	for _, ref := range []FolderRef{a, b} {
		if err := l.EnsureFolderKey(ref); err != nil {
			t.Fatal(err)
		}
	}
	va, _ := l.For(a)
	sealed := sealOpen(t, va, "in A")
	if got, err := openView(va, sealed); err != nil || got != "in A" {
		t.Fatalf("first open: %q %v", got, err)
	}
	hits := cacheCount("hit")
	va2, _ := l.For(a)
	if got, err := openView(va2, sealed); err != nil || got != "in A" {
		t.Fatalf("second open: %q %v", got, err)
	}
	if cacheCount("hit")-hits != 1 {
		t.Fatalf("the second open through a fresh view of A was %v hits, want 1", cacheCount("hit")-hits)
	}
	vb, _ := l.For(b)
	if got, err := openView(vb, sealed); err == nil {
		t.Fatalf("B's view opened A's body through the shared cache: %q", got)
	}
}

// Under user_key: password the file keys a session unwraps live in its own
// store: a session after a release starts from an empty one, and a ref with no
// store opens but caches nothing.
func TestUnderPasswordTheFileKeysGoWithTheSession(t *testing.T) {
	l := New(Options{Ring: newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1}, 16, time.Now)})
	root := t.TempDir()
	inbox := folderRef(t, root, "u@x", "INBOX")
	key, err := l.UnlockUser(inbox, []byte("pw"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	session := func(fk *FileKeys) *Layer {
		ref := inbox
		ref.Key, ref.FileKeys = key, fk
		v, err := l.For(ref)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	first := NewFileKeys()
	sealed := sealOpen(t, session(first), "mail")
	if _, err := openView(session(first), sealed); err != nil {
		t.Fatal(err)
	}
	hits := cacheCount("hit")
	if _, err := openView(session(first), sealed); err != nil || cacheCount("hit")-hits != 1 {
		t.Fatalf("the same session's second open: %v, hits %v", err, cacheCount("hit")-hits)
	}
	// The session let its key go; the next one has a store of its own.
	misses := cacheCount("miss")
	if _, err := openView(session(NewFileKeys()), sealed); err != nil || cacheCount("miss")-misses != 1 {
		t.Fatalf("a new session's first open: %v, misses %v", err, cacheCount("miss")-misses)
	}
	hits, misses = cacheCount("hit"), cacheCount("miss")
	if got, err := openView(session(nil), sealed); err != nil || got != "mail" {
		t.Fatalf("a ref with no store: %q %v", got, err)
	}
	if cacheCount("hit") != hits || cacheCount("miss") != misses {
		t.Fatal("a ref with no store went through a cache")
	}
}
