package maildir

import (
	"os"
	"path/filepath"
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
	// A message the folder holds lies in cur/ once recorded.
	name := "1700000000.M1P1.test:2,S"
	if err := os.WriteFile(filepath.Join(mb.(*userMailbox).folderPath("INBOX"), "cur", name), []byte("Subject: x\r\n\r\nbody\r\n"), 0o600); err != nil {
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
