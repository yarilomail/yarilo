package mailboxbase_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fileidx "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// statusFolder is a folder of 200 messages, adopted by one walk, whose cur/
// and new/ have not moved since.
func statusFolder(t *testing.T) (home string, open func() mailbox.Box) {
	t.Helper()
	box, inbox := gateSetup(t)
	at := time.Now().Add(-time.Hour)
	for i := 0; i < 200; i++ {
		deliverOutOfBand(t, inbox, fmt.Sprintf("17000%05d.M1P1.h:2,", i), at)
	}
	if _, err := box.Folder("INBOX", 0); err != nil {
		t.Fatal(err)
	}
	if n := messageCount(t, box); n != 200 {
		t.Fatalf("the adopting walk took %d messages, want 200", n)
	}
	home = filepath.Dir(inbox)
	open = func() mailbox.Box {
		info := &mailbox.UserInfo{Username: "u@x.com", Home: home}
		store := maildir.New().OpenUser(info)
		idx := fileidx.New().OpenUser(info)
		t.Cleanup(func() { store.Close(); idx.Close() }) //nolint:errcheck
		return mailboxbase.Open(store, idx)
	}
	return home, open
}

// STATUS opens the folder, and an open walks cur/ only when the folder moved:
// a folder nobody changed costs no walk in this process, in another one, or
// to a crowd of sessions arriving at once (#2661). The reference keeps the
// directories' times in the index, so every process sees the last walk.
func TestAStatusOnAnUnchangedFolderWalksNothing(t *testing.T) {
	tests := []struct {
		name     string
		sessions int
		fresh    bool // another process: no walk remembered in memory
		want     float64
	}{
		{"the same process again", 1, false, 0},
		{"another process", 1, true, 0},
		{"eight sessions of another process at once", 8, true, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, open := statusFolder(t)
			if tc.fresh {
				t.Cleanup(mailboxbase.SetTestSyncTokens(8))
			}
			boxes := make([]mailbox.Box, tc.sessions)
			for i := range boxes {
				boxes[i] = open()
			}
			before := syncCount(t, "scanned")
			var wg sync.WaitGroup
			for _, b := range boxes {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if _, err := b.Folder("INBOX", 0); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			if got := syncCount(t, "scanned") - before; got != tc.want {
				t.Errorf("%d STATUS opens of an unchanged folder walked cur/ %v times, want %v", tc.sessions, got, tc.want)
			}
		})
	}
}

