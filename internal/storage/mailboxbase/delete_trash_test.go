package mailboxbase_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailboxcreate"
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

// contents is every file of the account but locks, with what is in it.
func (a *account) contents(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, p := range a.files("") {
		if strings.HasSuffix(p, ".lock") {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[p] = string(b)
	}
	return out
}

// copies counts the records the GUID store has of guid.
func (a *account) copies(t *testing.T, guid [16]byte) int {
	t.Helper()
	idx := file.New().OpenUser(a.info)
	defer idx.Close() //nolint:errcheck
	recs, err := idx.(interface {
		GUIDCopies([][16]byte) ([]mailbox.GUIDRecord, error)
	}).GUIDCopies([][16]byte{guid})
	if err != nil {
		t.Fatal(err)
	}
	return len(recs)
}

// A delete that does not answer OK leaves the folder as it was, byte for byte:
// each rename it makes fails in its turn, and nothing repeats the delete.
func TestAFailedDeleteChangesNothing(t *testing.T) {
	guid := [16]byte{7}
	for how, remove := range del {
		t.Run(how, func(t *testing.T) {
			eachAccount(t, func(t *testing.T, a *account) {
				refused := 0
				for n := 1; ; n++ {
					box, store := a.open(t)
					name := fmt.Sprintf("Work%d", n)
					f := makeFolder(t, box, name)
					if how == "by name" {
						idx := file.New().OpenUser(a.info)
						g, err := idx.OpenFolder(name, 0)
						if err != nil {
							t.Fatal(err)
						}
						if err := idx.AppendMessage(g.ID, &mailbox.MessageMeta{UID: 1, GUID: guid}); err != nil {
							t.Fatal(err)
						}
						_ = idx.Close()
					}
					before, copies := a.contents(t), a.copies(t, guid)
					calls := 0
					restore := mailbox.SetRenameTreeForTest(func(from, to string) error {
						if calls++; calls == n {
							return &os.PathError{Op: "rename", Path: from, Err: syscall.EIO}
						}
						return os.Rename(from, to)
					})
					err := remove(box, f, name)
					restore()
					there, _ := store.FolderExists(name)
					if err == nil {
						if there || a.record(t, name) != "-" || a.copies(t, guid) != 0 {
							t.Errorf("rename %d: OK, yet there=%v record %q copies %d", n, there, a.record(t, name), a.copies(t, guid))
						}
						if calls < n {
							break
						}
						continue
					}
					refused++
					if !there {
						t.Errorf("rename %d: the delete failed and the folder is gone", n)
					}
					after := a.contents(t)
					for p, was := range before {
						if got, ok := after[p]; !ok || got != was {
							t.Errorf("rename %d: %s changed (there: %v)", n, p, ok)
						}
					}
					if got := a.copies(t, guid); got != copies {
						t.Errorf("rename %d: %d copies in the GUID store, %d before", n, got, copies)
					}
					box, _ = a.open(t)
					again, err := box.Folder(name, 0)
					if err != nil || again.UIDValidity != f.UIDValidity || again.GUID != f.GUID {
						t.Errorf("rename %d: the folder opens as %+v, %v", n, again, err)
					}
					if err := box.Delete(name); err != nil {
						t.Fatal(err)
					}
				}
				if refused == 0 {
					t.Error("no rename made the delete fail: the row proves nothing")
				}
			})
		})
	}
}

// A crash once the store has let the folder go, and the account opened anew:
// the folder does not come back, and one made, or renamed to, under its name
// takes nothing of it.
func TestADeleteStoppedByACrash(t *testing.T) {
	guid := [16]byte{7}
	again := map[string]func(t *testing.T, box *mailboxbase.Box) *mailbox.Folder{
		"created":             func(t *testing.T, box *mailboxbase.Box) *mailbox.Folder { return makeFolder(t, box, "Work") },
		"cleared and created": func(t *testing.T, box *mailboxbase.Box) *mailbox.Folder { return makeFolder(t, box, "Work") },
		"configured": func(t *testing.T, box *mailboxbase.Box) *mailbox.Folder {
			mailboxcreate.Ensure(mailboxcreate.Target{Store: box.Store(), Box: box},
				map[string]mailbox.AutoMailbox{"Work": {Auto: mailbox.AutoCreate}}, nil)
			f, err := box.Folder("Work", 0)
			if err != nil {
				t.Fatal(err)
			}
			return f
		},
		"renamed to": func(t *testing.T, box *mailboxbase.Box) *mailbox.Folder {
			other := makeFolder(t, box, "Other")
			if err := box.Rename("Other", "Work"); err != nil {
				t.Fatal(err)
			}
			f, err := box.Folder("Work", 0)
			if err != nil {
				t.Fatal(err)
			}
			if f.GUID != other.GUID {
				t.Error("the renamed folder took the index of the deleted one")
			}
			return f
		},
	}
	for _, step := range []string{"store", "record"} {
		for how, make := range again {
			t.Run(step+"/"+how, func(t *testing.T) {
				eachAccount(t, func(t *testing.T, a *account) {
					box, _ := a.open(t)
					first := makeFolder(t, box, "Work")
					idx := file.New().OpenUser(a.info)
					g, err := idx.OpenFolder("Work", 0)
					if err != nil {
						t.Fatal(err)
					}
					if err := idx.AppendMessage(g.ID, &mailbox.MessageMeta{UID: 1, GUID: guid}); err != nil {
						t.Fatal(err)
					}
					_ = idx.Close()
					restore := file.StopDeleteAfterForTest(step, errors.New("crash"))
					err = box.Delete("Work")
					restore()
					if err != nil {
						t.Fatal(err)
					}
					box, store := a.open(t)
					if ok, _ := store.FolderExists("Work"); ok {
						t.Fatal("the folder came back")
					}
					if how == "cleared and created" {
						if err := box.ClearDeleted("Work"); err != nil || a.record(t, "Work") != "-" {
							t.Errorf("cleared: %v, record %q", err, a.record(t, "Work"))
						}
					}
					f := make(t, box)
					if f.UIDValidity == first.UIDValidity || f.GUID == first.GUID || f.Messages != 0 {
						t.Errorf("the new folder is %+v, the deleted one was %+v", f, first)
					}
					if got := a.record(t, "Work"); got != "+" {
						t.Errorf("the record's last line for the new folder is %q", got)
					}
				})
			})
		}
	}
}

// Clearing what a delete left never touches a folder that is there, nor one
// another session makes between the first look and the hold.
func TestClearDeletedLeavesALivingFolder(t *testing.T) {
	for name, answers := range map[string][]bool{
		"there":          {true},
		"made meanwhile": {false, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			eachAccount(t, func(t *testing.T, a *account) {
				box, _ := a.open(t)
				f := makeFolder(t, box, "Work")
				idx := file.New().OpenUser(a.info)
				asked := 0
				err := idx.(mailbox.DeletedClearer).ClearDeleted("Work", func() (bool, error) {
					asked++
					return answers[min(asked, len(answers))-1], nil
				})
				_ = idx.Close()
				if err != nil || asked != len(answers) {
					t.Errorf("err %v, the store was asked %d times, want %d", err, asked, len(answers))
				}
				box, _ = a.open(t)
				got, err := box.Folder("Work", 0)
				if err != nil || got.GUID != f.GUID || a.record(t, "Work") != "+" {
					t.Errorf("after the clear: %+v, %v, record %q", got, err, a.record(t, "Work"))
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
