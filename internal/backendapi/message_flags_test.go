package backendapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type flagsAnswer struct {
	Mailbox string `json:"mailbox"`
	GUID    string `json:"mailbox-guid"`
	Changed int    `json:"changed"`
	Error   string `json:"error"`
}

func (f *saveFixture) setFlags(t *testing.T, op string, flags []string, query string) (int, []flagsAnswer, string) {
	t.Helper()
	code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/message/flags", "",
		map[string]any{"user": newUser, "op": op, "flags": flags, "query": query})
	if code != http.StatusOK {
		return code, nil, string(data)
	}
	var lines []flagsAnswer
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var l flagsAnswer
		if err := dec.Decode(&l); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("answer %q: %v", data, err)
			}
			break
		}
		lines = append(lines, l)
	}
	return code, lines, string(data)
}

// flagged is each message of folder as "subject:flags:keywords", from the
// index, and the store's name for it.
func flagged(t *testing.T, f *saveFixture, folder string) (string, []string, []*mailbox.MessageMeta) {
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
	subjects, _ := held(t, f, f.info, folder)
	var out, names []string
	for i, m := range metas {
		fl, kw := slices.Clone(m.Flags), slices.Clone(m.Keywords)
		slices.Sort(fl)
		slices.Sort(kw)
		out = append(out, fmt.Sprintf("%s:%s:%s", subjects[i], strings.Join(fl, " "), strings.Join(kw, " ")))
		name, _ := box.MessagePath(folder, m)
		names = append(names, name)
	}
	return strings.Join(out, ","), names, metas
}

// add, remove and replace change the matches of every folder and nothing
// else, in the index and, on maildir, in the file name; replace with system
// flags only clears the keywords. Each change moves the message's modseq.
func TestMessageFlagsByQuery(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := expungeFixture(t, driver)
			_, _, before := flagged(t, f, "Archive")
			code, lines, raw := f.setFlags(t, "add", []string{`\Flagged`, "$Label1"}, "MAILBOX * SUBJECT purge")
			if code != http.StatusOK || len(lines) != 3 {
				t.Fatalf("add: %d %s", code, raw)
			}
			for _, l := range lines {
				if l.Changed != 1 || l.Error != "" || l.GUID == "" {
					t.Errorf("line %+v, want one changed", l)
				}
			}
			got, names, after := flagged(t, f, "INBOX")
			if got != `keep::,purge:\Flagged:$Label1` {
				t.Errorf("INBOX after add: %s", got)
			}
			if got, _, _ := flagged(t, f, "Archive/Old"); got != `purge:\Flagged:$Label1` {
				t.Errorf("Archive/Old after add: %s", got)
			}
			if driver == "maildir" && !strings.Contains(names[1], ":2,F") {
				t.Errorf("the maildir name %q does not carry \\Flagged", names[1])
			}
			_, _, archived := flagged(t, f, "Archive")
			if archived[0].ModSeq <= before[0].ModSeq {
				t.Errorf("modseq %d after the change, %d before", archived[0].ModSeq, before[0].ModSeq)
			}
			_ = after

			if code, _, raw := f.setFlags(t, "remove", []string{"$Label1"}, "MAILBOX INBOX SUBJECT purge"); code != http.StatusOK {
				t.Fatalf("remove: %d %s", code, raw)
			}
			if got, _, _ := flagged(t, f, "INBOX"); got != `keep::,purge:\Flagged:` {
				t.Errorf("INBOX after remove: %s", got)
			}
			if code, _, raw := f.setFlags(t, "add", []string{"$Label2"}, "MAILBOX Archive ALL"); code != http.StatusOK {
				t.Fatalf("add a keyword: %d %s", code, raw)
			}
			if code, _, raw := f.setFlags(t, "replace", []string{`\Seen`}, "MAILBOX Archive ALL"); code != http.StatusOK {
				t.Fatalf("replace: %d %s", code, raw)
			}
			if got, _, _ := flagged(t, f, "Archive"); got != `purge:\Seen:` {
				t.Errorf("Archive after replace with a system flag only: %s, want the keywords cleared", got)
			}
		})
	}
}

// What STORE refuses is refused, and nothing changes.
func TestMessageFlagsRefusals(t *testing.T) {
	f := expungeFixture(t, "maildir")
	for _, tc := range []struct {
		op    string
		flags []string
		query string
		want  int
	}{
		{"add", []string{`\Recent`}, "ALL", http.StatusBadRequest},
		{"add", []string{`\Bogus`}, "ALL", http.StatusBadRequest},
		{"add", []string{"a b"}, "ALL", http.StatusBadRequest},
		{"add", []string{"a(b"}, "ALL", http.StatusBadRequest},
		{"toggle", []string{`\Seen`}, "ALL", http.StatusBadRequest},
		{"add", nil, "ALL", http.StatusBadRequest},
		{"add", []string{`\Seen`}, "ALL (", http.StatusBadRequest},
	} {
		if code, _, raw := f.setFlags(t, tc.op, tc.flags, tc.query); code != tc.want {
			t.Errorf("%s %v %q: %d %s, want %d", tc.op, tc.flags, tc.query, code, raw, tc.want)
		}
	}
	code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/message/flags", "",
		map[string]any{"user": "nobody@example.com", "op": "add", "flags": []string{`\Seen`}, "query": "ALL"})
	if code != http.StatusNotFound {
		t.Errorf("unknown user: %d %s, want 404", code, data)
	}
	if got, _, _ := flagged(t, f, "INBOX"); got != "keep::,purge::" {
		t.Errorf("a refused request changed INBOX: %s", got)
	}
}