// opensAt opens the folder from n sessions of one process at once, with no
// walk remembered in that process's memory, and returns the walks they made.
func opensAt(t *testing.T, open func() mailbox.Box, n int) float64 {
	t.Helper()
	t.Cleanup(mailboxbase.SetTestSyncTokens(8))
	boxes := make([]mailbox.Box, n)
	for i := range boxes {
		boxes[i] = open()
	}
	before := syncCount(t, "scanned")
	var wg sync.WaitGroup
	for _, b := range boxes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := b.Folder("INBOX", 0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	return syncCount(t, "scanned") - before
}

// dirChanged is when the write last changed the INBOX's new/ or cur/.
func dirChanged(t *testing.T, b *mailboxbase.Box) time.Time {
	t.Helper()
	dt, ok := mailbox.Driver(b.Store()).(mailbox.DirTimer)
	if !ok {
		t.Fatal("the store reports no directory times")
	}
	d := dt.DirTimes("INBOX")
	sec, nsec := d.NewSec, d.NewNsec
	if d.CurSec > sec || d.CurSec == sec && d.CurNsec > nsec {
		sec, nsec = d.CurSec, d.CurNsec
	}
	return time.Unix(int64(sec), int64(nsec))
}

// A write of ours in one process carries the stamp: the others walk the folder
// once, together, and not before the two seconds a change in the same tick of
// the clock could hide in; a file put in from outside costs one walk to all
// (#2661). Processes here come one after another.
func TestAWriteCostsOneWalkToEveryProcess(t *testing.T) {
	t.Cleanup(func() { mailbox.SyncClock = time.Now })
	writes := []struct {
		name  string
		write func(t *testing.T, b *mailboxbase.Box, f *mailbox.Folder) int // the messages after it
	}{
		{"a save", func(t *testing.T, b *mailboxbase.Box, f *mailbox.Folder) int {
			const body = "From: a@b\r\n\r\nours\r\n"
			saved, vsize, guid, err := b.Store().Save("INBOX", strings.NewReader(body), 0, int64(len(body)), nil, nil, [16]byte{})
			if err != nil {
				t.Fatal(err)
			}
			if err := b.RecordSaved(f, "INBOX", saved, &mailbox.MessageMeta{Size: uint32(len(body)), VSize: vsize, GUID: guid}); err != nil {
				t.Fatal(err)
			}
			return 201
		}},
		{"a flag change", func(t *testing.T, b *mailboxbase.Box, f *mailbox.Folder) int {
			msgs, err := b.Index().GetMessages(f.ID, mailbox.SeqSet{{From: 1, To: 1}})
			if err != nil || len(msgs) != 1 {
				t.Fatal(err)
			}
			name, err := b.MessagePath("INBOX", msgs[0])
			if err != nil {
				t.Fatal(err)
			}
			// Committed first, as every caller does: the write lands the set the
			// index holds.
			if err := b.UpdateFlags(f.ID, msgs[0].UID, mailbox.FlagsUpdate{Mode: mailbox.FlagsAdd, Flags: []string{`\Flagged`}}); err != nil {
				t.Fatal(err)
			}
			res := b.WriteFlags(f, "INBOX", []mailbox.FlagWrite{{UID: msgs[0].UID, Filename: name, Flags: []string{`\Flagged`}}})
			if len(res) != 1 || res[0].Err != nil {
				t.Fatalf("flag write: %+v", res)
			}
			return 200
		}},
		{"an expunge", func(t *testing.T, b *mailboxbase.Box, f *mailbox.Folder) int {
			msgs, err := b.Index().GetMessages(f.ID, mailbox.SeqSet{{From: 1, To: 1}})
			if err != nil || len(msgs) != 1 {
				t.Fatal(err)
			}
			if _, failed, err := b.ExpungeMarked(f, "INBOX", msgs); err != nil || failed != 0 {
				t.Fatalf("expunge: %d, %v", failed, err)
			}
			return 199
		}},
	}
	for _, w := range writes {
		t.Run(w.name+" of ours in another process", func(t *testing.T) {
			mailbox.SyncClock = time.Now
			_, open := statusFolder(t)
			writer := open().(*mailboxbase.Box)
			f, err := writer.Folder("INBOX", 0)
			if err != nil {
				t.Fatal(err)
			}
			// The window runs from the directory's change, and the writer's own
			// check has to fall inside it, as it does on a quick write. A write
			// slowed past the next second stamps its check outside the window,
			// which covers its change and rightly costs no walk: on a loaded
			// machine that made this test see 0 walks. So the writer's clock is
			// held at the write's start, and the window is read off the disk.
			start := time.Now()
			mailbox.SyncClock = func() time.Time { return start }
			want := w.write(t, writer, f)
			written := dirChanged(t, writer)
			clock := written
			mailbox.SyncClock = func() time.Time { return clock }
			// The first open of another process may move the write's message
			// from new/ to cur/: a change of ours too, whose window runs from
			// it, as the reference sets a directory's check time to the second
			// of its change. So the window is read off the disk after it, and
			// the write and the move together cost every process one walk.
			if got := opensAt(t, open, 8); got != 0 {
				t.Fatalf("the first open after the write walked %v times; the window is two seconds", got)
			}
			last := dirChanged(t, writer)
			if last.Unix() > written.Unix() {
				t.Logf("the move fell in the second after the write's: the window runs from %s", last.Format("15:04:05.000"))
			}
			for _, at := range []int64{0, 1} { // the last change's second, and the one after: inside the window
				clock = last.Add(time.Duration(at) * time.Second)
				for _, p := range []string{"second", "third"} {
					if got := opensAt(t, open, 8); got != 0 {
						t.Fatalf("%d s after the last change, the %s process walked %v times; the window is two seconds", at, p, got)
					}
				}
			}
			clock = last.Add(2 * time.Second)
			var total float64
			for _, p := range []string{"second", "third", "fourth"} {
				got := opensAt(t, open, 8)
				total += got
				if p == "fourth" && got != 0 {
					t.Errorf("the open after the walk walked %v times", got)
				}
			}
			if total != 1 {
				t.Errorf("past the window the processes walked %v times together, want 1", total)
			}
			mailbox.SyncClock = time.Now
			if n := messageCount(t, open()); n != want {
				t.Errorf("the folder holds %d messages, want %d", n, want)
			}
		})
	}
	// The case that failed now and then (docs-internal, #2869): a save whose
	// change falls in one second, the reader's move from new/ to cur/ in the
	// next. Nobody walks inside the move's window, the write's end included;
	// past it, one walk among all.
	t.Run("a save crossing a second, moved in the next", func(t *testing.T) {
		for attempt := 0; attempt < 10; attempt++ {
			mailbox.SyncClock = time.Now
			_, open := statusFolder(t)
			writer := open().(*mailboxbase.Box)
			f, err := writer.Folder("INBOX", 0)
			if err != nil {
				t.Fatal(err)
			}
			// Late in a second, so the move lands in the next.
			now := time.Now()
			time.Sleep(time.Until(now.Truncate(time.Second).Add(970 * time.Millisecond)))
			if time.Now().Nanosecond() < 900_000_000 {
				time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1970 * time.Millisecond)))
			}
			start := time.Now()
			mailbox.SyncClock = func() time.Time { return start }
			writes[0].write(t, writer, f)
			written := dirChanged(t, writer)
			if written.Unix() != start.Unix() {
				continue // the write itself crossed: not the case
			}
			time.Sleep(time.Until(time.Unix(written.Unix()+1, 20_000_000)))
			clock := written
			mailbox.SyncClock = func() time.Time { return clock }
			if got := opensAt(t, open, 8); got != 0 {
				t.Fatalf("the open that moved the message walked %v times", got)
			}
			moved := dirChanged(t, writer)
			if moved.Unix() != written.Unix()+1 {
				continue // the move did not land in the next second
			}
			clock = written.Add(2 * time.Second) // past the write's window, inside the move's
			if got := opensAt(t, open, 8); got != 0 {
				t.Fatalf("inside the move's window the processes walked %v times", got)
			}
			clock = moved.Add(2 * time.Second)
			var total float64
			for range 3 {
				total += opensAt(t, open, 8)
			}
			if total != 1 {
				t.Errorf("past the move's window the processes walked %v times together, want 1", total)
			}
			mailbox.SyncClock = time.Now
			return
		}
		t.Fatal("ten attempts and no save fell in one second with its move in the next")
	})
	t.Run("a file put in from outside", func(t *testing.T) {
		mailbox.SyncClock = time.Now
		home, open := statusFolder(t)
		deliverOutOfBand(t, filepath.Join(home, "Maildir"), "1700099999.M9P9.h:2,", time.Now().Add(-time.Minute))
		var total float64
		for range 3 {
			total += opensAt(t, open, 8)
		}
		if total != 1 {
			t.Errorf("a file from outside cost %v walks to three processes of eight sessions, want 1", total)
		}
		if n := messageCount(t, open()); n != 201 {
			t.Errorf("the folder holds %d messages, want 201", n)
		}
	})
}

