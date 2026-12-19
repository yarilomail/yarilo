package backendapi

import (
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// nameHoldsIndex reports, per message of folder, whether its maildir name
// already carries the set its record holds: writing that set again renames
// nothing.
func nameHoldsIndex(t *testing.T, f *saveFixture, folder string) bool {
	t.Helper()
	store := f.mb.OpenUser(f.info)
	defer store.Close() //nolint:errcheck
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	box := mailboxbase.Open(store, idx)
	fo, err := box.Folder(folder, 0)
	if err != nil {
		t.Fatal(err)
	}
	metas, err := box.Messages(fo.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		t.Fatal(err)
	}
	ok := true
	for _, m := range metas {
		name, err := box.MessagePath(folder, m)
		if err != nil {
			t.Fatal(err)
		}
		res := box.WriteFlags(fo, folder, []mailbox.FlagWrite{{UID: m.UID, Filename: name, Flags: m.Flags, Keywords: m.Keywords}})
		if len(res) != 1 || res[0].Err != nil || res[0].Filename != name {
			t.Errorf("uid %d: the name %q does not carry the record's %v %v (rewrite gave %+v)", m.UID, name, m.Flags, m.Keywords, res)
			ok = false
		}
	}
	return ok
}

// Two changes of one maildir message commit in order; whichever reaches
// storage first, the name and the index end with the later commit's set, and
// a maildir sync keeps it. reversed puts the second writer's storage write
// before the first's.
func TestMessageFlagsStorageWritesFollowTheCommits(t *testing.T) {
	type change struct {
		op    string
		flags []string
	}
	for _, tc := range []struct {
		name          string
		first, second change
		want          string
	}{
		{"add and add", change{"add", []string{"$First"}}, change{"add", []string{"$Second"}}, "purge::$First $Second"},
		{"add and remove", change{"add", []string{"$First"}}, change{"remove", []string{"$First"}}, "purge::"},
		{"add against replace", change{"add", []string{"$First"}}, change{"replace", []string{"$Second"}}, "purge::$Second"},
	} {
		for _, reversed := range []bool{false, true} {
			order := "in order"
			if reversed {
				order = "reversed"
			}
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				f := newSaveFixture(t, "maildir")
				if code, a := f.save(t, url.Values{}, "Subject: purge\r\n\r\np\r\n"); code != http.StatusOK {
					t.Fatalf("save: %d %+v", code, a)
				}
				if reversed {
					atWrite, release := make(chan struct{}), make(chan struct{})
					var once sync.Once
					t.Cleanup(mailboxbase.SetTestBeforeFlagStoreWrite(func(string) {
						first := false
						once.Do(func() { first = true })
						if first {
							close(atWrite)
							<-release
						}
					}))
					done := make(chan int, 1)
					go func() {
						code, _, _ := f.setFlags(t, tc.first.op, tc.first.flags, "MAILBOX INBOX ALL")
						done <- code
					}()
					select {
					case <-atWrite:
					case <-time.After(10 * time.Second):
						t.Fatal("the first change never reached its storage write")
					}
					if code, _, raw := f.setFlags(t, tc.second.op, tc.second.flags, "MAILBOX INBOX ALL"); code != http.StatusOK {
						t.Fatalf("second: %d %s", code, raw)
					}
					close(release)
					if code := <-done; code != http.StatusOK {
						t.Fatalf("first: %d", code)
					}
				} else {
					for _, c := range []change{tc.first, tc.second} {
						if code, _, raw := f.setFlags(t, c.op, c.flags, "MAILBOX INBOX ALL"); code != http.StatusOK {
							t.Fatalf("%s: %d %s", c.op, code, raw)
						}
					}
				}
				nameHoldsIndex(t, f, "INBOX")
				if got, _, _ := flagged(t, f, "INBOX"); got != tc.want {
					t.Errorf("INBOX holds %s after a sync, want %s", got, tc.want)
				}
			})
		}
	}
}

// syncNow opens the folder as a new session does, which syncs it: a name
// older than a clean record would be adopted here.
func syncNow(t *testing.T, f *saveFixture) string {
	t.Helper()
	got, _, _ := flagged(t, f, "INBOX")
	return got
}

