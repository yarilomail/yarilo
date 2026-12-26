package mailbox

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The change time is when the file last changed, which a write time set back
// does not hide: a file taken from disk reads as saved when it came.
func TestFileChangeTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	got, err := FileChangeTime(path)
	if err != nil || time.Since(got) > time.Minute || time.Since(got) < -time.Minute {
		t.Fatalf("FileChangeTime = %v, %v; want about now, not the write time %v", got, err, old)
	}
	if _, err := FileChangeTime(path + ".gone"); !os.IsNotExist(err) {
		t.Errorf("a missing file: %v, want not-exist", err)
	}
}
