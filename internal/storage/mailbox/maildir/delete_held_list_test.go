package maildir

import (
	"os"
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
