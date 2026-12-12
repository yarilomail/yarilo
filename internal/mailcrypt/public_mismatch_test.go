package mailcrypt

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

// noMaterial fails when err's text carries key material.
func noMaterial(t *testing.T, err error) {
	t.Helper()
	if s := err.Error(); strings.Contains(s, "AGE-SECRET-KEY") || strings.Contains(s, "age1") {
		t.Fatalf("the error carries key material: %s", s)
	}
}

// A user key whose private half, opened at login with the password, does not
// match the public half on file is refused, the user named and nothing of the
// key in the text, and counted as public_mismatch.
func TestLoginRefusesAUserKeyWithAnotherPublicHalf(t *testing.T) {
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX"), Folder: "INBOX"}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	o := RingOptions{KeyType: keyfile.X25519, UserKey: "password"}
	if _, err := New(Options{Ring: newRingWith(o, 16, time.Now)}).UnlockUser(inbox, []byte("pw"), true); err != nil {
		t.Fatal(err)
	}
	u, _ := keyfile.ReadUser(root)
	other, _ := age.GenerateX25519Identity()
	u.Keys[0].Public, u.Active = other.Recipient().String(), other.Recipient().String()
	if err := keyfile.WriteUser(root, u); err != nil {
		t.Fatal(err)
	}
	before := testutil.ToFloat64(metricKeyUnwrap.WithLabelValues("user", "public_mismatch"))
	_, err := New(Options{Ring: newRingWith(o, 16, time.Now)}).UnlockUser(inbox, []byte("pw"), false)
	if !errors.Is(err, keyfile.ErrPublicMismatch) || !strings.Contains(err.Error(), "u@x") {
		t.Fatalf("login with a mismatched user key: %v", err)
	}
	noMaterial(t, err)
	if got := testutil.ToFloat64(metricKeyUnwrap.WithLabelValues("user", "public_mismatch")) - before; got != 1 {
		t.Fatalf("public_mismatch counted %v times", got)
	}
}

// A folder key whose public half on file is not its private half's: the
// folder's view, which every save takes, refuses with the user and folder
// named, so no mail is sealed to a key nobody holds; counted.
func TestAFolderKeyWithAnotherPublicHalfSealsNothing(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	o := RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}}
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX"), Folder: "INBOX"}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	if err := New(Options{Ring: newRingWith(o, 16, time.Now)}).EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	f, _ := keyfile.ReadFolder(inbox.Dir)
	other, _ := age.GenerateX25519Identity()
	f.Keys[0].Public = other.Recipient().String()
	if err := keyfile.WriteFolder(inbox.Dir, f); err != nil {
		t.Fatal(err)
	}
	before := testutil.ToFloat64(metricKeyUnwrap.WithLabelValues("folder", "public_mismatch"))
	v, err := New(Options{Ring: newRingWith(o, 16, time.Now)}).For(inbox)
	if v != nil || !errors.Is(err, keyfile.ErrPublicMismatch) || !strings.Contains(err.Error(), `"INBOX"`) || !strings.Contains(err.Error(), "u@x") {
		t.Fatalf("a save's view of a mismatched folder key: %v %v", v, err)
	}
	noMaterial(t, err)
	if got := testutil.ToFloat64(metricKeyUnwrap.WithLabelValues("folder", "public_mismatch")) - before; got != 1 {
		t.Fatalf("public_mismatch counted %v times", got)
	}
}

// A key whose new pair does not match is never written: neither the user's
// key nor a folder key reaches a file.
func TestANewKeyIsCheckedBeforeItIsWritten(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	other, _ := age.GenerateX25519Identity()
	o := RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}}
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX"), Folder: "INBOX"}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	keyfile.TestNewPublic = func(string) string { return other.Recipient().String() }
	t.Cleanup(func() { keyfile.TestNewPublic = nil })
	l := New(Options{Ring: newRingWith(o, 16, time.Now)})
	if err := l.EnsureFolderKey(inbox); !errors.Is(err, keyfile.ErrPublicMismatch) {
		t.Fatalf("a new user key with another public half: %v", err)
	}
	if u, _ := keyfile.ReadUser(root); u != nil {
		t.Fatalf("a mismatched user key was written: %+v", u)
	}
	keyfile.TestNewPublic = nil
	if err := l.EnsureUserKey(inbox); err != nil {
		t.Fatal(err)
	}
	keyfile.TestNewPublic = func(string) string { return other.Recipient().String() }
	if err := l.EnsureFolderKey(inbox); !errors.Is(err, keyfile.ErrPublicMismatch) {
		t.Fatalf("a new folder key with another public half: %v", err)
	}
	if f, _ := keyfile.ReadFolder(inbox.Dir); f != nil {
		t.Fatalf("a mismatched folder key was written: %+v", f)
	}
}

