package mailbox

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

func mkfile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func inTrash(t *testing.T, root string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, TrashDir))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return len(entries)
}

// A trash entry a holder keeps is left with no error, a second one beside it
// does not meet its name, and both go once the holder lets go (#3152).
func TestTrashHeldEntryGoesWithALaterDelete(t *testing.T) {
	for held, warned := range map[error]bool{syscall.ENOTEMPTY: false, syscall.EBUSY: false, syscall.EIO: true} {
		t.Run(held.Error(), func(t *testing.T) {
			var log bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(old)
			root := t.TempDir()
			restore := SetRemoveTreeForTest(func(string) error { return &os.PathError{Op: "unlinkat", Err: held} })
			defer func() { restore() }()
			for want := 1; want <= 2; want++ {
				mkfile(t, filepath.Join(root, "folder", "file"))
				if err := MoveToTrash(root, filepath.Join(root, "folder")); err != nil {
					t.Fatal(err)
				}
				EmptyTrash(root)
				if got := inTrash(t, root); got != want {
					t.Fatalf("%d entries in the trash, want %d", got, want)
				}
				if _, err := os.Stat(filepath.Join(root, "folder")); !os.IsNotExist(err) {
					t.Fatalf("the folder is still there: %v", err)
				}
			}
			if got := log.Len() > 0; got != warned {
				t.Errorf("logged above debug = %v, want %v: %s", got, warned, log.String())
			}
			restore()
			EmptyTrash(root)
			if got := inTrash(t, root); got != 0 {
				t.Errorf("%d entries left once the holder let go", got)
			}
		})
	}
}

func TestMoveToTrashOfWhatIsNotThere(t *testing.T) {
	root := t.TempDir()
	if err := MoveToTrash(root, filepath.Join(root, "absent")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, TrashDir)); !os.IsNotExist(err) {
		t.Error("a trash was made for nothing")
	}
}

// What is the folder's own goes, its children stay, and an emptied parent goes.
func TestRemoveDboxFolderLeavesNoTrash(t *testing.T) {
	cases := []struct {
		name, remove string
		files, want  []string
	}{
		{"alone", "A", []string{"A/dbox-Mails/u.1", "A/fts-flatcurve/x"}, nil},
		{"with a child", "A", []string{"A/dbox-Mails/u.1", "A/note", "A/B/dbox-Mails/u.1"}, []string{"A", "A/B", "A/B/dbox-Mails", "A/B/dbox-Mails/u.1"}},
		{"the last child", "A/B", []string{"A/B/dbox-Mails/u.1"}, nil},
		{"absent", "Z", []string{"A/dbox-Mails/u.1"}, []string{"A", "A/dbox-Mails", "A/dbox-Mails/u.1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			root := filepath.Join(home, "mailboxes")
			for _, f := range c.files {
				mkfile(t, filepath.Join(root, f))
			}
			if err := RemoveDboxFolder(root, filepath.Join(root, c.remove), IsDboxMarkerDir); err != nil {
				t.Fatal(err)
			}
			var got []string
			_ = filepath.WalkDir(root, func(p string, _ os.DirEntry, _ error) error {
				if rel, _ := filepath.Rel(root, p); rel != "." {
					got = append(got, rel)
				}
				return nil
			})
			if !slices.Equal(got, c.want) {
				t.Errorf("left %v, want %v", got, c.want)
			}
			if n := inTrash(t, home); n != 0 {
				t.Errorf("%d entries left in the trash", n)
			}
		})
	}
}

// The marker decides: refused, the delete fails and everything stays; gone, the
// folder is deleted whatever happens to what lay beside it.
func TestRemoveDboxFolderWhenARenameFails(t *testing.T) {
	for _, c := range []struct {
		fails   string
		wantErr bool
		want    int
	}{{"dbox-Mails", true, 2}, {"note", false, 1}} {
		t.Run(c.fails, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, "mailboxes", "A")
			mkfile(t, filepath.Join(dir, "dbox-Mails", "u.1"))
			mkfile(t, filepath.Join(dir, "note"))
			defer SetRenameTreeForTest(func(from, to string) error {
				if filepath.Base(from) == c.fails {
					return &os.PathError{Op: "rename", Path: from, Err: syscall.EIO}
				}
				return os.Rename(from, to)
			})()
			err := RemoveDboxFolder(filepath.Dir(dir), dir, IsDboxMarkerDir)
			if (err != nil) != c.wantErr {
				t.Errorf("err = %v, want one: %v", err, c.wantErr)
			}
			left, _ := os.ReadDir(dir)
			if len(left) != c.want {
				t.Errorf("%d entries left, want %d", len(left), c.want)
			}
		})
	}
}
