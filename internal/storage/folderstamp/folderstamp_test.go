package folderstamp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func counting(names ...string) (func() ([]mailbox.FolderEntry, error), *int) {
	n := 0
	return func() ([]mailbox.FolderEntry, error) {
		n++
		var out []mailbox.FolderEntry
		for _, name := range names {
			out = append(out, mailbox.FolderEntry{Name: name, Selectable: true})
		}
		return out, nil
	}, &n
}

func keepFor(t *testing.T, k Keep) {
	t.Helper()
	SetKeep(k)
	t.Cleanup(func() { SetKeep(Keep{}) })
}

// A list is kept only under a stamp, and only while the stamp holds.
func TestAListIsKeptWhileItsStampHolds(t *testing.T) {
	keepFor(t, Keep{Timeout: time.Minute, Users: 8})
	dir := t.TempDir()
	walk, n := counting("INBOX", "Sent")
	steps := []struct {
		name  string
		bump  bool
		walks int
	}{
		{"no stamp: walked", false, 1},
		{"no stamp again: walked again, nothing kept", false, 2},
		{"stamped: walked and kept", true, 3},
		{"stamp unchanged: kept", false, 3},
		{"stamp unchanged again: kept", false, 3},
		{"stamp changed: walked", true, 4},
		{"unchanged: kept", false, 4},
	}
	for _, st := range steps {
		if st.bump {
			if err := Bump(dir); err != nil {
				t.Fatal(err)
			}
		}
		got, err := List(dir, walk)
		if err != nil || len(got) != 2 {
			t.Fatalf("%s: %v, %v", st.name, got, err)
		}
		if *n != st.walks {
			t.Fatalf("%s: %d walks, want %d", st.name, *n, st.walks)
		}
	}
}

// Keeping off, as in every process but LMTP: every call walks, stamp or not.
func TestNoKeepWalksEveryTime(t *testing.T) {
	keepFor(t, Keep{})
	dir := t.TempDir()
	if err := Bump(dir); err != nil {
		t.Fatal(err)
	}
	walk, n := counting("INBOX")
	for range 3 {
		if _, err := List(dir, walk); err != nil {
			t.Fatal(err)
		}
	}
	if *n != 3 {
		t.Fatalf("%d walks, want 3", *n)
	}
}

// The bounds: a list unused past the timeout is walked again, and past the
// user cap the oldest account goes first.
func TestKeptListsAreBounded(t *testing.T) {
	keepFor(t, Keep{Timeout: 50 * time.Millisecond, Users: 1})
	a, b := t.TempDir(), t.TempDir()
	for _, d := range []string{a, b} {
		if err := Bump(d); err != nil {
			t.Fatal(err)
		}
	}
	walkA, na := counting("INBOX")
	walkB, _ := counting("INBOX")
	_, _ = List(a, walkA)
	_, _ = List(b, walkB) // a is the oldest past the cap of one
	_, _ = List(a, walkA)
	if *na != 2 {
		t.Fatalf("a walked %d times, want 2: the cap should have dropped it", *na)
	}
	time.Sleep(80 * time.Millisecond)
	_, _ = List(a, walkA)
	if *na != 3 {
		t.Fatalf("a walked %d times, want 3: the timeout should have dropped it", *na)
	}
}

// A bump leaves one stamp file and nothing aside.
func TestBumpLeavesOneFile(t *testing.T) {
	dir := t.TempDir()
	for range 3 {
		if err := Bump(dir); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != FileName {
		t.Fatalf("dir holds %v (%v), want only %s", entries, err, FileName)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, FileName)); len(b) != 32 {
		t.Fatalf("token %q", b)
	}
}