// The reviewer's five steps: A commits $First and is in its write when B
// commits $Second; A's write and its clear of the mark land first, a sync
// runs before B writes, and B writes last. Reading, renaming and clearing
// are one hold, so B's commit waits for A's and marks the record dirty
// again: the sync keeps the index, and both flags end in the name and the
// index.
func TestMessageFlagsASyncBetweenTwoWritersKeepsTheLaterChange(t *testing.T) {
	f := newSaveFixture(t, "maildir")
	if code, a := f.save(t, url.Values{}, "Subject: purge\r\n\r\np\r\n"); code != http.StatusOK {
		t.Fatalf("save: %d %+v", code, a)
	}
	aIn, aGo := make(chan struct{}), make(chan struct{})
	var inOnce sync.Once
	t.Cleanup(mailboxbase.SetTestInFlagStoreWrite(func(string) {
		first := false
		inOnce.Do(func() { first = true })
		if first {
			close(aIn)
			<-aGo
		}
	}))
	bAt, bGo := make(chan struct{}), make(chan struct{})
	var entries int
	var mu sync.Mutex
	t.Cleanup(mailboxbase.SetTestBeforeFlagStoreWrite(func(string) {
		mu.Lock()
		entries++
		n := entries
		mu.Unlock()
		if n == 2 {
			close(bAt)
			<-bGo
		}
	}))
	aDone := make(chan int, 1)
	go func() {
		code, _, _ := f.setFlags(t, "add", []string{"$First"}, "MAILBOX INBOX ALL")
		aDone <- code
	}()
	select {
	case <-aIn:
	case <-time.After(10 * time.Second):
		t.Fatal("A never reached its write")
	}
	bDone := make(chan int, 1)
	go func() {
		code, _, _ := f.setFlags(t, "add", []string{"$Second"}, "MAILBOX INBOX ALL")
		bDone <- code
	}()
	// B's commit waits for A's hold; it cannot land before A's clear.
	select {
	case <-bAt:
		t.Fatal("B committed and reached its write while A held the folder")
	case <-time.After(300 * time.Millisecond):
	}
	close(aGo)
	if code := <-aDone; code != http.StatusOK {
		t.Fatalf("A: %d", code)
	}
	select {
	case <-bAt:
	case <-time.After(10 * time.Second):
		t.Fatal("B never reached its write")
	}
	if got := syncNow(t, f); got != "purge::$First $Second" {
		t.Errorf("a sync between the writes left INBOX %s, want both", got)
	}
	close(bGo)
	if code := <-bDone; code != http.StatusOK {
		t.Fatalf("B: %d", code)
	}
	nameHoldsIndex(t, f, "INBOX")
	if got := syncNow(t, f); got != "purge::$First $Second" {
		t.Errorf("INBOX holds %s, want both", got)
	}
}

// Reversed: B commits and writes while A, committed first, waits before its
// write; a sync lands between the two writes, and A writes last.
func TestMessageFlagsASyncBetweenReversedWritesKeepsTheLaterChange(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second []string
		secondOp      string
		want          string
	}{
		{"add and add", []string{"$First"}, []string{"$Second"}, "add", "purge::$First $Second"},
		{"add against replace", []string{"$First"}, []string{"$Second"}, "replace", "purge::$Second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSaveFixture(t, "maildir")
			if code, a := f.save(t, url.Values{}, "Subject: purge\r\n\r\np\r\n"); code != http.StatusOK {
				t.Fatalf("save: %d %+v", code, a)
			}
			atWrite, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			t.Cleanup(mailboxbase.SetTestBeforeFlagStoreWrite(func(string) {
				first := false
				once.Do(func() { first = true })
				if first {
					close(atWrite)
					<-release
				}
			}))
			done := make(chan int, 1)
			go func() {
				code, _, _ := f.setFlags(t, "add", tc.first, "MAILBOX INBOX ALL")
				done <- code
			}()
			select {
			case <-atWrite:
			case <-time.After(10 * time.Second):
				t.Fatal("A never reached its write")
			}
			if code, _, raw := f.setFlags(t, tc.secondOp, tc.second, "MAILBOX INBOX ALL"); code != http.StatusOK {
				t.Fatalf("B: %d %s", code, raw)
			}
			if got := syncNow(t, f); got != tc.want {
				t.Errorf("a sync between the writes left INBOX %s, want %s", got, tc.want)
			}
			close(release)
			if code := <-done; code != http.StatusOK {
				t.Fatalf("A: %d", code)
			}
			nameHoldsIndex(t, f, "INBOX")
			if got := syncNow(t, f); got != tc.want {
				t.Errorf("INBOX holds %s, want %s", got, tc.want)
			}
		})
	}
}
