package file

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// keptBackend is a Backend that keeps indexes idle, on a clock and a timer the
// test moves by hand.
type keptBackend struct {
	*Backend
	clock time.Time
	fire  func()
}

func newKept(k KeepIdle) *keptBackend {
	kb := &keptBackend{Backend: New(WithKeepIdle(k)), clock: time.Unix(1_800_000_000, 0)}
	kb.now = func() time.Time { return kb.clock }
	kb.after = func(_ time.Duration, f func()) { kb.fire = f }
	return kb
}

func keepUser(home, name string) *mailbox.UserInfo {
	return &mailbox.UserInfo{Username: name, Home: home, Driver: "sdbox"}
}

func countOf(t *testing.T, ix mailbox.UserIndex, folder string) mailbox.FolderCount {
	t.Helper()
	c, err := ix.(mailbox.FolderCounter).CountFolder(folder)
	if err != nil {
		t.Fatalf("count %s: %v", folder, err)
	}
	return c
}

// fill appends n records to a folder through an index of its own, as another
// process writes it.
func fill(t *testing.T, info *mailbox.UserInfo, folder string, n int) {
	t.Helper()
	ix := New().OpenUser(info)
	defer ix.Close() //nolint:errcheck
	f, err := ix.OpenFolder(folder, 7)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		uid, err := ix.AllocateUID(f.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := ix.AppendMessage(f.ID, &mailbox.MessageMeta{UID: uid, Size: 10, VSize: 10}); err != nil {
			t.Fatal(err)
		}
	}
}

func fromDisk() float64 { return testutil.ToFloat64(metricOpenedFromDisk) }

// A user's index kept after the last handle serves the next one: no folder is
// read from disk again. With no idle time it is closed, and every folder is.
func TestAKeptIndexOpensNoFolderFromDiskAgain(t *testing.T) {
	for _, tc := range []struct {
		timeout time.Duration
		again   float64
	}{{time.Minute, 0}, {0, 2}} {
		info := keepUser(t.TempDir(), "u1@example.com")
		fill(t, info, "INBOX", 2)
		fill(t, info, "Sent", 1)
		b := newKept(KeepIdle{Timeout: tc.timeout, Users: 10, Folders: 100})
		h := b.OpenUser(info)
		countOf(t, h, "INBOX")
		countOf(t, h, "Sent")
		h.Close() //nolint:errcheck
		before := fromDisk()
		h = b.OpenUser(info)
		if c := countOf(t, h, "INBOX"); c.Messages != 2 {
			t.Errorf("timeout %s: INBOX counts %d, want 2", tc.timeout, c.Messages)
		}
		countOf(t, h, "Sent")
		h.Close() //nolint:errcheck
		if got := fromDisk() - before; got != tc.again {
			t.Errorf("timeout %s: the second open read %v folders from disk, want %v", tc.timeout, got, tc.again)
		}
	}
}

// What another process does to a folder while the index is kept is what the
// next open sees: a delivery appended, a folder deleted, a folder renamed.
func TestAKeptIndexSeesWhatOthersDidMeanwhile(t *testing.T) {
	info := keepUser(t.TempDir(), "u1@example.com")
	fill(t, info, "INBOX", 2)
	fill(t, info, "Sent", 3)
	fill(t, info, "Drafts", 1)
	b := newKept(KeepIdle{Timeout: time.Minute, Users: 10, Folders: 100})
	h := b.OpenUser(info)
	for _, f := range []string{"INBOX", "Sent", "Drafts"} {
		countOf(t, h, f)
	}
	h.Close() //nolint:errcheck

	fill(t, info, "INBOX", 4)
	other := New().OpenUser(info)
	if err := other.DeleteFolder("Sent"); err != nil {
		t.Fatal(err)
	}
	if err := other.RenameFolder("Drafts", "Old"); err != nil {
		t.Fatal(err)
	}
	other.Close() //nolint:errcheck

	h = b.OpenUser(info)
	defer h.Close() //nolint:errcheck
	for _, tc := range []struct {
		folder string
		want   uint32
	}{{"INBOX", 6}, {"Sent", 0}, {"Drafts", 0}, {"Old", 1}} {
		if c := countOf(t, h, tc.folder); c.Messages != tc.want {
			t.Errorf("%s counts %d, want %d", tc.folder, c.Messages, tc.want)
		}
	}
}

// A home removed and made again between two deliveries is counted as it is
// now, not as the kept index last saw it.
func TestAKeptIndexCountsAHomeMadeAgain(t *testing.T) {
	home := t.TempDir()
	info := keepUser(home, "u1@example.com")
	fill(t, info, "INBOX", 5)
	fill(t, info, "Sent", 2)
	b := newKept(KeepIdle{Timeout: time.Minute, Users: 10, Folders: 100})
	h := b.OpenUser(info)
	countOf(t, h, "INBOX")
	countOf(t, h, "Sent")
	h.Close() //nolint:errcheck

	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	fill(t, info, "INBOX", 1)

	h = b.OpenUser(info)
	defer h.Close() //nolint:errcheck
	if c := countOf(t, h, "INBOX"); c.Messages != 1 {
		t.Errorf("INBOX of the new home counts %d, want 1", c.Messages)
	}
	if c := countOf(t, h, "Sent"); c.Messages != 0 {
		t.Errorf("Sent, not in the new home, counts %d, want 0", c.Messages)
	}
}

