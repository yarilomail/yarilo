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
