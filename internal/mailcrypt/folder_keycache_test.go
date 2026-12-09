package mailcrypt

import (
	"bytes"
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

// storeLen is how many file keys the ring's process store holds.
func storeLen(r *Ring) int {
	r.fileKeys.mu.Lock()
	defer r.fileKeys.mu.Unlock()
	return len(r.fileKeys.entries)
}

// The store follows what opens the folder's keys, not user_key
// (reviewer, 2026-12-09). Under user_key: server a user whose key is still
// under a password opens it with the session's key: the file keys go to the
// session's store and none to the process's, so after the session ends
// neither holds them.
func TestAPasswordKeyUnderServerCachesInTheSessionAlone(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	root := t.TempDir()
	inbox := folderRef(t, root, "u@x", "INBOX")
	pw := New(Options{Ring: newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1}, 16, time.Now)})
	key, err := pw.UnlockUser(inbox, []byte("pw"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := pw.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	ring := newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}}, 16, time.Now)
	l := New(Options{Ring: ring})
	fk := NewFileKeys()
	ref := inbox
	ref.Key, ref.FileKeys = key, fk
	v, err := l.For(ref)
	if err != nil {
		t.Fatal(err)
	}
	sealed := sealOpen(t, v, "mail")
	for range 2 {
		if got, err := openView(v, sealed); err != nil || got != "mail" {
			t.Fatalf("open with the session's key: %q %v", got, err)
		}
	}
	fk.s.mu.Lock()
	inSession := len(fk.s.entries)
	fk.s.mu.Unlock()
	if inSession != 1 || storeLen(ring) != 0 {
		t.Fatalf("session store %d, process store %d; want 1 and 0", inSession, storeLen(ring))
	}
}

// Under user_key: password a user whose key is still under the server key,
// and a public folder, open their keys with no session key: their file keys
// go to the process's store, and a second open is a hit.
func TestUnderPasswordAServerKeyAndAPublicFolderCacheInTheProcess(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	o := RingOptions{KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1,
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}}
	for _, c := range []string{"a server key", "a public folder"} {
		t.Run(c, func(t *testing.T) {
			root := t.TempDir()
			ref := folderRef(t, root, "u@x", "INBOX")
			if c == "a public folder" {
				ref.User, ref.Public = "public", true
			} else {
				so := o
				so.UserKey = "server"
				if err := New(Options{Ring: newRingWith(so, 16, time.Now)}).EnsureUserKey(ref); err != nil {
					t.Fatal(err)
				}
			}
			ring := newRingWith(o, 16, time.Now)
			l := New(Options{Ring: ring})
			if err := l.EnsureFolderKey(ref); err != nil {
				t.Fatal(err)
			}
			v, err := l.For(ref)
			if err != nil {
				t.Fatal(err)
			}
			sealed := sealOpen(t, v, "mail")
			if _, err := openView(v, sealed); err != nil {
				t.Fatal(err)
			}
			hits := cacheCount("hit")
			if got, err := openView(v, sealed); err != nil || got != "mail" || cacheCount("hit")-hits != 1 {
				t.Fatalf("second open: %q %v, hits %v", got, err, cacheCount("hit")-hits)
			}
			if storeLen(ring) != 1 {
				t.Fatalf("process store holds %d, want 1", storeLen(ring))
			}
		})
	}
}

// A folder view built to read never parses the folder's public key, the
// cache cold: only a view that seals does, once for the key file's version
// (docs-internal#399).
func TestAReadingViewParsesNoRecipient(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	o := RingOptions{KeyType: keyfile.Hybrid, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}}
	root := t.TempDir()
	ref := folderRef(t, root, "u@x", "INBOX")
	l := New(Options{Ring: newRingWith(o, 16, time.Now)})
	if err := l.EnsureFolderKey(ref); err != nil {
		t.Fatal(err)
	}
	w, _ := l.For(ref)
	sealed := sealOpen(t, w, "mail")

	parsed := 0
	testRecipientParsed = func() { parsed++ }
	t.Cleanup(func() { testRecipientParsed = nil })
	cold := New(Options{Ring: newRingWith(o, 16, time.Now)})
	for range 3 {
		v, err := cold.For(ref)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := openView(v, sealed); err != nil || got != "mail" {
			t.Fatalf("open: %q %v", got, err)
		}
	}
	if parsed != 0 {
		t.Fatalf("reading views parsed the recipient %d times, want 0", parsed)
	}
	for range 3 {
		v, _ := cold.For(ref)
		sealOpen(t, v, "again")
	}
	if parsed != 1 {
		t.Fatalf("three sealing views parsed the recipient %d times, want 1", parsed)
	}
}

// After folder-key generate the next save seals to the new active key: the
// parsed recipient of the old one is not held past the key file's change.
func TestAfterGenerateTheNextSaveSealsToTheNewKey(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	ring := newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}}, 16, time.Now)
	l := New(Options{Ring: ring})
	root := t.TempDir()
	ref := folderRef(t, root, "u@x", "INBOX")
	if err := l.EnsureFolderKey(ref); err != nil {
		t.Fatal(err)
	}
	v, _ := l.For(ref)
	sealOpen(t, v, "before") // the old key's recipient parsed and kept
	if _, err := ring.GenerateFolderKey(ref); err != nil {
		t.Fatal(err)
	}
	f, _ := keyfile.ReadFolder(ref.Dir)
	active := f.ActiveKey()
	user, err := ring.userIdentityFor(ref, active.User)
	if err != nil {
		t.Fatal(err)
	}
	id, err := active.Identity(user)
	if err != nil {
		t.Fatal(err)
	}
	v2, _ := l.For(ref)
	after := sealOpen(t, v2, "after")
	if ok, err := SealedTo(benchBody{bytes.NewReader(after)}, id); err != nil || !ok {
		t.Fatalf("the save after generate is not sealed to the new active key: %v %v", ok, err)
	}
}
