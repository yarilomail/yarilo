package mailcrypt

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

// A reset password (MAILCRYPT §14.12): the old password is gone, and
// user-key generate with the new one makes a new key without
// --rewrap-folders. The next save into a folder that already had a key makes
// a new active key, counted as new_user_key; mail delivered after it opens
// with the new password, mail sealed before stays locked, and the old key
// stays in the file.
func TestResetPasswordNewMailOpensOldStaysLocked(t *testing.T) {
	ring := newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "password"}, 16, time.Now)
	l := New(Options{Ring: ring})
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck

	key1, err := l.UnlockUser(inbox, []byte("old"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	ref1 := inbox
	ref1.Key = key1
	v1, _ := l.For(ref1)
	before := sealOpen(t, v1, "before")

	if _, err := ring.GenerateUserKey(inbox, []byte("new"), nil); err != nil {
		t.Fatal(err)
	}
	key2, err := l.UnlockUser(inbox, []byte("new"), false)
	if err != nil {
		t.Fatalf("the new password: %v", err)
	}
	ref2 := inbox
	ref2.Key = key2

	// A delivery has no session key: it decides by the user key file.
	if !l.NeedsFolderKey(inbox) {
		t.Fatal("a folder keyed to the old user key does not ask for a new key")
	}
	replaced0 := testutil.ToFloat64(metricKeysGenerated.WithLabelValues("folder", ReasonNewUserKey))
	if err := l.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	if err := l.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	if d := testutil.ToFloat64(metricKeysGenerated.WithLabelValues("folder", ReasonNewUserKey)) - replaced0; d != 1 {
		t.Fatalf("%v replacements counted for two calls, want 1", d)
	}
	if l.NeedsFolderKey(inbox) || l.NeedsFolderKey(ref2) {
		t.Fatal("still asks for a key after the replacement")
	}
	f, _ := keyfile.ReadFolder(inbox.Dir)
	if len(f.Keys) != 2 {
		t.Fatalf("%d keys in the file, want the old and the new", len(f.Keys))
	}

	deliver, _ := l.For(inbox)
	after := sealOpen(t, deliver, "after")
	// Read back in another process: a ring with empty caches.
	cold := New(Options{Ring: newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "password"}, 16, time.Now)})
	key2, err = cold.UnlockUser(inbox, []byte("new"), false)
	if err != nil {
		t.Fatal(err)
	}
	ref2.Key = key2
	v2, err := cold.For(ref2)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := openView(v2, after); err != nil || got != "after" {
		t.Fatalf("new mail with the new password: %q %v", got, err)
	}
	if _, err := openView(v2, before); !errors.Is(err, ErrUserKeyLocked) {
		t.Fatalf("old mail with the new password: %v, want the locked answer", err)
	}
}

// mailbox_crypt_key_unwrap_total counts unwraps past the caches by result: a
// reset password's old folder key is old_user_key, a wrong password
// wrong_password, a cached key nothing (§14.11).
func TestKeyUnwrapsAreCountedByResult(t *testing.T) {
	ring := newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "password"}, 16, time.Now)
	l := New(Options{Ring: ring})
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	key1, _ := l.UnlockUser(inbox, []byte("pw"), true)
	if err := l.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	c := func(kind, result string) float64 {
		return testutil.ToFloat64(metricKeyUnwrap.WithLabelValues(kind, result))
	}
	ok0, wrong0, old0 := c("folder", "ok"), c("user", "wrong_password"), c("folder", "old_user_key")
	ref := inbox
	ref.Key = key1
	for range 3 {
		if _, err := l.For(ref); err != nil {
			t.Fatal(err)
		}
	}
	if d := c("folder", "ok") - ok0; d != 1 {
		t.Fatalf("%v folder unwraps for three views, want 1 (the rest cached)", d)
	}
	if _, err := l.UnlockUser(inbox, []byte("wrong"), false); err == nil {
		t.Fatal("a wrong password opened the key")
	}
	if d := c("user", "wrong_password") - wrong0; d != 1 {
		t.Fatalf("%v wrong passwords counted, want 1", d)
	}
	if _, err := ring.GenerateUserKey(inbox, []byte("new"), nil); err != nil {
		t.Fatal(err)
	}
	key2, _ := l.UnlockUser(inbox, []byte("new"), false)
	if err := l.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	ref.Key = key2
	if _, err := l.For(ref); err != nil {
		t.Fatal(err)
	}
	if d := c("folder", "old_user_key") - old0; d != 1 {
		t.Fatalf("%v old folder keys counted, want 1", d)
	}
}
