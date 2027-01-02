package mailboxbase_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/userstate/folders"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// account is one user's store and index, opened anew by each call of open.
type account struct {
	info *mailbox.UserInfo
}

func (a *account) open(t *testing.T) (*mailboxbase.Box, mailbox.UserMailbox) {
	t.Helper()
	var store mailbox.UserMailbox
	switch a.info.Driver {
	case "sdbox":
		store = dboxv2.New().OpenUser(a.info)
	case "mdbox":
		store = mdbox.New().OpenUser(a.info)
	default:
		store = maildir.New().OpenUser(a.info)
	}
	idx := file.New().OpenUser(a.info)
	t.Cleanup(func() { _ = store.Close(); _ = idx.Close() })
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	return mailboxbase.Open(store, idx), store
}

// trashed counts what the account's trash directories hold.
func (a *account) trashed() int {
	n := 0
	for _, root := range []string{a.info.Home, a.info.IndexDir} {
		if root == "" {
			continue
		}
		_ = filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
			if err == nil && filepath.Base(filepath.Dir(p)) == mailbox.TrashDir {
				n++
			}
			return nil
		})
	}
	return n
}

// controlRoot is where the account keeps yarilo.folders.
func (a *account) controlRoot() string {
	if a.info.MailPath != "" {
		return a.info.MailPath
	}
	return a.info.Home
}

// record is the last line yarilo.folders has for name, "+" or "-".
func (a *account) record(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(a.controlRoot(), folders.FileName))
	if err != nil {
		t.Fatal(err)
	}
	last := ""
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasSuffix(l, " "+name) {
			last = l[:1]
		}
	}
	return last
}

func eachAccount(t *testing.T, fn func(t *testing.T, a *account)) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		for _, layout := range []string{"default", "one mail path", "index apart"} {
			t.Run(driver+"/"+layout, func(t *testing.T) {
				info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: driver, Separator: "."}
				switch layout {
				case "one mail path":
					info.MailPath = filepath.Join(info.Home, "mail")
				case "index apart":
					info.IndexDir = t.TempDir()
				}
				fn(t, &account{info: info})
			})
		}
	}
}

func makeFolder(t *testing.T, box *mailboxbase.Box, name string) *mailbox.Folder {
	t.Helper()
	if err := box.Create(name); err != nil {
		t.Fatal(err)
	}
	box.CreateFolder(name, 1)
	f, err := box.Folder(name, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// del is the two ways a folder goes: empty and open, or by name alone.
var del = map[string]func(box *mailboxbase.Box, f *mailbox.Folder, name string) error{
	"empty":   func(b *mailboxbase.Box, f *mailbox.Folder, n string) error { return b.DeleteEmpty(f, n) },
	"by name": func(b *mailboxbase.Box, _ *mailbox.Folder, n string) error { return b.Delete(n) },
}

// A file another server holds open keeps a directory on NFS: the delete still
// succeeds, the folder is gone whole, its identity with it, and the next
// delete clears what stayed (#3152).
func TestDeleteWithAFileStillOpenElsewhere(t *testing.T) {
	for how, remove := range del {
		t.Run(how, func(t *testing.T) {
			eachAccount(t, func(t *testing.T, a *account) {
				box, store := a.open(t)
				first := makeFolder(t, box, "Work")
				restore := mailbox.SetRemoveTreeForTest(func(path string) error {
					if !strings.Contains(path, string(filepath.Separator)+mailbox.TrashDir+string(filepath.Separator)) {
						t.Errorf("removed in place: %s", path)
					}
					return &os.PathError{Op: "unlinkat", Path: path, Err: syscall.ENOTEMPTY}
				})
				defer func() { restore() }()
				if err := remove(box, first, "Work"); err != nil {
					t.Fatalf("delete: %v", err)
				}
				if ok, _ := store.FolderExists("Work"); ok {
					t.Error("the folder is still in the store")
				}
				if got := a.record(t, "Work"); got != "-" {
					t.Errorf("the record's last line for the folder is %q, want -", got)
				}
				if a.trashed() == 0 {
					t.Error("nothing is held in the trash: the seam did not act")
				}
				entries, err := store.ListFolders()
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range entries {
					if e.Name != "INBOX" {
						t.Errorf("LIST shows %q", e.Name)
					}
				}
				again := makeFolder(t, box, "Work")
				if again.UIDValidity == first.UIDValidity {
					t.Errorf("made again with the old UIDVALIDITY %d", first.UIDValidity)
				}
				if err := remove(box, again, "Work"); err != nil {
					t.Fatalf("second delete while the trash is held: %v", err)
				}
				restore()
				if err := remove(box, makeFolder(t, box, "Other"), "Other"); err != nil {
					t.Fatal(err)
				}
				if n := a.trashed(); n != 0 {
					t.Errorf("%d trash entries left after a later delete", n)
				}
			})
		})
	}
}

// A crash after any step, and the account opened anew: a deleted folder's old
// identity never comes back, and the delete can be made again.
func TestDeleteStoppedAfterEachStep(t *testing.T) {
	crash := errors.New("crash")
	for _, step := range []string{"record", "index", "record by name", "index by name"} {
		how := "empty"
		at, byName := strings.CutSuffix(step, " by name")
		if byName {
			how = "by name"
		}
		t.Run(step, func(t *testing.T) {
			eachAccount(t, func(t *testing.T, a *account) {
				box, _ := a.open(t)
				first := makeFolder(t, box, "Work")
				restore := file.StopDeleteAfterForTest(at, crash)
				defer func() { restore() }()
				if err := del[how](box, first, "Work"); !errors.Is(err, crash) {
					t.Fatalf("delete = %v, want the crash", err)
				}
				restore()
				box, store := a.open(t)
				if ok, _ := store.FolderExists("Work"); ok {
					f, err := box.Folder("Work", 0)
					if err != nil {
						t.Fatalf("the folder the crash left does not open: %v", err)
					}
					if err := box.DeleteEmpty(f, "Work"); err != nil {
						t.Fatalf("the delete made again: %v", err)
					}
				}
				if got := makeFolder(t, box, "Work"); got.UIDValidity == first.UIDValidity {
					t.Errorf("made again with the old UIDVALIDITY %d", first.UIDValidity)
				}
			})
		})
	}
}

// files is every file of the account in a directory for name's disk spelling.
func (a *account) files(name string) []string {
	var out []string
	for _, root := range []string{a.info.Home, a.info.IndexDir} {
		if root == "" {
			continue
		}
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.Contains(p, name) {
				out = append(out, p)
			}
			return nil
		})
	}
	return out
}

