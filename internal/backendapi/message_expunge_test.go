package backendapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/userstate/subs"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// expungeFixture holds two messages in INBOX, one in Archive and one in
// Archive/Old, on driver; rules are the user's quota rules.
func expungeFixture(t *testing.T, driver string, rules ...string) *saveFixture {
	t.Helper()
	return fillExpungeFixture(t, newSaveFixture(t, driver, rules...))
}

func fillExpungeFixture(t *testing.T, f *saveFixture) *saveFixture {
	t.Helper()
	for _, m := range []struct{ folder, raw string }{
		{"INBOX", "From: a@example.com\r\nSubject: keep\r\n\r\nk\r\n"},
		{"INBOX", "From: b@example.com\r\nSubject: purge\r\n\r\np\r\n"},
		{"Archive", "From: b@example.com\r\nSubject: purge\r\n\r\np\r\n"},
		{"Archive/Old", "From: b@example.com\r\nSubject: purge\r\n\r\np\r\n"},
	} {
		if m.folder != "INBOX" {
			if code, body := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/create", "", map[string]any{"user": newUser, "folder": m.folder}); code != http.StatusOK && !strings.Contains(string(body), "exists") {
				t.Fatalf("create %s: %d %s", m.folder, code, body)
			}
		}
		if code, a := f.save(t, url.Values{"folder": {m.folder}}, m.raw); code != http.StatusOK {
			t.Fatalf("save into %s: %d %+v", m.folder, code, a)
		}
	}
	return f
}

type expungeAnswer struct {
	Mailbox  string `json:"mailbox"`
	GUID     string `json:"mailbox-guid"`
	Expunged int    `json:"expunged"`
	Failed   int    `json:"failed"`
	Deleted  bool   `json:"deleted"`
	Error    string `json:"error"`
}

func (f *saveFixture) expunge(t *testing.T, query string, deleteEmpty bool) (int, []expungeAnswer, string) {
	t.Helper()
	code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/message/expunge", "",
		map[string]any{"user": newUser, "query": query, "delete_empty_folder": deleteEmpty})
	if code != http.StatusOK {
		return code, nil, string(data)
	}
	var lines []expungeAnswer
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var l expungeAnswer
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

func subjects(t *testing.T, f *saveFixture, folder string) string {
	t.Helper()
	_, bodies := f.messages(t, folder)
	var out []string
	for _, b := range bodies {
		for _, l := range strings.Split(b, "\r\n") {
			if s, ok := strings.CutPrefix(l, "Subject: "); ok {
				out = append(out, s)
			}
		}
	}
	return strings.Join(out, ",")
}

