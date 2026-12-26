package mailboxbase_test

import (
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A rename stamps the folder in its index; the box reads the stamp back and
// reads a folder's oldest records without the rest.
func TestTheBoxStampsARenameAndReadsTheOldest(t *testing.T) {
	info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: "maildir"}
	store := maildir.New().OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, file.New().OpenUser(info))
	t.Cleanup(box.Close)
	if err := box.Create("Old"); err != nil {
		t.Fatal(err)
	}
	f, err := box.Folder("Old", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"one", "two", "three"} {
		body := "From: a@b\r\n\r\n" + b + "\r\n"
		name, vsize, guid, err := box.Save("Old", strings.NewReader(body), 0, int64(len(body)), nil, nil, [16]byte{})
		if err != nil {
			t.Fatal(err)
		}
		if err := box.RecordSaved(f, "Old", name, &mailbox.MessageMeta{GUID: guid, Size: uint32(len(body)), VSize: vsize}); err != nil {
			t.Fatal(err)
		}
	}
	before := uint32(time.Now().Unix())
	if err := box.Rename("Old", "Trash"); err != nil {
		t.Fatal(err)
	}
	tf, err := box.Folder("Trash", 0)
	if err != nil {
		t.Fatal(err)
	}
	if at, ok := box.RenameStamp(tf.ID); !ok || at < before {
		t.Errorf("the renamed folder reads stamp %d %v, want at least %d", at, ok, before)
	}
	if err := box.SetRenameStamp(tf.ID, 42); err != nil {
		t.Fatal(err)
	}
	if at, _ := box.RenameStamp(tf.ID); at != 42 {
		t.Errorf("the stamp set reads %d, want 42", at)
	}
	first, err := box.OldestMessages(tf.ID, 2)
	if err != nil || len(first) != 2 || first[0].UID != 1 || first[1].UID != 2 {
		t.Errorf("the oldest two are %v (%v)", first, err)
	}
}

// plainIndex is an index that keeps no rename stamp and reads no part of a
// folder: only what mailbox.UserIndex says.
type plainIndex struct{ mailbox.UserIndex }

// On an index without the stamp a rename still goes through and reads no
// stamp, and the oldest read takes the whole folder and cuts it.
func TestABoxOnAPlainIndexStillRenamesAndReadsTheOldest(t *testing.T) {
	info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: "maildir"}
	store := maildir.New().OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, plainIndex{file.New().OpenUser(info)})
	t.Cleanup(box.Close)
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"one", "two", "three"} {
		body := "From: a@b\r\n\r\n" + b + "\r\n"
		name, vsize, guid, err := box.Save("INBOX", strings.NewReader(body), 0, int64(len(body)), nil, nil, [16]byte{})
		if err != nil {
			t.Fatal(err)
		}
		if err := box.RecordSaved(f, "INBOX", name, &mailbox.MessageMeta{GUID: guid, Size: uint32(len(body)), VSize: vsize}); err != nil {
			t.Fatal(err)
		}
	}
	if first, err := box.OldestMessages(f.ID, 2); err != nil || len(first) != 2 || first[0].UID != 1 {
		t.Errorf("the oldest two are %v (%v)", first, err)
	}
	if all, err := box.OldestMessages(f.ID, 10); err != nil || len(all) != 3 {
		t.Errorf("more than the folder holds answers %d (%v)", len(all), err)
	}
	if err := box.Create("A"); err != nil {
		t.Fatal(err)
	}
	if err := box.Rename("A", "B"); err != nil {
		t.Fatal(err)
	}
	if err := box.SetRenameStamp(f.ID, 7); err != nil {
		t.Errorf("setting a stamp the index does not keep: %v", err)
	}
	if _, ok := box.RenameStamp(f.ID); ok {
		t.Error("an index without the stamp read one")
	}
}
