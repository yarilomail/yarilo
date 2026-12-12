package mailops

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/file" // the file driver
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// With the METADATA dict in the user's home (%h, as on the stand), a deleted
// folder's attributes are dropped from that home: the delete used to pass no
// home, the dict found no file and every attribute stayed (MAILCRYPT §14.12).
func TestAttributesInTheHomeGoWithTheFolder(t *testing.T) {
	d, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": "%h/yarilo-metadata.json"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	home := filepath.Join(t.TempDir(), "u1")
	ops := &dict.OpSettings{Username: "u1@d.test", HomeDir: home}
	guid := [16]byte{1, 2, 3}
	key := mailbox.AttrKey(mailbox.AttrPrivate, guid, "comment")
	tx, err := d.Begin(context.Background(), ops)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Set(key, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := DropFolderAttributes(d, "u1@d.test", home, guid); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if _, found, err := d.Lookup(context.Background(), ops, key); err != nil || found {
		t.Fatalf("the attribute stays after the delete (found=%v, %v)", found, err)
	}
}

// The same through a session's DeleteFolder: the home is the session user's.
func TestDeleteFolderDropsAttributesFromTheHome(t *testing.T) {
	d, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": "%h/yarilo-metadata.json"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	info := &mailbox.UserInfo{Username: "u1@d.test", Home: t.TempDir(), Driver: "maildir", SessionID: "s"}
	store := mailbox.Validating(maildir.New(), mailbox.NameRules{}).OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	box := mailboxbase.Open(store, file.New().OpenUser(info))
	o := New(Config{Protocol: "test", MetadataDict: d}, box, info)
	if err := store.Create("Gone"); err != nil {
		t.Fatal(err)
	}
	f, err := mailbox.Counting(box).Folder("Gone", 0)
	if err != nil {
		t.Fatal(err)
	}
	ops := &dict.OpSettings{Username: info.Username, HomeDir: info.Home}
	key := mailbox.AttrKey(mailbox.AttrPrivate, f.GUID, "comment")
	tx, _ := d.Begin(context.Background(), ops)
	_ = tx.Set(key, []byte("x"))
	if _, err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := o.DeleteFolder(box, nil, "Gone", "Gone"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := d.Lookup(context.Background(), ops, key); found {
		t.Fatal("the deleted folder's attribute stays in the home")
	}
}