// The matches go whatever their flags, a folder at a time, each answered as
// it is done; what does not match stays, and the index retracts each one.
func TestMessageExpungeByQuery(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := expungeFixture(t, driver)
			code, lines, raw := f.expunge(t, "MAILBOX * SUBJECT purge", false)
			if code != http.StatusOK {
				t.Fatalf("expunge: %d %s", code, raw)
			}
			var got []string
			for _, l := range lines {
				if l.Error != "" || l.Failed != 0 || l.Deleted || len(l.GUID) != 32 {
					t.Errorf("line %+v", l)
				}
				got = append(got, l.Mailbox+":"+string(rune('0'+l.Expunged)))
			}
			if strings.Join(got, " ") != "INBOX:1 Archive:1 Archive/Old:1" {
				t.Errorf("lines %v, want one per folder in walk order", got)
			}
			if s := subjects(t, f, "INBOX"); s != "keep" {
				t.Errorf("INBOX holds %q, want the message that did not match", s)
			}
			for _, folder := range []string{"Archive", "Archive/Old"} {
				if s := subjects(t, f, folder); s != "" {
					t.Errorf("%s holds %q after the expunge", folder, s)
				}
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				f.fts.mu.Lock()
				n := len(f.fts.expunges)
				f.fts.mu.Unlock()
				if n == 3 || time.Now().After(deadline) {
					if n != 3 {
						t.Errorf("the index was told of %d expunges, want 3", n)
					}
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

// What the expunge removed leaves the quota, as a client's expunge does: a
// save the quota refused before fits after.
func TestMessageExpungeGivesTheQuotaBack(t *testing.T) {
	f := newSaveFixture(t, "maildir", "*:bytes=200")
	if code, a := f.save(t, url.Values{}, saveBody+strings.Repeat("x", 80)); code != http.StatusOK {
		t.Fatalf("first save: %d %q", code, a.Error)
	}
	if code, a := f.save(t, url.Values{}, saveBody+strings.Repeat("y", 80)); code != http.StatusInsufficientStorage {
		t.Fatalf("second save before the expunge: %d %q, want 507", code, a.Error)
	}
	if code, lines, raw := f.expunge(t, "MAILBOX INBOX ALL", false); code != http.StatusOK || len(lines) != 1 || lines[0].Expunged != 1 {
		t.Fatalf("expunge: %d %s", code, raw)
	}
	if code, a := f.save(t, url.Values{}, saveBody+strings.Repeat("y", 80)); code != http.StatusOK {
		t.Errorf("save after the expunge: %d %q, want the room it gave back", code, a.Error)
	}
}

// The reference's two refusals, with MAILBOX-GUID a folder term as MAILBOX is.
func TestMessageExpungeRefusesAQueryThatNamesNoFolder(t *testing.T) {
	f := expungeFixture(t, "maildir")
	for _, q := range []string{"SUBJECT purge", "MAILBOX INBOX", "MAILBOX Archive OR SUBJECT purge",
		"MAILBOX-GUID 0123456789abcdef0123456789abcdef", "MAILBOX INBOX OLDESTONLY", "NOT MAILBOX INBOX SUBJECT purge"} {
		if code, _, raw := f.expunge(t, q, false); code != http.StatusBadRequest {
			t.Errorf("%q: %d %s, want 400", q, code, raw)
		}
	}
	if n, _ := f.messages(t, "INBOX"); len(n) != 2 {
		t.Errorf("a refused query removed something: INBOX holds %d", len(n))
	}
	if code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/message/expunge", "", map[string]any{"user": newUser, "query": "MAILBOX INBOX ("}); code != http.StatusBadRequest {
		t.Errorf("a query that does not parse: %d %s, want 400", code, data)
	}
	if code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/message/expunge", "", map[string]any{"user": "nobody@example.com", "query": "MAILBOX INBOX ALL"}); code != http.StatusNotFound {
		t.Errorf("a user the userdb does not know: %d %s, want 404", code, data)
	}
}

// -d deletes and unsubscribes a folder it empties; one with a message left,
// and INBOX, stay, and neither is an error.
func TestMessageExpungeDeletesTheFoldersItEmpties(t *testing.T) {
	f := expungeFixture(t, "sdbox")
	st := subs.New(mailbox.ControlRoot(f.info), "subscriptions", newUser, "", nil)
	for _, name := range []string{"Archive", "Archive/Old"} {
		if err := st.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	code, lines, raw := f.expunge(t, "MAILBOX * SUBJECT purge", true)
	if code != http.StatusOK {
		t.Fatalf("expunge: %d %s", code, raw)
	}
	deleted := map[string]bool{}
	for _, l := range lines {
		if l.Error != "" {
			t.Errorf("line %+v", l)
		}
		deleted[l.Mailbox] = l.Deleted
	}
	if deleted["INBOX"] || !deleted["Archive"] || !deleted["Archive/Old"] {
		t.Errorf("deleted %v, want Archive and Archive/Old, never INBOX", deleted)
	}
	_, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/list", "", map[string]any{"user": newUser})
	if strings.Contains(string(data), "Archive/Old") {
		t.Errorf("Archive/Old is still listed: %s", data)
	}
	if !strings.Contains(string(data), "INBOX") {
		t.Errorf("INBOX went: %s", data)
	}
	left, err := subs.New(mailbox.ControlRoot(f.info), "subscriptions", newUser, "", nil).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := left["Archive/Old"]; ok {
		t.Errorf("Archive/Old is still subscribed: %v", left)
	}
	if _, ok := left["Archive"]; ok {
		t.Errorf("Archive is still subscribed: %v", left)
	}
}

// A folder that fails is its own line and the walk goes on to the next one.
func TestMessageExpungeGoesOnPastAFailedFolder(t *testing.T) {
	f := expungeFixture(t, "maildir")
	failing := expungeFolderFault
	expungeFolderFault = func(name string) error {
		if name == "Archive" {
			return errors.New("injected")
		}
		return nil
	}
	t.Cleanup(func() { expungeFolderFault = failing })
	_, lines, raw := f.expunge(t, "MAILBOX * SUBJECT purge", false)
	var got []string
	for _, l := range lines {
		s := l.Mailbox
		if l.Error != "" {
			s += "!"
		}
		got = append(got, s)
	}
	if strings.Join(got, " ") != "INBOX Archive! Archive/Old" {
		t.Errorf("lines %v (%s)", got, raw)
	}
	if s := subjects(t, f, "Archive/Old"); s != "" {
		t.Errorf("the folder after the failed one was not expunged: %q", s)
	}
}

// An expunge whose removal outlives the folder lock's TTL keeps a second
// expunge of the folder out until it ends, and a delivery during it is kept.
// On sdbox a delivery takes no folder hold: it writes a new file and takes its
// uid in the index's cycle, so the one that waits is the second holder.
func TestMessageExpungeHoldsTheFolderPastTheLockTTL(t *testing.T) {
	for _, driver := range []string{"sdbox", "maildir"} {
		t.Run(driver, func(t *testing.T) { expungeHoldsPastTTL(t, driver) })
	}
}

func expungeHoldsPastTTL(t *testing.T, driver string) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.MailTTL = 300 * time.Millisecond })
	ttl := locktimes.Get().MailTTL
	cf := newCreateFixture(t, driver, lockstest.WarmServer(t)())
	if driver == "sdbox" {
		// As the backend wires it: the folder hold is the lock service's.
		cf.mb = dboxv2.New(dboxv2.WithLocker(lockstest.WarmServer(t)()))
	}
	f := fillExpungeFixture(t, newSaveFixtureOn(t, cf, nil))
	for _, subject := range []string{"purge", "purge", "other"} {
		if code, a := f.save(t, url.Values{"folder": {"Archive"}}, "From: b@example.com\r\nSubject: "+subject+"\r\n\r\np\r\n"); code != http.StatusOK {
			t.Fatalf("save: %d %+v", code, a)
		}
	}
	// Under the first expunge's hold, between its records and bodies or its
	// bodies and records, as the store orders them: four TTLs, once.
	// pauseEnd is when the first expunge, still holding the folder, goes on:
	// a second holder that waited cannot end before it. The first's answer
	// reaches its client later, so its end is no bound for the second's.
	held := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var pauseEnd time.Time
	pause := func() {
		first := false
		once.Do(func() { first = true; close(held) })
		if first {
			time.Sleep(4 * ttl)
			mu.Lock()
			pauseEnd = time.Now()
			mu.Unlock()
		}
	}
	t.Cleanup(mailboxbase.SetTestAfterBodyRemoved(pause))
	t.Cleanup(mailboxbase.SetTestAfterRecordExpunged(pause))
	var firstEnd time.Time
	done := make(chan []expungeAnswer, 1)
	go func() {
		_, lines, _ := f.expunge(t, "MAILBOX Archive SUBJECT purge", false)
		mu.Lock()
		firstEnd = time.Now()
		mu.Unlock()
		done <- lines
	}()
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the expunge never reached its hold")
	}
	start := time.Now()
	if code, a := f.save(t, url.Values{"folder": {"Archive"}}, "From: c@example.com\r\nSubject: late\r\n\r\nl\r\n"); code != http.StatusOK {
		t.Fatalf("delivery during the expunge: %d %+v", code, a)
	}
	_, second, raw := f.expunge(t, "MAILBOX Archive SUBJECT other", false)
	secondEnd := time.Now()
	lines := <-done
	if len(lines) != 1 || lines[0].Expunged != 3 || lines[0].Error != "" {
		t.Fatalf("first expunge %+v, want Archive with its three matches", lines)
	}
	if len(second) != 1 || second[0].Expunged != 1 || second[0].Error != "" {
		t.Fatalf("second expunge %s, want Archive with its one match", raw)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("from the hold's start: the first expunge left its pause at %v and ended at %v, the second ended at %v", pauseEnd.Sub(start), firstEnd.Sub(start), secondEnd.Sub(start))
	if firstEnd.Sub(start) < 3*ttl {
		t.Fatalf("the hold lasted %v, not past the TTL %v: the test measures nothing", firstEnd.Sub(start), ttl)
	}
	if secondEnd.Before(pauseEnd) {
		t.Errorf("the second expunge ended %v before the first left its pause under the hold", pauseEnd.Sub(secondEnd))
	}
	if s := subjects(t, f, "Archive"); s != "late" {
		t.Errorf("Archive holds %q, want the late delivery only", s)
	}
}