// With the key lock, a folder key whose public half on file is another whole
// key's is rewritten from its private half under the lock, and the save goes
// on: the folder's view seals so that the owner reads.
func TestAFolderKeyWithAnotherPublicHalfIsRewritten(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	locked := 0
	o := RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server},
		KeyLock: func(owner string, fn func() error) error { locked++; return fn() }}
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX"), Folder: "INBOX"}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	if err := New(Options{Ring: newRingWith(o, 16, time.Now)}).EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	f, _ := keyfile.ReadFolder(inbox.Dir)
	good := f.Keys[0].Public
	other, _ := age.GenerateX25519Identity()
	f.Keys[0].Public = other.Recipient().String()
	if err := keyfile.WriteFolder(inbox.Dir, f); err != nil {
		t.Fatal(err)
	}
	before := testutil.ToFloat64(metricKeyUnwrap.WithLabelValues("folder", "public_mismatch"))
	l := New(Options{Ring: newRingWith(o, 16, time.Now)})
	v, err := l.For(inbox)
	if err != nil {
		t.Fatalf("the view after a rewritable mismatch: %v", err)
	}
	if f, _ := keyfile.ReadFolder(inbox.Dir); f.Keys[0].Public != good || locked != 1 {
		t.Fatalf("the file after the repair: %s (want %s), lock taken %d times", f.Keys[0].Public, good, locked)
	}
	if got := testutil.ToFloat64(metricKeyUnwrap.WithLabelValues("folder", "public_mismatch")) - before; got != 1 {
		t.Fatalf("public_mismatch counted %v times", got)
	}
	// A fresh process seals with the view and reads back what it sealed.
	v2, err := New(Options{Ring: newRingWith(o, 16, time.Now)}).For(inbox)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := openView(v2, sealOpen(t, v2, "after the repair")); err != nil || got != "after the repair" {
		t.Fatalf("seal and open after the repair: %q %v", got, err)
	}
	_ = v
}

// Under user_key: server a user key file whose public half is another whole
// key's: reading a folder opens the active user key first, rewrites the file
// from it, and the folder key, which names the true public half, opens.
func TestAServerUserKeyWithAnotherPublicHalfIsRewritten(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	o := RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server},
		KeyLock: func(_ string, fn func() error) error { return fn() }}
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX"), Folder: "INBOX"}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	l := New(Options{Ring: newRingWith(o, 16, time.Now)})
	if err := l.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	v, _ := l.For(inbox)
	sealed := sealOpen(t, v, "before")
	u, _ := keyfile.ReadUser(root)
	good := u.Active
	other, _ := age.GenerateX25519Identity()
	u.Keys[0].Public, u.Active = other.Recipient().String(), other.Recipient().String()
	if err := keyfile.WriteUser(root, u); err != nil {
		t.Fatal(err)
	}
	v2, err := New(Options{Ring: newRingWith(o, 16, time.Now)}).For(inbox)
	if err != nil {
		t.Fatalf("the view with a foreign user public half on file: %v", err)
	}
	if got, err := openView(v2, sealed); err != nil || got != "before" {
		t.Fatalf("mail sealed before: %q %v", got, err)
	}
	if u, _ := keyfile.ReadUser(root); u.Active != good || u.Keys[0].Public != good {
		t.Fatalf("the file after: %s / %s, want %s", u.Active, u.Keys[0].Public, good)
	}
}

// A reader's copy that is not of the folder key: when this process opens the
// owner's key, the copy is made again from the folder key and the reader
// reads; the file then holds a copy that opens to the folder key.
func TestAReadersMismatchedCopyIsMadeAgain(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	lock := func(_ string, fn func() error) error { return fn() }
	so := RingOptions{KeyType: keyfile.X25519, UserKey: "server", KeyLock: lock,
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}}
	po := so
	po.UserKey, po.PasswordDerivations = "password", 1
	root := t.TempDir()
	bob := FolderRef{User: "bob@x", Root: filepath.Join(root, "bob"), Dir: filepath.Join(root, "bob", "INBOX"), Folder: "INBOX"}
	alice := FolderRef{User: "alice@x", Root: filepath.Join(root, "alice"), Dir: filepath.Join(root, "alice", "INBOX"), Folder: "INBOX"}
	for _, ref := range []FolderRef{bob, alice} {
		os.MkdirAll(ref.Dir, 0o700) //nolint:errcheck
	}
	bobKey, err := New(Options{Ring: newRingWith(po, 16, time.Now)}).UnlockUser(bob, []byte("bpw"), true)
	if err != nil {
		t.Fatal(err)
	}
	rs := newRingWith(so, 16, time.Now)
	if err := rs.EnsureFolderKey(alice); err != nil {
		t.Fatal(err)
	}
	if err := rs.SyncShares(alice, []Grantee{{ID: bob.User, Root: bob.Root}}, nil); err != nil {
		t.Fatal(err)
	}
	owner, _ := New(Options{Ring: rs}).For(alice)
	sealed := sealOpen(t, owner, "for bob")

	f, _ := keyfile.ReadFolder(alice.Dir)
	if len(f.Shares) != 1 {
		t.Fatalf("bob's copies: %+v", f.Shares)
	}
	stranger, _ := age.GenerateX25519Identity()
	f.Shares[0].Private, _ = keyfile.WrapIdentity(stranger, recipientOf(bobKey))
	if err := keyfile.WriteFolder(alice.Dir, f); err != nil {
		t.Fatal(err)
	}

	ref := alice
	ref.Accessor = &Accessor{User: bob.User, Root: bob.Root, Key: func() age.Identity { return bobKey }}
	v, err := New(Options{Ring: newRingWith(po, 16, time.Now)}).For(ref)
	if err != nil {
		t.Fatalf("bob's view with a mismatched copy: %v", err)
	}
	if got, err := openView(v, sealed); err != nil || got != "for bob" {
		t.Fatalf("bob reads: %q %v", got, err)
	}
	f, _ = keyfile.ReadFolder(alice.Dir)
	if _, err := f.UnwrapShare(f.Shares[0], bobKey); err != nil {
		t.Fatalf("bob's copy after: %v", err)
	}
}
