package mailboxbase_test

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A child its parent's rename moved on a store that nests it is renamed in
// the index alone; one the store still holds under the old name is renamed
// in both; a folder that is nowhere fails (#2929).
func TestRenameOfAChildTheParentMoved(t *testing.T) {
	for driver, open := range map[string]func(*mailbox.UserInfo) mailbox.UserMailbox{
		"sdbox":   func(i *mailbox.UserInfo) mailbox.UserMailbox { return dboxv2.New().OpenUser(i) },
		"maildir": func(i *mailbox.UserInfo) mailbox.UserMailbox { return maildir.New().OpenUser(i) },
	} {
		t.Run(driver, func(t *testing.T) {
			info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: driver, Separator: "."}
			store := open(info)
			idx := file.New().OpenUser(info)
			t.Cleanup(func() { _ = store.Close(); _ = idx.Close() })
			if err := store.Init(); err != nil {
				t.Fatal(err)
			}
			box := mailboxbase.Open(store, idx)
			if box.HierarchySeparator() != "." {
				t.Fatalf("separator %q", box.HierarchySeparator())
			}
			for _, n := range []string{"A", "A.B"} {
				if err := box.Create(n); err != nil {
					t.Fatal(err)
				}
				if _, err := box.Folder(n, 1); err != nil {
					t.Fatal(err)
				}
			}
			if err := box.Rename("A", "Z"); err != nil {
				t.Fatal(err)
			}
			if err := box.Rename("A.B", "Z.B"); err != nil {
				t.Fatalf("the child after its parent: %v", err)
			}
			for name, want := range map[string]bool{"Z.B": true, "A.B": false} {
				if ok, _ := store.FolderExists(name); ok != want {
					t.Errorf("%s exists=%v, want %v", name, ok, want)
				}
			}
			if _, err := box.Folder("Z.B", 0); err != nil {
				t.Errorf("the child's index under its new name: %v", err)
			}
			if err := box.Rename("Nowhere", "Else"); err == nil {
				t.Error("a rename of a folder that is nowhere passed")
			}
		})
	}
}
