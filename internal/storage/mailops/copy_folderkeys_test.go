package mailops

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/idxrebuild"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type keyedDriver struct {
	name string
	make func(*mailcrypt.Layer) mailbox.MailboxBackend
}

var keyedDrivers = []keyedDriver{
	{"maildir", func(l *mailcrypt.Layer) mailbox.MailboxBackend { return maildir.New(maildir.WithCrypt(l)) }},
	{"sdbox", func(l *mailcrypt.Layer) mailbox.MailboxBackend { return dboxv2.New(dboxv2.WithCrypt(l)) }},
	{"mdbox", func(l *mailcrypt.Layer) mailbox.MailboxBackend { return mdbox.New(mdbox.WithCrypt(l)) }},
}

// keyedRig is one driver under folder keys with a real lock service.
type keyedRig struct {
	server *age.X25519Identity
	layer  *mailcrypt.Layer
	dial   func() locks.Locker
	drv    keyedDriver
}

func newKeyedRig(t *testing.T, d keyedDriver) *keyedRig {
	server, _ := age.GenerateX25519Identity()
	return &keyedRig{server: server, dial: lockstest.Server(t), drv: d,
		layer: mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
			KeyType: keyfile.X25519, UserKey: "server",
			ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})}
}

func (r *keyedRig) open(t *testing.T, user string) (mailbox.Box, *Ops) {
	t.Helper()
	info := &mailbox.UserInfo{Username: user, Home: t.TempDir(), Driver: r.drv.name, SessionID: "s-" + user,
		QuotaRules: []string{"*:storage=1G"}}
	store := mailbox.Validating(r.drv.make(r.layer), mailbox.NameRules{}).OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	box := mailboxbase.Open(store, file.New().OpenUser(info))
	return box, New(Config{Protocol: "test", Locker: r.dial()}, box, info)
}

