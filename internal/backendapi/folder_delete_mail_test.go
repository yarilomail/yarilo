package backendapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// ftsSeen records what reached the full-text index.
type ftsSeen struct {
	mu                sync.Mutex
	expunged, dropped int
}

func (f *ftsSeen) DropFolder(string, fts.MailboxRef) error {
	f.mu.Lock()
	f.dropped++
	f.mu.Unlock()
	return nil
}
func (f *ftsSeen) Expunge(string, fts.MailboxRef, uint32, [16]byte) error {
	f.mu.Lock()
	f.expunged++
	f.mu.Unlock()
	return nil
}
func (f *ftsSeen) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.expunged, f.dropped
}
func (f *ftsSeen) Index(string, fts.MailboxRef, uint32, int) error { return nil }
func (f *ftsSeen) Prepend(string, fts.MailboxRef, uint32) error    { return nil }
func (f *ftsSeen) Lookup(string, fts.MailboxRef, fts.Query) (fts.Result, error) {
	return fts.Result{}, nil
}
func (f *ftsSeen) Status(string, fts.MailboxRef) (fts.Status, error) {
	return fts.Status{LastUID: 0, Checksum: 0, Job: fts.JobIdle}, nil
}
func (f *ftsSeen) Rescan(string, fts.MailboxRef) error                   { return nil }
func (f *ftsSeen) RescanUser(string) ([]string, error)                   { return nil, nil }
func (f *ftsSeen) Counts(string) (uint64, uint64, uint64, uint64, error) { return 0, 0, 0, 0, nil }
func (f *ftsSeen) LookupIn(string, []fts.MailboxRef, fts.Query) (fts.SetResult, error) {
	return fts.SetResult{}, nil
}
func (f *ftsSeen) Optimize(string) error { return nil }
func (f *ftsSeen) Close() error          { return nil }

// The backend API's folder delete is a client's: every message removed the
// ordinary way first, so mdbox releases their records and the purge drops
// them, and each leaves the full-text index (#2838).
func TestTheAPIDeleteRemovesTheFoldersMail(t *testing.T) {
	root := t.TempDir()
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	const user = "alice@example.com"
	info, _ := resolver.UserInfo(user, "")
	store := mdbox.New().OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, file.New().OpenUser(info))
	o := mailops.New(mailops.Config{Protocol: "test"}, box, info)
	if err := o.CreateFolder(box, "Gone", "Gone"); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		body := fmt.Sprintf("Subject: %d\r\n\r\n%s\r\n", i, strings.Repeat("y", 300))
		if _, err := o.Save(box, "Gone", nil, mailops.SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
	}
	box.Close()

	seen := &ftsSeen{}
	s := New(Options{Mailbox: mdbox.New(), Index: file.New(), Resolver: resolver, FTSClient: seen,
		Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}}})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	if status, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/delete", "", map[string]any{"user": user, "folder": "Gone"}); status != http.StatusOK {
		t.Fatalf("delete: %d %s", status, body)
	}

	stats, err := mdbox.New().OpenUser(info).(interface {
		Purge() (mdbox.PurgeStats, error)
	}).Purge()
	if err != nil {
		t.Fatal(err)
	}
	if stats.RecordsExpunged != 3 {
		t.Fatalf("purge after the API deleted a folder of 3: %+v", stats)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		ex, dr := seen.counts()
		if ex == 3 && dr == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the full-text index heard %d expunges and %d folder drops, want 3 and 1", ex, dr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A folder that mail keeps reaching while the API deletes it answers 409,
// and stays (#2838).
func TestTheAPIDeleteOfAFolderMailKeepsReachingIsAConflict(t *testing.T) {
	root := t.TempDir()
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	const user = "alice@example.com"
	info, _ := resolver.UserInfo(user, "")
	store := mdbox.New().OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, file.New().OpenUser(info))
	t.Cleanup(box.Close)
	o := mailops.New(mailops.Config{Protocol: "test"}, box, info)
	if err := o.CreateFolder(box, "Busy", "Busy"); err != nil {
		t.Fatal(err)
	}
	mailops.PauseDeleteForTest(func(string) {
		body := "Subject: more\r\n\r\nmore\r\n"
		if _, err := o.Save(box, "Busy", nil, mailops.SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
			t.Errorf("save during the delete: %v", err)
		}
	})
	t.Cleanup(func() { mailops.PauseDeleteForTest(nil) })

	s := New(Options{Mailbox: mdbox.New(), Index: file.New(), Resolver: resolver,
		Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}}})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	if status, body := doJSON(t, ts, http.MethodPost, "/api/backend/folder/delete", "", map[string]any{"user": user, "folder": "Busy"}); status != http.StatusConflict {
		t.Fatalf("delete of a folder mail keeps reaching: %d %s, want 409", status, body)
	}
	if ok, _ := store.FolderExists("Busy"); !ok {
		t.Fatal("the folder went with mail in it")
	}
}
