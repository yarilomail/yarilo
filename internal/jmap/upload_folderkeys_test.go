package jmap

import (
	"bytes"
	"context"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type memKeyStore struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *memKeyStore) Get(u string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[u]
	return v, ok, nil
}

func (s *memKeyStore) Set(u, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[u] = id
	return nil
}

func (s *memKeyStore) Delete(u string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, u)
	return nil
}

// Under folder keys an upload is sealed to the user's key, made at the first
// upload; importing it into a folder re-wraps the header to the folder's key,
// so the message opens with that key alone and carries no stanza for the
// user's. Under none the user key is in the store, never on the mail volume
// (MAILCRYPT §14.5).
func TestAnUploadImportedIntoAFolderIsWrappedToTheFolderKey(t *testing.T) {
	for _, mode := range []string{"server", "none"} {
		t.Run(mode, func(t *testing.T) {
			server, _ := age.GenerateX25519Identity()
			store := &memKeyStore{m: map[string]string{}}
			layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
				KeyType: keyfile.X25519, UserKey: mode, Store: store,
				ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})
			home := t.TempDir()
			info := &mailbox.UserInfo{Username: testUser, Home: home, Separator: "/"}
			locker := &testLocker{}
			s := New(Options{
				Trust:     ResolveTrust(false, true, []*net.IPNet{mustCIDR(t, "192.0.2.0/24")}),
				Limits:    testLimits(),
				UploadTTL: time.Hour,
				Storage: &Storage{
					Mailbox:     maildir.New(maildir.WithCrypt(layer)),
					Index:       file.New(file.WithLocker(locker)),
					ResolveUser: func(string) (*mailbox.UserInfo, error) { return info, nil },
					Locker:      locker,
					Crypt:       layer,
				},
			})
			h := openHandleForTest(t, s)

			st, err := h.uploads(locker, time.Hour, layer)
			if err != nil {
				t.Fatal(err)
			}
			raw := "Subject: imported\r\nMessage-ID: <imp@x>\r\n\r\nthe body\r\n"
			up, err := st.put(context.Background(), strings.NewReader(raw), 1<<20)
			if err != nil {
				t.Fatalf("upload: %v", err)
			}
			_, userFileErr := os.Stat(filepath.Join(storeRootOf(h.mbox), keyfile.UserFile))
			if mode == "none" && (userFileErr == nil || len(store.m) != 1) {
				t.Fatal("under none the user key is not in the store alone")
			}
			if mode == "server" && userFileErr != nil {
				t.Fatal("under server the first upload made no user key file")
			}

			inbox, err := h.mbox.Folder("INBOX", 0)
			if err != nil {
				t.Fatal(err)
			}
			created, setErr := s.importOne(context.Background(), h, importEmail{
				BlobID: up.String(), MailboxIDs: map[string]bool{mailbox.FormatObjectID(inbox.GUID): true}})
			if setErr != nil {
				t.Fatalf("import: %+v", setErr)
			}
			if created["id"] == "" {
				t.Fatal("no message made")
			}

			sealed := onlyStoredMessage(t, home)
			hdr, err := age.ExtractHeader(bytes.NewReader(sealed))
			if err != nil {
				t.Fatalf("the stored message is not age: %v", err)
			}
			if n := strings.Count(string(hdr), "\n-> "); n != 1 {
				t.Fatalf("the message header has %d stanzas, want the folder key's alone", n)
			}
			folderID, userID := folderAndUserKeys(t, h, server, store, mode)
			if _, err := age.Decrypt(bytes.NewReader(sealed), folderID); err != nil {
				t.Fatalf("the folder key does not open the message: %v", err)
			}
			if _, err := age.Decrypt(bytes.NewReader(sealed), userID); err == nil {
				t.Fatal("the user's key opens the message: it was left wrapped to it")
			}
			// Re-wrapped, not encrypted again: the payload is the upload's.
			blob, err := os.ReadFile(filepath.Join(st.dir, up.String()+sealedSuffix))
			if err != nil {
				t.Fatal(err)
			}
			blobHdr, _ := age.ExtractHeader(bytes.NewReader(blob))
			if !bytes.Equal(blob[len(blobHdr):], sealed[len(hdr):]) {
				t.Fatal("the message's payload is not the upload's: it was encrypted again, not re-wrapped")
			}
		})
	}
}

