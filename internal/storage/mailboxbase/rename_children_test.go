package mailboxbase_test

import (
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A rename takes a folder's children along, the store's and the index's,
// whether the store nests them (sdbox, mdbox) or keeps them flat (maildir),
// and the child's records stay readable under the new name (#2929).
func TestRenameTakesTheChildren(t *testing.T) {
	for driver, open := range map[string]func(*mailbox.UserInfo) mailbox.UserMailbox{
		"maildir": func(i *mailbox.UserInfo) mailbox.UserMailbox { return maildir.New().OpenUser(i) },
		"sdbox":   func(i *mailbox.UserInfo) mailbox.UserMailbox { return dboxv2.New().OpenUser(i) },
		"mdbox":   func(i *mailbox.UserInfo) mailbox.UserMailbox { return mdbox.New().OpenUser(i) },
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
			for _, name := range []string{"Archive", "Archive.Old", "Archive.Old.Deep"} {
				if err := box.Create(name); err != nil {
					t.Fatalf("create %s: %v", name, err)
				}
			}
			f, err := box.Folder("Archive.Old", 1)
			if err != nil {
				t.Fatal(err)
			}
			const body = "From: a@b\r\nSubject: s\r\n\r\nbody\r\n"
			uid, err := idx.AllocateUID(f.ID)
			if err != nil {
				t.Fatal(err)
			}
			saved, vsize, guid, err := store.Save("Archive.Old", strings.NewReader(body), uid, int64(len(body)), nil, nil, [16]byte{})
			if err != nil {
				t.Fatal(err)
			}
			if err := box.RecordDelivered(f, "Archive.Old", saved, &mailbox.MessageMeta{UID: uid, Size: uint32(len(body)), VSize: vsize, GUID: guid}); err != nil {
				t.Fatal(err)
			}

			if err := box.Rename("Archive", "Kept"); err != nil {
				t.Fatalf("rename: %v", err)
			}
			for name, want := range map[string]bool{"Kept": true, "Kept.Old": true, "Kept.Old.Deep": true, "Archive.Old": false, "Archive.Old.Deep": false} {
				if ok, err := store.FolderExists(name); err != nil || ok != want {
					t.Errorf("%s exists=%v (%v), want %v", name, ok, err, want)
				}
			}
			nf, err := box.Folder("Kept.Old", 0)
			if err != nil {
				t.Fatal(err)
			}
			msgs, err := box.Messages(nf.ID, mailbox.SeqSet{{From: 1, To: 0}})
			if err != nil || len(msgs) != 1 {
				t.Fatalf("Kept.Old holds %d records (%v), want the one Archive.Old had", len(msgs), err)
			}
			rc, err := box.OpenMessage("Kept.Old", msgs[0])
			if err != nil {
				t.Fatalf("the moved child's message does not open: %v", err)
			}
			_ = rc.Close()
		})
	}
}