// folder/expunge is the protocols' expunge too: what it removed leaves the
// quota and the full-text index.
func TestFolderExpungeTellsTheIndex(t *testing.T) {
	f := newSaveFixture(t, "maildir", "*:bytes=200")
	if code, a := f.save(t, url.Values{}, saveBody+strings.Repeat("x", 80)); code != http.StatusOK {
		t.Fatalf("first save: %d %q", code, a.Error)
	}
	metas, _ := f.messages(t, "INBOX")
	idx := file.New().OpenUser(f.info)
	fo, err := idx.OpenFolder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := idx.Begin(fo.ID)
	if err != nil {
		t.Fatal(err)
	}
	tx.UpdateFlags(metas[0].UID, mailbox.FlagsUpdate{Flags: []string{`\Deleted`}, Mode: mailbox.FlagsAdd})
	if _, err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = idx.Close()
	if code, body := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/expunge", "", map[string]any{"user": newUser, "folder": "INBOX"}); code != http.StatusOK {
		t.Fatalf("folder/expunge: %d %s", code, body)
	}
	if code, a := f.save(t, url.Values{}, saveBody+strings.Repeat("y", 80)); code != http.StatusOK {
		t.Errorf("save after folder/expunge: %d %q, want the room it gave back", code, a.Error)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.fts.mu.Lock()
		n := len(f.fts.expunges)
		f.fts.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the index was told of %d expunges, want 1", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// emitsRecorder records the events emitted through it.
type emitsRecorder struct {
	locks.Locker
	mu  sync.Mutex
	got []string
}

func (e *emitsRecorder) Emit(ctx context.Context, resource string, t locks.EventType, payload string) error {
	e.mu.Lock()
	e.got = append(e.got, resource+" "+string(t)+" "+payload)
	e.mu.Unlock()
	return e.Locker.Emit(ctx, resource, t, payload)
}

// folder/rename wakes IDLE sessions on both names: the old one as emptied,
// the new one as filled.
func TestFolderRenameEmitsOnBothNames(t *testing.T) {
	rec := &emitsRecorder{Locker: lockstest.Server(t)()}
	f := newSaveFixture(t, "maildir")
	f.ts.Close()
	resolver := &mailbox.Resolver{Root: strings.TrimSuffix(f.info.Home, "/example.com/new"), HomeTemplate: "%d/%n"}
	s := New(Options{
		Mailbox: mailbox.Validating(f.mb, mailbox.DefaultNameRules()), Index: file.New(), Resolver: resolver,
		AuthClient: spawnAuthMaster(t, f.udb), Locker: rec,
		Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}},
	})
	f.ts = httptest.NewServer(s.Handler())
	t.Cleanup(f.ts.Close)
	if code, body := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/create", "", map[string]any{"user": newUser, "folder": "Old"}); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	rec.mu.Lock()
	rec.got = nil
	rec.mu.Unlock()
	if code, body := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/rename", "", map[string]any{"user": newUser, "old_folder": "Old", "new_folder": "New"}); code != http.StatusOK {
		t.Fatalf("rename: %d %s", code, body)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	want := map[string]bool{
		locks.MailboxKey(newUser, "Old") + " " + string(locks.EventExpunged) + " ":  false,
		locks.MailboxKey(newUser, "New") + " " + string(locks.EventDelivered) + " ": false,
	}
	for _, g := range rec.got {
		if _, ok := want[g]; ok {
			want[g] = true
		}
	}
	for w, seen := range want {
		if !seen {
			t.Errorf("no %q among the emitted events %q", w, rec.got)
		}
	}
}