// folderKey unwraps folder's active key through the user's key.
func (r *keyedRig) folderKey(t *testing.T, box mailbox.Box, folder string) age.Identity {
	t.Helper()
	u, err := keyfile.ReadUser(box.(interface{ StoreRoot() string }).StoreRoot())
	if err != nil || u == nil {
		t.Fatalf("user key: %v", err)
	}
	uid, err := u.ActiveKey().Identity([]age.Identity{r.server})
	if err != nil {
		t.Fatal(err)
	}
	f, err := keyfile.ReadFolder(cryptDir(t, box, folder))
	if err != nil || f.ActiveKey() == nil {
		t.Fatalf("%s keys: %v", folder, err)
	}
	id, err := f.ActiveKey().Identity(uid)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func stored(t *testing.T, box mailbox.Box, folder string, m *mailbox.MessageMeta) []byte {
	t.Helper()
	raw, err := mailbox.Driver(box.Store()).(sealedViews).SealedRecord(folder, m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func readBack(t *testing.T, box mailbox.Box, folder string, m *mailbox.MessageMeta) string {
	t.Helper()
	rc, err := box.(*mailboxbase.Box).OpenMessage(folder, m)
	if err != nil {
		t.Fatalf("open %s: %v", folder, err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b)
}

func payload(t *testing.T, sealed []byte) []byte {
	t.Helper()
	hdr, err := age.ExtractHeader(bytes.NewReader(sealed))
	if err != nil {
		t.Fatalf("not age: %v", err)
	}
	return sealed[len(hdr):]
}

// A copy and a move between one user's folders under folder keys re-wrap the
// stored body's header for the destination folder's key and keep the payload;
// the library opens the copy with that key and not with the source's. Between
// users the body is decrypted and sealed again (MAILCRYPT §14.5).
func TestCopyAndMoveUnderFolderKeys(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			rig := newKeyedRig(t, d)
			box, o := rig.open(t, "owner@example.com")
			if err := o.CreateFolder(box, "Work", "Work"); err != nil {
				t.Fatal(err)
			}
			body := "Subject: s\r\nMessage-ID: <c@x>\r\n\r\n" + strings.Repeat("line\r\n", 50)
			src, err := o.Save(box, "INBOX", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))})
			if err != nil {
				t.Fatal(err)
			}
			srcRaw := stored(t, box, "INBOX", src.Meta)

			// COPY, as IMAP does it.
			plain := readBack(t, box, "INBOX", src.Meta)
			sealed, err := o.SealedCopy(box, "INBOX", src.Meta, []byte(plain), box, "Work")
			if err != nil || sealed == nil {
				t.Fatalf("no re-wrap for a copy between one user's folders: %v", err)
			}
			cp, err := o.Save(box, "Work", nil, SaveRequest{Body: strings.NewReader(plain), Size: int64(len(plain)), Sealed: sealed})
			if err != nil {
				t.Fatal(err)
			}
			if got := readBack(t, box, "Work", cp.Meta); got != body {
				t.Fatalf("the copy reads %q", got)
			}
			cpRaw := stored(t, box, "Work", cp.Meta)
			if _, err := age.Decrypt(bytes.NewReader(cpRaw), rig.folderKey(t, box, "Work")); err != nil {
				t.Fatalf("the library does not open the copy with Work's key: %v", err)
			}
			if _, err := age.Decrypt(bytes.NewReader(cpRaw), rig.folderKey(t, box, "INBOX")); err == nil {
				t.Fatal("INBOX's key opens the copy")
			}
			if !bytes.Equal(payload(t, srcRaw), payload(t, cpRaw)) {
				t.Fatal("the copy's payload is not the source's: encrypted again, not re-wrapped")
			}

			// MOVE, through the copy path, as IMAP does it.
			moved, err := o.MoveIn(MoveRequest{Src: box, Dst: box, SrcName: "INBOX", DstName: "Work",
				Msgs: []*mailbox.MessageMeta{src.Meta},
				Read: func(m *mailbox.MessageMeta) (io.ReadCloser, error) {
					return box.(*mailboxbase.Box).OpenMessage("INBOX", m)
				}})
			if err != nil || len(moved) != 1 {
				t.Fatalf("move: %v %v", moved, err)
			}
			if got := readBack(t, box, "Work", moved[0].Dst); got != body {
				t.Fatalf("the moved message reads %q", got)
			}
			if !bytes.Equal(payload(t, srcRaw), payload(t, stored(t, box, "Work", moved[0].Dst))) {
				t.Fatal("the move did not re-wrap: the payload changed")
			}

			// Another user: decrypted and sealed again, to that user's folder.
			other, oo := rig.open(t, "other@example.com")
			if s, err := o.SealedCopy(box, "INBOX", src.Meta, []byte(plain), other, "INBOX"); err != nil || s != nil {
				t.Fatalf("a copy to another user re-wrapped (%v, %v)", s, err)
			}
			theirs, err := oo.Save(other, "INBOX", nil, SaveRequest{Body: strings.NewReader(plain), Size: int64(len(plain))})
			if err != nil {
				t.Fatal(err)
			}
			if got := readBack(t, other, "INBOX", theirs.Meta); got != body {
				t.Fatalf("the other user's copy reads %q", got)
			}
			if _, err := age.Decrypt(bytes.NewReader(stored(t, other, "INBOX", theirs.Meta)), rig.folderKey(t, box, "INBOX")); err == nil {
				t.Fatal("the owner's folder key opens the other user's copy")
			}
		})
	}
}

