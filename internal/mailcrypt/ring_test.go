package mailcrypt

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

type memStore struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *memStore) Get(user string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[user]
	return v, ok, nil
}

func (s *memStore) Set(user, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[user] = id
	return nil
}

func (s *memStore) Delete(user string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, user)
	return nil
}

func sealOpen(t *testing.T, l *Layer, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := l.Seal(&buf, strings.NewReader(body)); err != nil {
		t.Fatalf("seal: %v", err)
	}
	return buf.Bytes()
}

func openView(l *Layer, sealed []byte) (string, error) {
	o, err := l.Open(bytes.NewReader(sealed), nil)
	if err != nil {
		return "", err
	}
	defer o.Close()
	b, err := io.ReadAll(o)
	return string(b), err
}

// Under folder keys each folder seals to its own key and opens its own mail;
// another folder's view does not open it; mail sealed to the global key before
// the move still opens; a folder without a key refuses to seal rather than
// write plaintext; the key and the user key are on disk before the first seal
// (§14.1–§14.3). Both user key protections, both key types.
func TestFolderViews(t *testing.T) {
	for _, c := range []struct{ mode, keyType string }{
		{"server", keyfile.Hybrid}, {"none", keyfile.Hybrid}, {"server", keyfile.X25519}, {"none", keyfile.X25519},
	} {
		mode := c.mode
		t.Run(mode+"/"+c.keyType, func(t *testing.T) {
			server, _ := age.GenerateX25519Identity()
			global, _ := age.GenerateX25519Identity()
			store := &memStore{m: map[string]string{}}
			ring := NewRing(RingOptions{KeyType: c.keyType, UserKey: mode,
				ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}, Store: store})
			base := New(Options{Identities: []age.Identity{global}, Ring: ring})

			root := t.TempDir()
			inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
			work := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "Work")}
			for _, d := range []string{inbox.Dir, work.Dir} {
				os.MkdirAll(d, 0o700)
			}

			v, err := base.For(inbox)
			if err != nil {
				t.Fatal(err)
			}
			if err := v.Seal(io.Discard, strings.NewReader("x")); !errors.Is(err, ErrNoFolderKey) {
				t.Fatalf("a keyless folder sealed: %v", err)
			}
			folders0 := testutil.ToFloat64(metricKeysGenerated.WithLabelValues("folder", ReasonFirst))
			users0 := testutil.ToFloat64(metricKeysGenerated.WithLabelValues("user", ReasonFirst))
			for _, ref := range []FolderRef{inbox, work, inbox} { // the second inbox call makes nothing
				if err := base.EnsureFolderKey(ref); err != nil {
					t.Fatal(err)
				}
			}
			if d := testutil.ToFloat64(metricKeysGenerated.WithLabelValues("folder", ReasonFirst)) - folders0; d != 2 {
				t.Fatalf("%v folder keys counted, want 2", d)
			}
			if d := testutil.ToFloat64(metricKeysGenerated.WithLabelValues("user", ReasonFirst)) - users0; d != 1 {
				t.Fatalf("%v user keys counted, want 1", d)
			}
			f, _ := keyfile.ReadFolder(inbox.Dir)
			if f == nil || len(f.Keys) != 1 {
				t.Fatalf("inbox keys %+v, want one", f)
			}
			if pq := strings.HasPrefix(f.Keys[0].Public, "age1pq1"); pq != (c.keyType == keyfile.Hybrid) {
				t.Fatalf("a %s ring made folder key %s", c.keyType, f.Keys[0].Public)
			}
			_, userFileErr := os.Stat(filepath.Join(root, keyfile.UserFile))
			switch mode {
			case "server":
				if userFileErr != nil {
					t.Fatal("no user key file under server")
				}
			case "none":
				if userFileErr == nil {
					t.Fatal("a user key file on the mail volume under none")
				}
				if len(store.m) != 1 {
					t.Fatal("the user key is not in the store under none")
				}
			}

			vi, _ := base.For(inbox)
			vw, _ := base.For(work)
			sealed := sealOpen(t, vi, "hello")
			if got, err := openView(vi, sealed); err != nil || got != "hello" {
				t.Fatalf("the folder does not open its own mail: %q %v", got, err)
			}
			if _, err := openView(vw, sealed); err == nil {
				t.Fatal("another folder's view opened the mail")
			}

			old := sealOpen(t, New(Options{Recipients: []age.Recipient{global.Recipient()}}), "before")
			if got, err := openView(vi, old); err != nil || got != "before" {
				t.Fatalf("mail sealed to the global key does not open under folder keys: %q %v", got, err)
			}

			// A fresh ring, as after a restart, reads the same keys from disk
			// and the store.
			ring2 := NewRing(RingOptions{KeyType: c.keyType, UserKey: mode,
				ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}, Store: store})
			v2, _ := New(Options{Ring: ring2}).For(inbox)
			if got, err := openView(v2, sealed); err != nil || got != "hello" {
				t.Fatalf("after a restart the mail does not open: %q %v", got, err)
			}
		})
	}
}

