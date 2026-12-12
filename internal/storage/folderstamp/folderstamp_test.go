package folderstamp

import (
	"os"
	"path/filepath"
	"sync"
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

// A missing stamp is made by the first reader, and the list is kept under it
// until a change writes a new token.
func TestAListIsKeptWhileItsStampHolds(t *testing.T) {
	keepFor(t, Keep{Age: time.Minute, Users: 8})
	dir := t.TempDir()
	walk, n := counting("INBOX", "Sent")
	steps := []struct {
		name  string
		bump  bool
		walks int
	}{
		{"no stamp: made, walked and kept", false, 1},
		{"stamp unchanged: kept", false, 1},
		{"stamp changed: walked", true, 2},
		{"unchanged: kept", false, 2},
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
	if _, err := os.Stat(filepath.Join(dir, FileName)); err != nil {
		t.Fatalf("the reader left no stamp: %v", err)
	}
}

// Readers making a missing stamp at once end with one token, the one on disk.
func TestReadersMakingTheStampAgreeOnOneToken(t *testing.T) {
	dir := t.TempDir()
	const readers = 16
	got := make([]string, readers)
	var wg sync.WaitGroup
	for i := range readers {
		wg.Go(func() {
			tok, err := token(dir)
			if err != nil {
				t.Error(err)
			}
			got[i] = tok
		})
	}
	wg.Wait()
	disk, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	for i, tok := range got {
		if tok != string(disk) || len(tok) != 32 {
			t.Fatalf("reader %d has %q, the stamp holds %q", i, tok, disk)
		}
	}
}

// A kept list is walked again once older than the age from its walk, though
// the token still matches and it was asked for all the while.
func TestAKeptListIsWalkedAgainPastItsAge(t *testing.T) {
	keepFor(t, Keep{Age: 120 * time.Millisecond, Users: 8})
	dir := t.TempDir()
	walk, n := counting("INBOX")
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := List(dir, walk); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if *n != 1 {
		t.Fatalf("%d walks inside the age, want 1", *n)
	}
	time.Sleep(40 * time.Millisecond)
	if _, err := List(dir, walk); err != nil {
		t.Fatal(err)
	}
	if *n != 2 {
		t.Fatalf("%d walks past the age, want 2", *n)
	}
}

// Keeping off, as in every process but LMTP, or an age of 0: every call walks.
func TestNoKeepWalksEveryTime(t *testing.T) {
	for _, k := range []Keep{{}, {Age: 0, Users: 8}} {
		keepFor(t, k)
		dir := t.TempDir()
		walk, n := counting("INBOX")
		for range 3 {
			if _, err := List(dir, walk); err != nil {
				t.Fatal(err)
			}
		}
		if *n != 3 {
			t.Fatalf("keep %+v: %d walks, want 3", k, *n)
		}
	}
}

// Past the account cap the oldest goes first.
func TestKeptListsAreCapped(t *testing.T) {
	keepFor(t, Keep{Age: time.Minute, Users: 1})
	a, b := t.TempDir(), t.TempDir()
	walkA, na := counting("INBOX")
	walkB, _ := counting("INBOX")
	_, _ = List(a, walkA)
	_, _ = List(b, walkB)
	_, _ = List(a, walkA)
	if *na != 2 {
		t.Fatalf("a walked %d times, want 2: the cap should have dropped it", *na)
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
}
