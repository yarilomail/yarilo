package file

import (
	"os"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The seam runs inside a flag change's commit, under the journal lock, and
// not for a commit that changes no flag.
func TestTheFlagCommitSeamRunsUnderTheJournalLock(t *testing.T) {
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
	fs, err := h.(*userHandle).ui.state(f.ID)
	if err != nil {
		t.Fatal(err)
	}
	calls, locked := 0, false
	t.Cleanup(SetTestInFlagCommit(func() {
		calls++
		_, statErr := os.Stat(fs.indexPath + ".lock")
		locked = fs.journalHeld && statErr == nil
	}))
	tx, err := h.Begin(f.ID)
	if err != nil {
		t.Fatal(err)
	}
	tx.UpdateFlags(uid, mailbox.FlagsUpdate{Mode: mailbox.FlagsAdd, Flags: []string{`\Seen`}})
	if _, err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !locked {
		t.Fatalf("seam ran %d times, under the journal lock %v; want once, held", calls, locked)
	}
	tx, err = h.Begin(f.ID)
	if err != nil {
		t.Fatal(err)
	}
	tx.MarkDirty(uid, true)
	if _, err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("a commit with no flag change ran the seam: %d calls", calls)
	}
}