// Under global keys a folder's view is the layer itself, as before step 4.
func TestGlobalKeysViewIsTheLayer(t *testing.T) {
	l := New(Options{})
	v, err := l.For(FolderRef{User: "u", Root: t.TempDir(), Dir: t.TempDir()})
	if err != nil || v != l {
		t.Fatalf("view %p, layer %p, err %v", v, l, err)
	}
	if err := l.EnsureFolderKey(FolderRef{Dir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
}

// Under folder keys the layer itself never seals: a caller that skipped the
// folder's view is refused rather than written plaintext.
func TestTheBaseLayerRefusesUnderFolderKeys(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	l := New(Options{Ring: NewRing(RingOptions{UserKey: "server", ServerRecipient: server.Recipient(),
		ServerIdentities: []age.Identity{server}})}).ForDriver("maildir")
	if err := l.Seal(io.Discard, strings.NewReader("x")); !errors.Is(err, ErrNoFolderKey) {
		t.Fatalf("seal on the layer itself: %v", err)
	}
	if err := l.Encrypt(io.Discard, strings.NewReader("x")); !errors.Is(err, ErrNoFolderKey) {
		t.Fatalf("encrypt on the layer itself: %v", err)
	}
	ref := FolderRef{User: "u", Root: t.TempDir()}
	if v, _ := l.ForUser(ref); v.Encrypt(io.Discard, strings.NewReader("x")) == nil {
		t.Fatal("an upload sealed before the user had a key")
	}
	if err := l.EnsureUserKey(ref); err != nil {
		t.Fatal(err)
	}
	v, err := l.ForUser(ref)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := v.Encrypt(&buf, strings.NewReader("upload")); err != nil {
		t.Fatal(err)
	}
	if got, err := openView(v, buf.Bytes()); err != nil || got != "upload" {
		t.Fatalf("the upload does not open with the user's key: %q %v", got, err)
	}
}

// The ring lets go of what it unwrapped: an entry is gone ringCacheTTL after
// it was put, and neither map holds more than its bound, however many users
// and folders pass through (§14.10).
func TestTheRingLetsGo(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	now := time.Unix(1_800_000_000, 0)
	const limit = 3
	ring := newRingWith(RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}},
		limit, func() time.Time { return now })
	l := New(Options{Ring: ring})

	open := func(user string) FolderRef {
		t.Helper()
		root := t.TempDir()
		ref := FolderRef{User: user, Root: root, Dir: filepath.Join(root, "INBOX")}
		if err := l.EnsureFolderKey(ref); err != nil {
			t.Fatal(err)
		}
		v, err := l.For(ref)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := openView(v, sealOpen(t, v, "m")); err != nil || got != "m" {
			t.Fatalf("%s: %q %v", user, got, err)
		}
		return ref
	}
	first := open("u0@x")
	for i := 1; i < 10; i++ {
		open(fmt.Sprintf("u%d@x", i))
		if ring.users.len() > limit || ring.folders.len() > limit {
			t.Fatalf("after %d users the ring holds %d user keys and %d folders, bound %d",
				i+1, ring.users.len(), ring.folders.len(), limit)
		}
	}
	if _, ok := ring.users.get(first.Root + "\x00"); ok {
		t.Fatal("the first user's key is still held past the bound")
	}

	last := open("late@x")
	now = now.Add(time.Minute)
	if _, ok := ring.users.get(last.Root + "\x00"); ok {
		t.Fatal("a user key is held a minute after it was unwrapped")
	}
	if _, ok := ring.folders.get(last.Dir); ok {
		t.Fatal("a folder's keys are held a minute after they were unwrapped")
	}
	open("next@x")
	if n := ring.users.len(); n != 1 {
		t.Fatalf("%d user keys held after the others expired, want the one just put", n)
	}
}
