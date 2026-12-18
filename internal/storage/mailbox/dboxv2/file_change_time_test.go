package dboxv2

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A saved message's file answers its change time, the save date of a record
// that keeps none; a name the folder does not hold is an error.
func TestFileChangeTimeOfASavedMessage(t *testing.T) {
	mb := New().OpenUser(&mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir()})
	defer mb.Close() //nolint:errcheck
	if err := mb.Init(); err != nil {
		t.Fatal(err)
	}
	raw := "Subject: x\r\n\r\nbody\r\n"
	name, _, _, err := mb.Save("INBOX", strings.NewReader(raw), 1, int64(len(raw)), nil, nil, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	timer, ok := mailbox.Driver(mb).(mailbox.FileChangeTimer)
	if !ok {
		t.Fatalf("%T does not answer a file change time", mailbox.Driver(mb))
	}
	got, err := timer.FileChangeTime("INBOX", name)
	if err != nil || time.Since(got) > time.Minute || time.Since(got) < -time.Minute {
		t.Fatalf("FileChangeTime(%s) = %v, %v; want about now", name, got, err)
	}
	if _, err := timer.FileChangeTime("INBOX", "no-such-file"); !os.IsNotExist(err) && !strings.Contains(err.Error(), "no such file") && !strings.Contains(err.Error(), "not exist") {
		t.Errorf("a missing file: %v", err)
	}
}

// RemoveHeld, the unlink an expunge makes inside its hold, takes the file, and
// a second one finds nothing to take and is no error.
func TestRemoveHeldTakesTheFile(t *testing.T) {
	mb := New().OpenUser(&mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir()})
	defer mb.Close() //nolint:errcheck
	if err := mb.Init(); err != nil {
		t.Fatal(err)
	}
	raw := "Subject: x\r\n\r\nbody\r\n"
	name, _, _, err := mb.Save("INBOX", strings.NewReader(raw), 1, int64(len(raw)), nil, nil, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	u := mailbox.Driver(mb).(*userMailbox)
	if err := u.RemoveHeld("INBOX", name); err != nil {
		t.Fatal(err)
	}
	if _, err := u.FileChangeTime("INBOX", name); !os.IsNotExist(err) {
		t.Errorf("the removed file still answers: %v", err)
	}
	if err := u.RemoveHeld("INBOX", name); err != nil {
		t.Errorf("a second removal: %v", err)
	}
}
