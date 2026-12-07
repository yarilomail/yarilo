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
	ring := newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "password"}, 16, time.Minute, time.Now)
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
	v2, err := l.For(ref2)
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