// walkingChildHome, set, makes this test one of the processes opening at once.
const walkingChildHome = "YARILO_WALKING_CHILD_HOME"

// Processes that arrive at once each decide without a lock, as the reference
// does: a changed folder costs at most one walk per process, never one per
// session (#2661).
func TestProcessesArrivingAtOnceWalkAtMostOnceEach(t *testing.T) {
	if home := os.Getenv(walkingChildHome); home != "" {
		info := &mailbox.UserInfo{Username: "u@x.com", Home: home}
		open := func() mailbox.Box {
			store := maildir.New().OpenUser(info)
			idx := fileidx.New().OpenUser(info)
			t.Cleanup(func() { store.Close(); idx.Close() }) //nolint:errcheck
			return mailboxbase.Open(store, idx)
		}
		fmt.Printf("walks=%v\n", opensAt(t, open, 8))
		return
	}
	home, _ := statusFolder(t)
	deliverOutOfBand(t, filepath.Join(home, "Maildir"), "1700099999.M9P9.h:2,", time.Now().Add(-time.Minute))
	outs := make([][]byte, 3)
	var wg sync.WaitGroup
	for i := range outs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProcessesArrivingAtOnceWalkAtMostOnceEach$", "-test.count=1", "-test.v")
			c.Env = append(os.Environ(), walkingChildHome+"="+home)
			out, err := c.CombinedOutput()
			if err != nil {
				t.Errorf("process %d: %v\n%s", i, err, out)
			}
			outs[i] = out
		}()
	}
	wg.Wait()
	var total float64
	for i, out := range outs {
		_, rest, ok := strings.Cut(string(out), "walks=")
		if !ok {
			t.Fatalf("process %d printed no count:\n%s", i, out)
		}
		n, _ := strconv.ParseFloat(strings.Fields(rest)[0], 64)
		if n > 1 {
			t.Errorf("process %d walked %v times for eight sessions, want at most 1", i, n)
		}
		total += n
	}
	if total < 1 {
		t.Errorf("no process walked the changed folder")
	}
}

