package mailops

import (
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A rename stamps the folder and every child it moves with when it happened,
// so a folder renamed into an expunge rule's place is not emptied at once.
func TestARenameStampsTheFolderAndItsChildren(t *testing.T) {
	o, box, _, _ := folderOps(t, 0)
	sep := box.(mailbox.HierarchySeparated).HierarchySeparator()
	for _, name := range []string{"A", "A" + sep + "B", "Other"} {
		if err := o.CreateFolder(box, name, name); err != nil {
			t.Fatal(err)
		}
	}
	before := uint32(time.Now().Unix())
	if err := o.RenameFolder(box, nil, "A", "C", "A", "C"); err != nil {
		t.Fatal(err)
	}
	rs := box.(mailbox.RenameStamped)
	for _, name := range []string{"C", "C" + sep + "B"} {
		f, err := box.Folder(name, 0)
		if err != nil {
			t.Fatal(err)
		}
		if at, ok := rs.RenameStamp(f.ID); !ok || at < before || at > uint32(time.Now().Unix()) {
			t.Errorf("%s reads stamp %d %v, want the rename's time", name, at, ok)
		}
	}
	f, err := box.Folder("Other", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rs.RenameStamp(f.ID); ok {
		t.Error("a folder not renamed was stamped")
	}
}

// A message another session expunged after the caller read it is not
// removed a second time: its size and its expunge are not counted again.
func TestAMessageGoneBeforeTheExpungeIsNotRemovedTwice(t *testing.T) {
	o, box, _, _ := folderOps(t, 0)
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"From: a@b\r\n\r\none\r\n", "From: a@b\r\n\r\ntwo\r\n"} {
		name, vsize, guid, err := box.Save("INBOX", strings.NewReader(body), 0, int64(len(body)), nil, nil, [16]byte{})
		if err != nil {
			t.Fatal(err)
		}
		if err := box.RecordSaved(f, "INBOX", name, &mailbox.MessageMeta{GUID: guid, Size: uint32(len(body)), VSize: vsize}); err != nil {
			t.Fatal(err)
		}
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil || len(msgs) != 2 {
		t.Fatalf("%d messages (%v)", len(msgs), err)
	}
	if removed, _, err := o.ExpungeMarked(box, f, "INBOX", msgs[:1]); err != nil || len(removed) != 1 {
		t.Fatalf("the first expunge removed %d (%v)", len(removed), err)
	}
	removed, failed, err := o.ExpungeMarked(box, f, "INBOX", msgs)
	if err != nil || failed != 0 || len(removed) != 1 || removed[0].UID != msgs[1].UID {
		t.Errorf("the second expunge removed %v, failed %d (%v); want only uid %d", uidsIn(removed), failed, err, msgs[1].UID)
	}
}

func uidsIn(ms []*mailbox.MessageMeta) []uint32 {
	out := make([]uint32, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.UID)
	}
	return out
}
