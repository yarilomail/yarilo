package maildir

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A delete closes this process's own descriptor of the uid list, and takes the
// list with it where control files live apart (#3152).
func TestDeleteLetsGoOfTheUIDList(t *testing.T) {
	for _, apart := range []bool{false, true} {
		info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: "maildir"}
		if apart {
			info.ControlDir = t.TempDir()
		}
		box := New().OpenUser(info).(*userMailbox)
		if err := box.Init(); err != nil {
			t.Fatal(err)
		}
		if err := box.Create("Work"); err != nil {
			t.Fatal(err)
		}
		if _, err := box.refreshUIDList("Work"); err != nil {
			t.Fatal(err)
		}
		cache := box.folderCacheFor("Work")
		if cache.listFD == nil {
			t.Fatal("no descriptor is held before the delete: the row proves nothing")
		}
		if err := box.Delete("Work"); err != nil {
			t.Fatal(err)
		}
		if cache.listFD != nil {
			t.Errorf("control apart=%v: the descriptor is still held", apart)
		}
		if _, err := os.Stat(box.controlFolderPath("Work")); !os.IsNotExist(err) {
			t.Errorf("control apart=%v: the control directory stayed: %v", apart, err)
		}
		_ = box.Close()
	}
}

// A uid list an interrupted delete left in the control directory is not the
// list of a folder made under the name again.
func TestCreateDropsAListADeleteLeft(t *testing.T) {
	info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), ControlDir: t.TempDir(), Driver: "maildir"}
	box := New().OpenUser(info).(*userMailbox)
	defer box.Close() //nolint:errcheck
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(box.controlFolderPath("Work"), "left")
	if err := os.MkdirAll(left, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, want := range []bool{false, true} {
		if err := box.Create("Work"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(left); (err == nil) != want {
			t.Errorf("what was in the control directory is there: %v, want %v", err == nil, want)
		}
		// Now the folder is there, and a second CREATE keeps what it has.
		if err := os.MkdirAll(left, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}
