package file

import (
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The section runs under the journal lock, reads the record's set as the hold
// has it, and what it queues commits in the same hold; an error from it
// commits nothing.
func TestCommitHeldRunsTheSectionInTheHold(t *testing.T) {
	home := t.TempDir()
	h := New().OpenUser(&mailbox.UserInfo{Username: testUser, Home: home})
	defer h.Close() //nolint:errcheck
	f, err := h.OpenFolder("INBOX", 7)
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := h.AllocateUID(f.ID)
	if err := h.AppendMessage(f.ID, &mailbox.MessageMeta{UID: uid, GUID: [16]byte{1}, Size: 10, VSize: 10, InternalDate: time.Unix(1700000000, 0)}); err != nil {
		t.Fatal(err)
	}
	if err := h.UpdateFlags(f.ID, uid, []string{`\Seen`}, []string{"$Label1"}); err != nil {
		t.Fatal(err)
	}
	fs, err := h.(*userHandle).ui.state(f.ID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := h.Begin(f.ID)
	if err != nil {
		t.Fatal(err)
	}
	htx := tx.(mailbox.HeldCommitTx)
	var locked bool
	var flags, keywords []string
	var found, missing bool
	if _, err := htx.CommitHeld(func(current func(uint32) ([]string, []string, bool)) error {
		_, statErr := os.Stat(fs.indexPath + ".lock")
		locked = fs.journalHeld && statErr == nil
		flags, keywords, found = current(uid)
		_, _, missing = current(uid + 1)
		tx.MarkDirty(uid, true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !locked {
		t.Error("the section ran outside the journal lock")
	}
	if !found || missing || !slices.Equal(flags, []string{`\Seen`}) || !slices.Equal(keywords, []string{"$Label1"}) {
		t.Errorf("current: %v %v found %v, a missing uid found %v", flags, keywords, found, missing)
	}
	msgs, err := h.GetMessages(f.ID, mailbox.SeqSet{{From: uid, To: uid}})
	if err != nil || len(msgs) != 1 || !msgs[0].FlagsDirty {
		t.Fatalf("the mark the section queued did not commit: %+v %v", msgs, err)
	}

	tx, _ = h.Begin(f.ID)
	if _, err := tx.(mailbox.HeldCommitTx).CommitHeld(func(func(uint32) ([]string, []string, bool)) error {
		tx.MarkDirty(uid, false)
		return errors.New("refused")
	}); err == nil {
		t.Fatal("a section's error was not the commit's")
	}
	msgs, _ = h.GetMessages(f.ID, mailbox.SeqSet{{From: uid, To: uid}})
	if len(msgs) != 1 || !msgs[0].FlagsDirty {
		t.Error("a refused section still committed its mark")
	}
}
