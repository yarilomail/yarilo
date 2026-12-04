package mailops

import (
	"context"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/dict/memory"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Deleting a folder removes every METADATA attribute it had, private and
// shared, and no other folder's (MAILCRYPT §14.12).
func TestDeleteRemovesTheFoldersAttributes(t *testing.T) {
	d, err := memory.New(dict.Config{Driver: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	box, o, _ := openUser(t, lockstest.Server(t), "attrs@example.com", t.TempDir())
	o.cfg.MetadataDict = d
	for _, f := range []string{"Gone", "Kept"} {
		if err := o.CreateFolder(box, f, f); err != nil {
			t.Fatal(err)
		}
	}
	guid := func(name string) [16]byte {
		f, err := mailbox.Counting(box).Folder(name, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f.GUID
	}
	gone, kept := guid("Gone"), guid("Kept")
	set := &dict.OpSettings{Username: "attrs@example.com"}
	ctx := context.Background()
	tx, _ := d.Begin(ctx, set)
	for _, k := range []string{
		mailbox.AttrKey(mailbox.AttrPrivate, gone, "comment"),
		mailbox.AttrKey(mailbox.AttrPrivate, gone, "vendor/vendor.yarilo/x/y"),
		mailbox.AttrKey(mailbox.AttrShared, gone, "admin"),
		mailbox.AttrKey(mailbox.AttrPrivate, kept, "comment"),
	} {
		_ = tx.Set(k, []byte("v"))
	}
	if _, err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := o.DeleteFolder(box, nil, "Gone", "Gone"); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []mailbox.AttrScope{mailbox.AttrPrivate, mailbox.AttrShared} {
		it, _ := d.Iterate(ctx, set, mailbox.AttrPrefix(scope, gone), dict.IterRecurse|dict.IterNoValue)
		for it.Next() {
			t.Errorf("an attribute of the deleted folder is left: %s", it.Key())
		}
		_ = it.Close()
	}
	if _, found, _ := d.Lookup(ctx, set, mailbox.AttrKey(mailbox.AttrPrivate, kept, "comment")); !found {
		t.Error("another folder's attribute went with the delete")
	}
}