// A folder that fails is its line, and the other folders are changed.
func TestMessageFlagsGoesOnPastAFolderThatFails(t *testing.T) {
	f := expungeFixture(t, "sdbox")
	old := flagsFolderFault
	flagsFolderFault = func(name string) error {
		if name == "Archive" {
			return errors.New("injected")
		}
		return nil
	}
	t.Cleanup(func() { flagsFolderFault = old })
	code, lines, raw := f.setFlags(t, "add", []string{`\Seen`}, "MAILBOX * SUBJECT purge")
	if code != http.StatusOK || len(lines) != 3 {
		t.Fatalf("flags: %d %s", code, raw)
	}
	for _, l := range lines {
		failed := l.Mailbox == "Archive"
		if failed != strings.Contains(l.Error, "injected") || (!failed && l.Changed != 1) {
			t.Errorf("line %+v", l)
		}
	}
	if got, _, _ := flagged(t, f, "Archive/Old"); got != `purge:\Seen:` {
		t.Errorf("Archive/Old after a failed Archive: %s", got)
	}
}

// Sessions with the folder open hear the change as another session's STORE.
func TestMessageFlagsAnnouncesTheChange(t *testing.T) {
	f := expungeFixture(t, "maildir")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := f.locker.Subscribe(ctx, locks.MailboxKey(newUser, "INBOX"))
	if err != nil {
		t.Fatal(err)
	}
	if code, _, raw := f.setFlags(t, "add", []string{`\Seen`}, "MAILBOX INBOX ALL"); code != http.StatusOK {
		t.Fatalf("flags: %d %s", code, raw)
	}
	for {
		select {
		case ev := <-ch:
			if ev.Type == locks.EventChanged {
				return
			}
		case <-ctx.Done():
			t.Fatal("no change notice on INBOX")
		}
	}
}

// One folder's change is one transaction, under the folder's journal lock,
// which has no TTL to outlive: a change four mail-lock TTLs long keeps a
// second change of the folder waiting until it ends, and neither is lost.
func TestMessageFlagsHoldsTheFolderPastTheLockTTL(t *testing.T) {
	for _, driver := range []string{"sdbox", "maildir"} {
		t.Run(driver, func(t *testing.T) {
			locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL = 300 * time.Millisecond })
			ttl := locktimes.Get().MailTTL
			cf := newCreateFixture(t, driver, lockstest.WarmServer(t)())
			if driver == "sdbox" {
				cf.mb = dboxv2.New(dboxv2.WithLocker(lockstest.WarmServer(t)()))
			}
			f := fillExpungeFixture(t, newSaveFixtureOn(t, cf, nil))
			held := make(chan struct{})
			var once sync.Once
			var mu sync.Mutex
			var pauseEnd time.Time
			t.Cleanup(file.SetTestInFlagCommit(func() {
				first := false
				once.Do(func() { first = true; close(held) })
				if first {
					time.Sleep(4 * ttl)
					mu.Lock()
					pauseEnd = time.Now()
					mu.Unlock()
				}
			}))
			done := make(chan []flagsAnswer, 1)
			go func() {
				_, lines, _ := f.setFlags(t, "add", []string{"$First"}, "MAILBOX INBOX ALL")
				done <- lines
			}()
			select {
			case <-held:
			case <-time.After(10 * time.Second):
				t.Fatal("the change never reached its commit")
			}
			start := time.Now()
			_, second, raw := f.setFlags(t, "add", []string{"$Second"}, "MAILBOX INBOX ALL")
			secondEnd := time.Now()
			first := <-done
			if len(first) != 1 || first[0].Changed != 2 || len(second) != 1 || second[0].Changed != 2 {
				t.Fatalf("first %+v, second %s", first, raw)
			}
			mu.Lock()
			defer mu.Unlock()
			t.Logf("from the hold's start: the first change left its pause at %v, the second ended at %v", pauseEnd.Sub(start), secondEnd.Sub(start))
			if pauseEnd.Sub(start) < 3*ttl {
				t.Fatalf("the hold lasted %v, not past the TTL %v: the test measures nothing", pauseEnd.Sub(start), ttl)
			}
			if secondEnd.Before(pauseEnd) {
				t.Errorf("the second change ended %v before the first left its commit", pauseEnd.Sub(secondEnd))
			}
			if got, _, _ := flagged(t, f, "INBOX"); got != "keep::$First $Second,purge::$First $Second" {
				t.Errorf("INBOX holds %s, want both changes on both messages", got)
			}
		})
	}
}
