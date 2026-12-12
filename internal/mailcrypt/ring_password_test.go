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
//   - the key opens only through the FolderRef of the session that unlocked
//     it, at any age: one without it is locked, while the other reads and
//     after it ended;
//   - a second login with the same password within the minute derives
//     nothing; one with another password derives, and a wrong one is
//     refused and counted.
func TestPasswordMode(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	ring := newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "password"}, 16,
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
	key, err := l.UnlockUser(inbox, pw, true)
	if err != nil || key == nil {
		t.Fatalf("first login: %v", err)
	}
	u, _ := keyfile.ReadUser(root)
	if u.ActiveKey() == nil || u.ActiveKey().Protection != "password" {
		t.Fatalf("the first login made %+v", u)
	}
	for _, ref := range []FolderRef{inbox, work} {
		if err := l.EnsureFolderKey(ref); err != nil {
			t.Fatal(err)
		}
	}
	with := func(ref FolderRef) FolderRef { ref.Key = key; return ref }
	vi, _ := l.For(with(inbox))
	sealed := sealOpen(t, vi, "mail")

	// The session's own refs open, past any cache's age, a folder it never touched too.
	now = now.Add(10 * time.Minute)
	if got, err := openView(vi, sealed); err != nil || got != "mail" {
		t.Fatalf("the session's own view: %q %v", got, err)
	}
	vw, _ := l.For(with(work))
	if _, err := openView(vw, sealOpen(t, vw, "w")); err != nil {
		t.Fatalf("the session opening a folder it never touched: %v", err)
	}

	// Another session of the same user in this process brought no password:
	// locked, while the first one reads, and after.
	bare, _ := l.For(inbox)
	if _, err := openView(bare, sealed); !errors.Is(err, ErrUserKeyLocked) {
		t.Fatalf("a session without the password, the other one live: %v", err)
	}

	// A wrong password is refused, counted, and changes nothing.
	locked0 := testutil.ToFloat64(metricUserKeyLocked)
	if _, err := l.UnlockUser(inbox, []byte("wrong"), true); !errors.Is(err, keyfile.ErrWrongPassword) {
		t.Fatalf("a wrong password: %v", err)
	}
	if d := testutil.ToFloat64(metricUserKeyLocked) - locked0; d != 1 {
		t.Fatalf("%v locked logins counted, want 1", d)
	}

	// The same password within the minute derives once; another one derives.
	now = now.Add(time.Hour)
	before := histCount(t)
	for i := 0; i < 2; i++ {
		if _, err := l.UnlockUser(inbox, pw, false); err != nil {
			t.Fatal(err)
		}
	}
	if d := histCount(t) - before; d != 1 {
		t.Fatalf("%d derivations for two logins with one password within the minute, want 1", d)
	}
	if _, err := l.UnlockUser(inbox, []byte("not it"), false); !errors.Is(err, keyfile.ErrWrongPassword) {
		t.Fatalf("a login with another password within the minute got the key from the cache: %v", err)
	}
}

// No more derivations run at once than password_derivations allows: a login
// waits for a slot.
func TestPasswordDerivationsAreBounded(t *testing.T) {
	ring := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1})
	l := New(Options{Ring: ring})
	root := t.TempDir()
	ref := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	if _, err := l.UnlockUser(ref, []byte("pw"), true); err != nil {
		t.Fatal(err)
	}
	ring.unlocked = newRingCache[unlockedKey](16, time.Minute, time.Now) // cold cache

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