// OLDESTONLY stops a folder at its first message that does not match; a
// folder with no match answers no line; -d keeps a folder that still holds a
// message; a save date is read where the query asks for one.
func TestMessageExpungeWalksAsTheQuerySays(t *testing.T) {
	f := expungeFixture(t, "maildir")
	for _, raw := range []string{"From: b@example.com\r\nSubject: purge\r\n\r\np\r\n", "From: a@example.com\r\nSubject: keep\r\n\r\nk\r\n", "From: b@example.com\r\nSubject: purge\r\n\r\np\r\n"} {
		if code, a := f.save(t, url.Values{"folder": {"Archive"}}, raw); code != http.StatusOK {
			t.Fatalf("save: %d %+v", code, a)
		}
	}
	// Archive: purge, purge, keep, purge. The walk stops at keep.
	code, lines, raw := f.expunge(t, "MAILBOX Archive SUBJECT purge OLDESTONLY", true)
	if code != http.StatusOK || len(lines) != 1 || lines[0].Expunged != 2 || lines[0].Deleted {
		t.Fatalf("OLDESTONLY: %d %s, want two expunged and Archive kept", code, raw)
	}
	if s := subjects(t, f, "Archive"); s != "keep,purge" {
		t.Errorf("Archive holds %q after OLDESTONLY", s)
	}
	if code, lines, raw := f.expunge(t, "MAILBOX * SUBJECT nothing-matches", false); code != http.StatusOK || len(lines) != 0 {
		t.Errorf("no match: %d %s, want no line", code, raw)
	}
	code, lines, raw = f.expunge(t, "MAILBOX Archive SAVEDSINCE 1d SUBJECT purge", false)
	if code != http.StatusOK || len(lines) != 1 || lines[0].Expunged != 1 {
		t.Errorf("by save date: %d %s, want the one left", code, raw)
	}
}