// A store's walk takes neither a key file nor one being written for a folder
// or a message; deleting the folder removes both; a temp file a crash left
// goes at the next rewrite of the key file. Each driver (§14.2, review).
func TestDriversLeaveTheKeyFilesAlone(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			rig := newKeyedRig(t, d)
			box, o := rig.open(t, "walk@example.com")
			if err := o.CreateFolder(box, "Work", "Work"); err != nil {
				t.Fatal(err)
			}
			body := "Subject: w\r\n\r\nw\r\n"
			if _, err := o.Save(box, "Work", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
				t.Fatal(err)
			}
			dir := cryptDir(t, box, "Work")
			left := filepath.Join(dir, keyfile.FolderFile+keyfile.TempPrefix+"crash")
			if err := os.WriteFile(left, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			store := box.Store()

			folders, err := store.ListFolders()
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range folders {
				if keyfile.IsKeyFile(f.Name) || strings.Contains(f.Name, "yarilo-crypt") {
					t.Fatalf("the walk took a key file for a folder: %q", f.Name)
				}
			}
			recs, err := store.Scan("Work")
			if err != nil {
				t.Fatal(err)
			}
			if len(recs) != 1 {
				t.Fatalf("the walk found %d messages in Work, want the one saved", len(recs))
			}

			// The next rewrite of the folder's key file removes the leftover.
			f, _ := keyfile.ReadFolder(dir)
			if err := keyfile.WriteFolder(dir, f); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(left); err == nil {
				t.Fatal("the leftover temp file survived a rewrite of the key file")
			}

			if err := os.WriteFile(left, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := o.DeleteFolder(box, nil, "Work", "Work"); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{filepath.Join(dir, keyfile.FolderFile), left} {
				if _, err := os.Stat(p); err == nil {
					t.Fatalf("%s survived the folder's delete", filepath.Base(p))
				}
			}
		})
	}
}

// A folder's keys live beside its mail, not in its index: rebuild the index of
// a folder with encrypted mail and the mail opens; delete the index directory,
// rebuild from the store alone, and it still opens (§14.2, §14.12).
func TestEncryptedMailOpensAfterTheIndexIsRebuiltAndLost(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			rig := newKeyedRig(t, d)
			home, indexDir := t.TempDir(), t.TempDir()
			info := &mailbox.UserInfo{Username: "idx@example.com", Home: home, IndexDir: indexDir, Driver: d.name,
				SessionID: "s", QuotaRules: []string{"*:storage=1G"}}
			open := func() (mailbox.Box, mailbox.UserIndex, *Ops) {
				store := mailbox.Validating(d.make(rig.layer), mailbox.NameRules{}).OpenUser(info)
				if err := store.Init(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				idx := file.New().OpenUser(info)
				box := mailboxbase.Open(store, idx)
				return box, idx, New(Config{Protocol: "test", Locker: rig.dial()}, box, info)
			}
			body := "Subject: idx\r\nMessage-ID: <idx@x>\r\n\r\nkept beside the mail\r\n"
			box, idx, o := open()
			if _, err := o.Save(box, "INBOX", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
				t.Fatal(err)
			}

			rebuildAndRead := func(box mailbox.Box, idx mailbox.UserIndex) {
				t.Helper()
				f, err := box.Folder("INBOX", 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := idxrebuild.RebuildFolder(box, idx, f); err != nil {
					t.Fatalf("rebuild: %v", err)
				}
				f, err = box.Folder("INBOX", 0)
				if err != nil {
					t.Fatal(err)
				}
				msgs, err := box.Messages(f.ID, mailbox.SeqSet{})
				if err != nil || len(msgs) != 1 {
					t.Fatalf("after the rebuild INBOX has %d messages (%v), want one", len(msgs), err)
				}
				if got := readBack(t, box, "INBOX", msgs[0]); got != body {
					t.Fatalf("the mail reads %q after the rebuild", got)
				}
			}
			rebuildAndRead(box, idx)

			if err := os.RemoveAll(indexDir); err != nil {
				t.Fatal(err)
			}
			box2, idx2, _ := open()
			if d.name == "mdbox" {
				// mdbox files a lost index back through the storage-wide rebuild,
				// the remedy its lost-index refusal names (#2827).
				rb, ok := mailbox.Driver(box2.Store()).(mailbox.StorageWideRebuilder)
				if !ok {
					t.Fatal("mdbox offers no storage-wide rebuild")
				}
				if _, err := rb.RebuildStorage(box2, idx2, true); err != nil {
					t.Fatalf("storage-wide rebuild: %v", err)
				}
			}
			rebuildAndRead(box2, idx2)
		})
	}
}
