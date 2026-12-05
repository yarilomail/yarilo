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

// Under user_key: password (MAILCRYPT §14.4):
//   - nothing is sealed for a user before the first login makes the key;
//   - the first login makes it, wrapped with its password;
//   - a session holds the key past the cache's minute, and an idle one still
//     opens a folder it never touched;
//   - a second login within the minute derives nothing;
//   - a wrong password is refused and counted, and changes nothing;
//   - with no session and the cache cold the key is locked.
func TestPasswordMode(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ring := newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "password"}, 16, time.Minute,
		func() time.Time { return now })
	l := New(Options{Ring: ring})
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	work := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "Work")}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	os.MkdirAll(work.Dir, 0o700)  //nolint:errcheck

	if err := l.EnsureFolderKey(inbox); !errors.Is(err, ErrNoUserKey) {
		t.Fatalf("a folder key for a user who never logged in: %v", err)
	}

	pw := []byte("the password")
	release, err := l.UnlockUser(inbox, pw, true)
	if err != nil {
		t.Fatalf("first login: %v", err)
	}
	u, _ := keyfile.ReadUser(root)
	if u == nil || u.Protection != "password" {
		t.Fatalf("the first login made %+v", u)
	}
	for _, ref := range []FolderRef{inbox, work} {
		if err := l.EnsureFolderKey(ref); err != nil {
			t.Fatal(err)
		}
	}
	vi, _ := l.For(inbox)
	sealed := sealOpen(t, vi, "mail")

	// The session holds the key past the cache's minute.
	now = now.Add(10 * time.Minute)
	vw, _ := l.For(work)
	if got, err := openView(vi, sealed); err != nil || got != "mail" {
		t.Fatalf("a held session after the cache expired: %q %v", got, err)
	}
	if _, err := openView(vw, sealOpen(t, vw, "w")); err != nil {
		t.Fatalf("a held session opening a folder it never touched: %v", err)
	}

	// Released and the cache cold: locked.
	release()
	vi2, _ := l.For(inbox)
	if _, err := openView(vi2, sealed); !errors.Is(err, ErrUserKeyLocked) {
		t.Fatalf("no session, cache cold: %v", err)
	}

	// A wrong password is refused, counted, and changes nothing.
	locked0 := testutil.ToFloat64(metricUserKeyLocked)
	if _, err := l.UnlockUser(inbox, []byte("wrong"), true); !errors.Is(err, keyfile.ErrWrongPassword) {
		t.Fatalf("a wrong password: %v", err)
	}
	if d := testutil.ToFloat64(metricUserKeyLocked) - locked0; d != 1 {
		t.Fatalf("%v locked logins counted, want 1", d)
	}

	// Two logins within the minute derive once.
	before := histCount(t)
	r1, err := l.UnlockUser(inbox, pw, true)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := l.UnlockUser(inbox, pw, true)
	if err != nil {
		t.Fatal(err)
	}
	if d := histCount(t) - before; d != 1 {
		t.Fatalf("%d derivations for two logins within the minute, want 1", d)
	}
	r1()
	vi3, _ := l.For(inbox) // drivers take a view per operation
	if got, err := openView(vi3, sealed); err != nil || got != "mail" {
		t.Fatalf("one session left holding: %q %v", got, err)
	}
	r2()
}

// No more derivations run at once than password_derivations allows: a login
// waits for a slot.
func TestPasswordDerivationsAreBounded(t *testing.T) {
	ring := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1})
	l := New(Options{Ring: ring})
	root := t.TempDir()
	ref := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	release, err := l.UnlockUser(ref, []byte("pw"), true)
	if err != nil {
		t.Fatal(err)
	}
	release()
	ring.users = newRingCache[ageIdentity](16, time.Minute, time.Now) // cold cache

	ring.derive <- struct{}{} // the one slot is taken
	done := make(chan error, 1)
	go func() { _, err := ring.Unlock(ref, []byte("pw"), false); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("a derivation ran past the bound: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	<-ring.derive
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func histCount(t *testing.T) uint64 {
	t.Helper()
	m := &dtoMetric{}
	if err := metricPasswordDerive.Write(m.m()); err != nil {
		t.Fatal(err)
	}
	return m.count()
}
