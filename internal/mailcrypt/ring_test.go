package mailcrypt

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"filippo.io/age"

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
// (§14.1–§14.3). Both user key protections.
func TestFolderViews(t *testing.T) {
	for _, mode := range []string{"server", "none"} {
		t.Run(mode, func(t *testing.T) {
			server, _ := age.GenerateX25519Identity()
			global, _ := age.GenerateX25519Identity()
			store := &memStore{m: map[string]string{}}
			ring := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: mode,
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
			for _, ref := range []FolderRef{inbox, work, inbox} { // the second inbox call makes nothing
				if err := base.EnsureFolderKey(ref); err != nil {
					t.Fatal(err)
				}
			}
			f, _ := keyfile.ReadFolder(inbox.Dir)
			if f == nil || len(f.Keys) != 1 {
				t.Fatalf("inbox keys %+v, want one", f)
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
			ring2 := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: mode,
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