// A kept index is closed at its idle time, and over either bound oldest first.
func TestAKeptIndexIsClosedByEachBound(t *testing.T) {
	closed := func(reason string) float64 { return testutil.ToFloat64(metricKeptUsers.WithLabelValues(reason)) }
	open := func(t *testing.T, b *keptBackend, info *mailbox.UserInfo, folders ...string) {
		t.Helper()
		h := b.OpenUser(info)
		for _, f := range folders {
			countOf(t, h, f)
		}
		h.Close() //nolint:errcheck
	}
	kept := func(b *keptBackend, info *mailbox.UserInfo) bool {
		b.usersMu.Lock()
		defer b.usersMu.Unlock()
		_, ok := b.users[cacheKey(info)]
		return ok
	}
	home := t.TempDir()
	u1, u2 := keepUser(home+"/1", "u1@example.com"), keepUser(home+"/2", "u2@example.com")

	t.Run("idle time", func(t *testing.T) {
		b := newKept(KeepIdle{Timeout: time.Minute, Users: 10, Folders: 100})
		before := closed("closed_timeout")
		open(t, b, u1, "INBOX")
		b.clock = b.clock.Add(59 * time.Second)
		b.fire()
		if !kept(b, u1) {
			t.Fatal("closed before its idle time")
		}
		b.clock = b.clock.Add(time.Second)
		b.fire()
		if kept(b, u1) || closed("closed_timeout")-before != 1 {
			t.Error("not closed at its idle time")
		}
	})
	t.Run("users", func(t *testing.T) {
		b := newKept(KeepIdle{Timeout: time.Minute, Users: 1, Folders: 100})
		before := closed("closed_users")
		open(t, b, u1, "INBOX")
		open(t, b, u2, "INBOX")
		if kept(b, u1) || !kept(b, u2) || closed("closed_users")-before != 1 {
			t.Error("the older of two users over a bound of one is not the one closed")
		}
	})
	t.Run("folders", func(t *testing.T) {
		b := newKept(KeepIdle{Timeout: time.Minute, Users: 10, Folders: 2})
		before := closed("closed_folders")
		open(t, b, u1, "INBOX")
		open(t, b, u2, "INBOX", "Sent")
		if kept(b, u1) || !kept(b, u2) || closed("closed_folders")-before != 1 {
			t.Error("three folders over a bound of two did not close the older user")
		}
	})
	t.Run("stop", func(t *testing.T) {
		b := newKept(KeepIdle{Timeout: time.Minute, Users: 10, Folders: 100})
		open(t, b, u1, "INBOX")
		b.CloseIdle()
		if kept(b, u1) {
			t.Error("CloseIdle left a kept index")
		}
	})
}

// An index taken back at the moment its idle time closes it: either the
// handle gets the kept index, or a new one; never a closed one. Run with -race.
func TestAKeptIndexTakenBackWhileItCloses(t *testing.T) {
	info := keepUser(t.TempDir(), "u1@example.com")
	fill(t, info, "INBOX", 1)
	b := New(WithKeepIdle(KeepIdle{Timeout: time.Millisecond, Users: 10, Folders: 100}))
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				h := b.OpenUser(info)
				c, err := h.(mailbox.FolderCounter).CountFolder("INBOX")
				if err != nil || c.Messages != 1 {
					t.Errorf("count through a handle taken back: %d, %v", c.Messages, err)
				}
				h.Close() //nolint:errcheck
				if i%10 == 0 {
					time.Sleep(2 * time.Millisecond)
				}
			}
		}()
	}
	wg.Wait()
	b.CloseIdle()
}

// An index taken back is held, and nothing that closes idle ones touches it:
// not its idle time, not a bound another user's index crosses.
func TestAHeldIndexIsNeverClosedAsIdle(t *testing.T) {
	home := t.TempDir()
	u1, u2 := keepUser(home+"/1", "u1@example.com"), keepUser(home+"/2", "u2@example.com")
	fill(t, u1, "INBOX", 3)
	b := newKept(KeepIdle{Timeout: time.Minute, Users: 1, Folders: 100})
	h := b.OpenUser(u1)
	countOf(t, h, "INBOX")
	h.Close() //nolint:errcheck
	held := b.OpenUser(u1)
	defer held.Close() //nolint:errcheck

	b.clock = b.clock.Add(2 * time.Minute)
	if b.fire != nil {
		b.fire()
	}
	other := b.OpenUser(u2)
	countOf(t, other, "INBOX")
	other.Close() //nolint:errcheck

	if c := countOf(t, held, "INBOX"); c.Messages != 3 {
		t.Errorf("the held index counts %d, want 3", c.Messages)
	}
	b.usersMu.Lock()
	ref := b.users[cacheKey(u1)]
	b.usersMu.Unlock()
	if ref == nil || ref.idle != nil || ref.refs != 1 {
		t.Errorf("the held index left the cache or is listed idle: %+v", ref)
	}
}
