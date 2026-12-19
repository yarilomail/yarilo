package maildir

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The held write renames each message to carry its set, gives a new keyword
// its letter in the write, runs the section with the mutex held, and answers
// the section's error.
func TestWriteFlagsHeldRenamesInsideTheSection(t *testing.T) {
	box, idx, folder := recSetupLocked(t)
	deliverToNew(t, box, "1700000001.M1Pa.host", "From: a@b\r\n\r\nx\r\n")
	if _, err := box.ReconcileIndex(mailboxbase.Open(box, idx), idx, folder); err != nil {
		t.Fatal(err)
	}
	msgs, err := idx.GetMessages(folder.ID, mailbox.SeqSet{})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("%v %d", err, len(msgs))
	}
	name, err := mailboxbase.MessagePath(box, "INBOX", msgs[0])
	if err != nil {
		t.Fatal(err)
	}
	var results []mailbox.FlagWriteResult
	var heldMutex bool
	if err := box.WriteFlagsHeld("INBOX", func(write func([]mailbox.FlagWrite) []mailbox.FlagWriteResult) error {
		heldMutex = !box.mu.TryLock()
		if !heldMutex {
			box.mu.Unlock()
		}
		results = write([]mailbox.FlagWrite{{UID: msgs[0].UID, Filename: name, Flags: []string{`\Seen`}, Keywords: []string{"$Held"}}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !heldMutex {
		t.Error("the section ran without the folder mutex")
	}
	if len(results) != 1 || results[0].Err != nil || !strings.HasSuffix(results[0].Filename, ":2,Sa") {
		t.Fatalf("results %+v, want the name to carry S and the new keyword's letter", results)
	}
	if names := box.keywordNames("INBOX"); names['a'] != "$Held" {
		t.Errorf("keyword file %v, want $Held at a", names)
	}
	refused := errors.New("refused")
	if err := box.WriteFlagsHeld("INBOX", func(func([]mailbox.FlagWrite) []mailbox.FlagWriteResult) error { return refused }); !errors.Is(err, refused) {
		t.Errorf("the section's error came back as %v", err)
	}
}

// A keyword file that cannot be written fails every write of the batch, and
// a rename that fails is reported against its uid; nothing is renamed.
func TestWriteFlagsHeldReportsWhatDidNotLand(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only directory")
	}
	box, idx, folder := recSetupLocked(t)
	deliverToNew(t, box, "1700000001.M1Pa.host", "From: a@b\r\n\r\nx\r\n")
	if _, err := box.ReconcileIndex(mailboxbase.Open(box, idx), idx, folder); err != nil {
		t.Fatal(err)
	}
	msgs, _ := idx.GetMessages(folder.ID, mailbox.SeqSet{})
	name, err := mailboxbase.MessagePath(box, "INBOX", msgs[0])
	if err != nil {
		t.Fatal(err)
	}
	dir := box.folderPath("INBOX")
	write := func(w mailbox.FlagWrite) []mailbox.FlagWriteResult {
		var out []mailbox.FlagWriteResult
		if err := box.WriteFlagsHeld("INBOX", func(write func([]mailbox.FlagWrite) []mailbox.FlagWriteResult) error {
			out = write([]mailbox.FlagWrite{w})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	res := write(mailbox.FlagWrite{UID: msgs[0].UID, Filename: name, Keywords: []string{"$New"}})
	_ = os.Chmod(dir, 0o700)
	if len(res) != 1 || res[0].Err == nil || res[0].Filename != name {
		t.Errorf("an unwritable keyword file answered %+v", res)
	}
	cur := filepath.Join(dir, "cur")
	if err := os.Chmod(cur, 0o500); err != nil {
		t.Fatal(err)
	}
	res = write(mailbox.FlagWrite{UID: msgs[0].UID, Filename: name, Flags: []string{`\Seen`}})
	_ = os.Chmod(cur, 0o700)
	if len(res) != 1 || res[0].Err == nil {
		t.Errorf("a refused rename answered %+v", res)
	}
}