// onlyStoredMessage is the one message file of the maildir under home.
func onlyStoredMessage(t *testing.T, home string) []byte {
	t.Helper()
	var found []string
	_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (filepath.Base(filepath.Dir(p)) == "new" || filepath.Base(filepath.Dir(p)) == "cur") &&
			!strings.Contains(p, "jmap-blobs") {
			found = append(found, p)
		}
		return nil
	})
	if len(found) != 1 {
		t.Fatalf("message files %v, want one", found)
	}
	b, err := os.ReadFile(found[0])
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// folderAndUserKeys unwraps INBOX's key and the user's key from where they are
// kept.
func folderAndUserKeys(t *testing.T, h *userHandle, server *age.X25519Identity, store *memKeyStore, mode string) (age.Identity, age.Identity) {
	t.Helper()
	var user age.Identity
	if mode == "none" {
		u, err := keyfile.ParseUser(store.m[testUser])
		if err != nil {
			t.Fatal(err)
		}
		if user, err = u.ActiveKey().IdentityNone(); err != nil {
			t.Fatal(err)
		}
	} else {
		u, err := keyfile.ReadUser(storeRootOf(h.mbox))
		if err != nil || u == nil {
			t.Fatalf("user key file: %v", err)
		}
		if user, err = u.ActiveKey().Identity([]age.Identity{server}); err != nil {
			t.Fatal(err)
		}
	}
	dir := h.mbox.(interface{ CryptFolderDir(string) string }).CryptFolderDir("INBOX")
	f, err := keyfile.ReadFolder(dir)
	if err != nil || f.ActiveKey() == nil {
		t.Fatalf("INBOX key file: %+v %v", f, err)
	}
	folder, err := f.ActiveKey().Identity(user)
	if err != nil {
		t.Fatal(err)
	}
	return folder, user
}

// Two first uploads at once make one user key: had the second overwritten the
// first, the blob sealed to the first would no longer open.
func TestTwoFirstUploadsMakeOneUserKey(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})
	home := t.TempDir()
	info := &mailbox.UserInfo{Username: testUser, Home: home, Separator: "/"}
	// A real lock service: the test locker grants every lock, and the point
	// is two first uploads excluding each other.
	locker := lockstest.Server(t)()
	s := New(Options{
		Trust:     ResolveTrust(false, true, []*net.IPNet{mustCIDR(t, "192.0.2.0/24")}),
		Limits:    testLimits(),
		UploadTTL: time.Hour,
		Storage: &Storage{
			Mailbox: maildir.New(maildir.WithCrypt(layer)),
			Index:   file.New(file.WithLocker(locker)),
			// A copy each time, as a real lookup gives every session its own.
			ResolveUser: func(string) (*mailbox.UserInfo, error) { c := *info; return &c, nil },
			Locker:      locker,
			Crypt:       layer,
		},
	})
	for round := 0; round < 10; round++ {
		root := storeRootOf(openHandleForTest(t, s).mbox)
		_ = os.Remove(filepath.Join(root, keyfile.UserFile))
		var wg sync.WaitGroup
		ids := make([]uploadID, 2)
		sts := make([]*uploadStore, 2)
		for i := range ids {
			h := openHandleForTest(t, s)
			st, err := h.uploads(locker, time.Hour, layer)
			if err != nil {
				t.Fatal(err)
			}
			sts[i] = st
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				// Each round its own blobs: the round before's were sealed to a
				// user key this round removed.
				body := strings.Repeat("x", 100+i+10*round) + "\r\n"
				up, err := st.put(context.Background(), strings.NewReader(body), 1<<20)
				if err != nil {
					t.Errorf("upload %d: %v", i, err)
				}
				ids[i] = up
			}(i)
		}
		wg.Wait()
		for i, up := range ids {
			st, err := openHandleForTest(t, s).uploads(locker, time.Hour, layer)
			if err != nil {
				t.Fatal(err)
			}
			rc, err := st.open(context.Background(), up)
			if err != nil {
				t.Fatalf("round %d: upload %d no longer opens: %v", round, i, err)
			}
			rc.Close() //nolint:errcheck
		}
	}
}