// A userdb that does not answer is 503, before anything is read.
func TestMessageExpungeUserdbDown(t *testing.T) {
	f := newSaveFixture(t, "maildir")
	f.ts.Close()
	cl := spawnAuthMaster(t, f.udb)
	if err := cl.Close(); err != nil {
		t.Fatal(err)
	}
	resolver := &mailbox.Resolver{Root: strings.TrimSuffix(f.info.Home, "/example.com/new"), HomeTemplate: "%d/%n"}
	s := New(Options{
		Mailbox: mailbox.Validating(f.mb, mailbox.DefaultNameRules()), Index: file.New(), Resolver: resolver, AuthClient: cl,
		Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}},
	})
	f.ts = httptest.NewServer(s.Handler())
	t.Cleanup(f.ts.Close)
	if code, _, raw := f.expunge(t, "MAILBOX INBOX ALL", false); code != http.StatusServiceUnavailable {
		t.Errorf("userdb down: %d %s, want 503", code, raw)
	}
}

// A message saved between the expunge and the delete keeps the folder and
// itself: -d deletes only a folder that is empty under the save hold, and a
// folder that is not answers deleted false with no error.
func TestMessageExpungeKeepsAFolderAMessageReachedBeforeTheDelete(t *testing.T) {
	for _, driver := range []string{"mdbox", "maildir", "sdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := expungeFixture(t, driver)
			var once sync.Once
			mailops.PauseDeleteForTest(func(folder string) {
				if folder != "Archive/Old" {
					return
				}
				once.Do(func() {
					if code, a := f.save(t, url.Values{"folder": {"Archive/Old"}}, "From: c@example.com\r\nSubject: late\r\n\r\nl\r\n"); code != http.StatusOK {
						t.Errorf("save during the delete: %d %+v", code, a)
					}
				})
			})
			t.Cleanup(func() { mailops.PauseDeleteForTest(nil) })
			code, lines, raw := f.expunge(t, "MAILBOX Archive/Old SUBJECT purge", true)
			if code != http.StatusOK {
				t.Fatalf("expunge: %d %s", code, raw)
			}
			if len(lines) != 1 || lines[0].Mailbox != "Archive/Old" || lines[0].Expunged != 1 || lines[0].Deleted || lines[0].Error != "" {
				t.Fatalf("lines %+v, want Archive/Old expunged 1, not deleted, no error", lines)
			}
			if got := subjects(t, f, "Archive/Old"); got != "late" {
				t.Errorf("Archive/Old holds %q, want the late message", got)
			}
		})
	}
}

