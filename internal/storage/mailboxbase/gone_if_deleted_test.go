package mailboxbase_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// An error names the folder gone only when the folder is no longer there, or
// when it said so already; the error it had stays inside.
func TestGoneIfDeleted(t *testing.T) {
	info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: "maildir"}
	store := maildir.New().OpenUser(info)
	idx := file.New().OpenUser(info)
	t.Cleanup(func() { _ = store.Close(); _ = idx.Close() })
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, idx)
	made := mailboxbase.Open(store, idx, mailboxbase.WithAuto(mailboxbase.Auto{
		Mailboxes: map[string]mailbox.AutoMailbox{"Nope": {Auto: mailbox.AutoCreate}}}))
	lock := errors.New("open yarilo-uidlist.lock: no such file or directory")
	said := fmt.Errorf("op: %w", &mailbox.FolderGoneError{Folder: "INBOX"})
	for _, tc := range []struct {
		name, folder string
		box          mailbox.Box
		err          error
		gone         bool
	}{
		{"no error", "Nope", box, nil, false},
		{"the folder is there", "INBOX", box, lock, false},
		{"the folder is not there", "Nope", box, lock, true},
		{"it said so already", "INBOX", box, said, true},
		{"not there, on a box that would make it", "Nope", made, lock, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mailboxbase.GoneIfDeleted(tc.box, tc.folder, tc.err)
			if ok, _ := store.FolderExists("Nope"); ok {
				t.Fatal("asking made the folder")
			}
			if errors.Is(got, mailbox.ErrFolderGone) != tc.gone {
				t.Errorf("GoneIfDeleted = %v, want gone=%v", got, tc.gone)
			}
			if tc.err != nil && !errors.Is(got, tc.err) {
				t.Errorf("GoneIfDeleted = %v lost %v", got, tc.err)
			}
			if tc.err == nil && got != nil {
				t.Errorf("GoneIfDeleted(nil) = %v", got)
			}
		})
	}
}