// A process that opens the folder inside the window keeps the walk it owes: its
// memory is dirty too, and brings it back to the index once the window passed.
// One process, its memory kept from open to open (#2661).
func TestOneProcessKeepsTheWalkItOwes(t *testing.T) {
	t.Cleanup(func() { mailbox.SyncClock = time.Now })
	for _, who := range []string{"the writer", "another process", "a process first opening inside the window"} {
		t.Run(who, func(t *testing.T) {
			mailbox.SyncClock = time.Now
			_, open := statusFolder(t)
			t.Cleanup(mailboxbase.SetTestSyncTokens(8))
			writer := open().(*mailboxbase.Box)
			f, err := writer.Folder("INBOX", 0)
			if err != nil {
				t.Fatal(err)
			}
			const body = "From: a@b\r\n\r\nours\r\n"
			saved, vsize, guid, err := writer.Store().Save("INBOX", strings.NewReader(body), 0, int64(len(body)), nil, nil, [16]byte{})
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.RecordSaved(f, "INBOX", saved, &mailbox.MessageMeta{Size: uint32(len(body)), VSize: vsize, GUID: guid}); err != nil {
				t.Fatal(err)
			}
			reader := writer
			if who != "the writer" {
				reader = open().(*mailboxbase.Box)
			}
			steps := []struct {
				sec  int64
				want float64
			}{{0, 0}, {1, 0}, {2, 1}, {3, 0}}
			// Counted from the folder's last change, which the first open makes
			// itself when it moves the delivery out of new/.
			var changed time.Time
			dirs := func() time.Time {
				d := mailbox.Driver(reader.Store()).(mailbox.DirTimer).DirTimes("INBOX")
				c := time.Unix(int64(d.NewSec), int64(d.NewNsec))
				if cur := time.Unix(int64(d.CurSec), int64(d.CurNsec)); cur.After(c) {
					c = cur
				}
				return c
			}
			if who == "a process first opening inside the window" {
				// Its first open is one second on, with nothing in its memory:
				// the index alone answers, and its answer must carry the walk.
				steps, changed = steps[1:], dirs()
				t.Cleanup(mailboxbase.SetTestSyncTokens(8))
			}
			for _, at := range steps {
				mailbox.SyncClock = func() time.Time {
					if changed.IsZero() {
						return time.Now()
					}
					return changed.Add(time.Duration(at.sec) * time.Second)
				}
				before := syncCount(t, "scanned")
				if _, err := reader.Folder("INBOX", 0); err != nil {
					t.Fatal(err)
				}
				if got := syncCount(t, "scanned") - before; got != at.want {
					t.Errorf("+%d s: %v walks, want %v", at.sec, got, at.want)
				}
				if changed.IsZero() {
					changed = dirs()
				}
			}
		})
	}
}

// A pass over new/ holds only what arrived, so it does not wait for the walk
// budget a whole walk of a heavy folder holds (#2661).
func TestAPassOverArrivalsDoesNotWaitForTheWalkBudget(t *testing.T) {
	box, inbox := gateSetup(t)
	settle(t, inbox, time.Now().Add(-time.Hour))
	if _, err := box.Folder("INBOX", 0); err != nil {
		t.Fatal(err)
	}
	mailboxbase.SetWalkBudget(1 << 20)
	t.Cleanup(func() { mailboxbase.SetWalkBudget(0) })
	release := mailboxbase.HoldWholeWalkBudget()
	defer release()
	arrive(t, inbox, "1700002000.M1P1.h")
	partial := syncCount(t, "scanned-partial")
	done := make(chan error, 1)
	go func() { _, err := box.Folder("INBOX", 0); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a pass over new/ waited for the budget a whole walk holds")
	}
	if got := syncCount(t, "scanned-partial") - partial; got != 1 {
		t.Errorf("%v partial passes, want 1", got)
	}
}
