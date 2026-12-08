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
