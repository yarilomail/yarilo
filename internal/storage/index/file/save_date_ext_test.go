package file

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A record of a store with no map_uid keeps its save date: the next handle
// reads it back, and a record without one reads zero.
func TestARecordKeepsItsSaveDateOnEveryStore(t *testing.T) {
	info := &mailbox.UserInfo{Username: testUser, Home: t.TempDir()}
	ui := New().OpenUser(info).(*userHandle).ui
	f, err := ui.OpenFolder("INBOX", 7, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := ui.AllocateAndAppend(f.ID, &mailbox.MessageMeta{SaveDate: 1700000000}); err != nil {
		t.Fatal(err)
	}
	if err := ui.AllocateAndAppend(f.ID, &mailbox.MessageMeta{}); err != nil {
		t.Fatal(err)
	}
	ui.Close() //nolint:errcheck

	again := New().OpenUser(info)
	defer again.Close() //nolint:errcheck
	f, err = again.OpenFolder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := again.GetMessages(f.ID, nil)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("%d messages, %v", len(msgs), err)
	}
	if msgs[0].SaveDate != 1700000000 || msgs[0].MapUID != 0 || msgs[1].SaveDate != 0 {
		t.Fatalf("read back save dates %d, %d and map_uid %d", msgs[0].SaveDate, msgs[1].SaveDate, msgs[0].MapUID)
	}

	// A rebuild writes the records again: the save date travels with them.
	if _, err := again.(*userHandle).ResetFolder(f.ID, msgs); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := again.GetMessages(f.ID, nil)
	if err != nil || len(rebuilt) != 2 || rebuilt[0].SaveDate != 1700000000 || rebuilt[1].SaveDate != 0 {
		t.Fatalf("after the rebuild: %v, %v", rebuilt, err)
	}
}

// A session claims \Recent for what it is the first to see; the next claim
// gets nothing until a message arrives (RFC 3501 §2.3.2).
func TestClaimRecentThroughTheHandle(t *testing.T) {
	h := New().OpenUser(&mailbox.UserInfo{Username: testUser, Home: t.TempDir()})
	defer h.Close() //nolint:errcheck
	f, err := h.OpenFolder("INBOX", 7)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := h.AllocateAndAppend(f.ID, &mailbox.MessageMeta{}); err != nil {
			t.Fatal(err)
		}
	}
	claimer := h.(mailbox.RecentClaimer)
	if from, to, err := claimer.ClaimRecent(f.ID); err != nil || from != 1 || to != 3 {
		t.Fatalf("first claim [%d, %d) %v, want [1, 3)", from, to, err)
	}
	if from, to, err := claimer.ClaimRecent(f.ID); err != nil || from != to {
		t.Fatalf("second claim [%d, %d) %v, want empty", from, to, err)
	}
	if err := h.AllocateAndAppend(f.ID, &mailbox.MessageMeta{}); err != nil {
		t.Fatal(err)
	}
	if from, to, err := claimer.ClaimRecent(f.ID); err != nil || from != 3 || to != 4 {
		t.Fatalf("after one more [%d, %d) %v, want [3, 4)", from, to, err)
	}
}

// Through the handle: a repair rewrites a record's tail (save date with it), a
// dirty mark reads back, and the corruption marker is set and cleared.
func TestHandleRepairsAndMarks(t *testing.T) {
	h := New().OpenUser(&mailbox.UserInfo{Username: testUser, Home: t.TempDir()})
	defer h.Close() //nolint:errcheck
	f, err := h.OpenFolder("INBOX", 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.AllocateAndAppend(f.ID, &mailbox.MessageMeta{}); err != nil {
		t.Fatal(err)
	}
	repairer := h.(mailbox.TailRepairer)
	if n, err := repairer.RepairRecordTails(f.ID, map[uint32]mailbox.RecordTail{1: {MapUID: 9, SaveDate: 1700000001, VSize: 12}}); err != nil || n != 1 {
		t.Fatalf("repair: %d %v", n, err)
	}
	if err := h.(interface {
		SetFlagsDirty(uint64, uint32, bool) error
	}).SetFlagsDirty(f.ID, 1, true); err != nil {
		t.Fatal(err)
	}
	msgs, err := h.GetMessages(f.ID, nil)
	if err != nil || len(msgs) != 1 || msgs[0].MapUID != 9 || msgs[0].SaveDate != 1700000001 || msgs[0].VSize != 12 || !msgs[0].FlagsDirty {
		t.Fatalf("after the repair and the mark: %+v %v", msgs, err)
	}
	marker := h.(interface {
		MarkFolderCorrupt(uint64) error
		ClearFolderCorrupt(uint64) error
	})
	for _, want := range []bool{true, false} {
		if want {
			err = marker.MarkFolderCorrupt(f.ID)
		} else {
			err = marker.ClearFolderCorrupt(f.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := h.OpenFolder("INBOX", 0)
		if err != nil || got.Fsckd != want {
			t.Fatalf("marker %v: folder reads %v, %v", want, got.Fsckd, err)
		}
	}
}