// -d deletes an emptied special-use folder as any other but INBOX; a
// configured one is listed as not created, and the next session's open,
// which makes the configured folders, makes it again.
func TestMessageExpungeDeletesAnEmptiedTrashAndASessionMakesItAgain(t *testing.T) {
	ns := config.NamespaceConfig{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true,
		Mailboxes: map[string]config.NamespaceMailboxConfig{"Trash": {Auto: "subscribe", SpecialUse: `\Trash`}}}
	f := newSaveFixtureNS(t, newCreateFixture(t, "sdbox", lockstest.Server(t)()), nil, ns)
	if code, body := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/create", "", map[string]any{"user": newUser, "folder": "Trash"}); code != http.StatusOK {
		t.Fatalf("create Trash: %d %s", code, body)
	}
	if code, a := f.save(t, url.Values{"folder": {"Trash"}}, "From: b@example.com\r\nSubject: purge\r\n\r\np\r\n"); code != http.StatusOK {
		t.Fatalf("save into Trash: %d %+v", code, a)
	}
	code, lines, raw := f.expunge(t, "MAILBOX Trash ALL", true)
	if code != http.StatusOK || len(lines) != 1 || !lines[0].Deleted || lines[0].Error != "" {
		t.Fatalf("expunge: %d %s, want Trash deleted", code, raw)
	}
	var list struct {
		NotCreated []string `json:"not_created"`
	}
	_, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/list", "", map[string]any{"user": newUser})
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	if strings.Join(list.NotCreated, ",") != "Trash" {
		t.Fatalf("after -d: %s, want Trash listed as not created", data)
	}

	store := f.mb.OpenUser(f.info)
	defer store.Close() //nolint:errcheck
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	box := mailboxbase.Open(store, idx, mailboxbase.WithAuto(mailboxbase.Auto{Mailboxes: ns.AutoMailboxes()}))
	entries, err := box.ListFolders()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(mailbox.SelectableNames(entries), "Trash") {
		t.Fatalf("a session's open made %v, want Trash", mailbox.SelectableNames(entries))
	}
	fo, err := idx.OpenFolder("Trash", 0)
	if err != nil {
		t.Fatal(err)
	}
	if fo.Messages != 0 {
		t.Errorf("Trash made again holds %d messages, want 0", fo.Messages)
	}
}