// The mail and the index of a folder nested in the deleted one stay, file for
// file, where a store nests them on disk as where it does not.
func TestDeleteOfAParentKeepsTheChildsFiles(t *testing.T) {
	eachAccount(t, func(t *testing.T, a *account) {
		box, store := a.open(t)
		parent := makeFolder(t, box, "Top")
		child := makeFolder(t, box, "Top.Nested")
		body := "Subject: s\r\n\r\nbody\r\n"
		if _, _, _, err := store.Save("Top.Nested", strings.NewReader(body), 1, int64(len(body)), nil, nil, [16]byte{1}); err != nil {
			t.Fatal(err)
		}
		before := a.files("Nested")
		if len(before) < 2 {
			t.Fatalf("the child has %v before the delete: the row proves nothing", before)
		}
		if err := box.DeleteEmpty(parent, "Top"); err != nil {
			t.Fatal(err)
		}
		if after := a.files("Nested"); !slices.Equal(after, before) {
			t.Errorf("the child's files went from %v to %v", before, after)
		}
		box, _ = a.open(t)
		f, err := box.Folder("Top.Nested", 0)
		if err != nil {
			t.Fatalf("the child: %v", err)
		}
		if f.GUID != child.GUID {
			t.Error("the child has another GUID")
		}
	})
}

// The copies of a folder deleted by name alone, not open here, leave the GUID
// store too.
func TestDeleteByNameTakesTheCopies(t *testing.T) {
	eachAccount(t, func(t *testing.T, a *account) {
		box, _ := a.open(t)
		f := makeFolder(t, box, "Work")
		guid := [16]byte{7}
		idx := file.New().OpenUser(a.info)
		defer idx.Close() //nolint:errcheck
		g, err := idx.OpenFolder("Work", 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := idx.AppendMessage(g.ID, &mailbox.MessageMeta{UID: 1, GUID: guid}); err != nil {
			t.Fatal(err)
		}
		copies := func() int {
			recs, err := idx.(interface {
				GUIDCopies([][16]byte) ([]mailbox.GUIDRecord, error)
			}).GUIDCopies([][16]byte{guid})
			if err != nil {
				t.Fatal(err)
			}
			return len(recs)
		}
		if copies() != 1 {
			t.Fatalf("%d copies before the delete, want 1 (folder %x)", copies(), f.GUID)
		}
		box, _ = a.open(t)
		if err := box.Delete("Work"); err != nil {
			t.Fatal(err)
		}
		if n := copies(); n != 0 {
			t.Errorf("%d copies left after the delete", n)
		}
	})
}
