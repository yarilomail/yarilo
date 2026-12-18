package mailops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/mailboxcreate"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// emitRecorder is a Locker that records events and serves nothing else.
type emitRecorder struct {
	locks.Locker
	mu     sync.Mutex
	events []string
}

// Lock, Unlock and Renew grant at once: a folder change takes the account's
// thread lock for its count summary (#2812).
func (r *emitRecorder) Lock(_ context.Context, resource, owner string, _ time.Duration) (locks.Lock, error) {
	return locks.Lock{ID: resource, Resource: resource, Owner: owner}, nil
}

func (r *emitRecorder) Unlock(context.Context, string) error { return nil }

func (r *emitRecorder) Renew(context.Context, string, time.Duration) error { return nil }

func (r *emitRecorder) Emit(_ context.Context, resource string, t locks.EventType, payload string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, resource+" "+string(t)+" "+payload)
	return nil
}

func folderOps(t *testing.T, mailboxCount int64) (*Ops, mailbox.Box, *emitRecorder, *mailbox.UserInfo) {
	t.Helper()
	info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: "maildir"}
	store := maildir.New().OpenUser(info)
	idx := file.New().OpenUser(info)
	t.Cleanup(func() { _ = store.Close(); _ = idx.Close() })
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	rec := &emitRecorder{}
	box := mailboxbase.Open(store, idx)
	cfg := Config{Protocol: "test", Locker: rec, Quota: QuotaConfig{Policy: quota.Policy{MailboxCount: mailboxCount}}}
	return New(cfg, box, info), box, rec, info
}

func TestFolderOperationsAnnounceWhatTheyDid(t *testing.T) {
	o, box, rec, _ := folderOps(t, 0)
	list := locks.MailboxListKey("u@example.com")
	if err := o.CreateFolder(box, "A", "A"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := o.RenameFolder(box, nil, "A", "B", "A", "B"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := o.DeleteFolder(box, nil, "B", "B"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	o.Subscribed("B", false)
	want := []string{
		list + " " + string(locks.EventMailboxCreate) + " A",
		list + " " + string(locks.EventMailboxRename) + " A" + RenameSeparator + "B",
		list + " " + string(locks.EventMailboxDelete) + " B",
		list + " " + string(locks.EventMailboxUnsubscribe) + " B",
	}
	if !slices.Equal(rec.events, want) {
		t.Errorf("events %q, want %q", rec.events, want)
	}
}

// Every creation is held to quota_mailbox_count, and a refused one is silent.
func TestCreateFolderHoldsTheMailboxCount(t *testing.T) {
	o, box, rec, _ := folderOps(t, 2)
	if err := o.CreateFolder(box, "A", "A"); err != nil {
		t.Fatalf("the second folder was refused: %v", err)
	}
	if err := o.CreateFolder(box, "B", "B"); !errors.Is(err, mailboxcreate.ErrLimit) {
		t.Errorf("the third folder answered %v, want ErrLimit", err)
	}
	if len(rec.events) != 1 {
		t.Errorf("events %q, want only A's", rec.events)
	}
}

// A folder's ACL follows it in the namespace's ACL index: renamed with the
// folder, dropped with it. The file itself lives in the folder and moves anyway.
func TestFolderACLFollowsTheFolder(t *testing.T) {
	o, box, _, info := folderOps(t, 0)
	store := acl.New(info.Home, info.MailPath, info.Driver, "/", "", info.Username, "test", acl.Policy{}, nil)
	if err := o.CreateFolder(box, "A", "A"); err != nil {
		t.Fatal(err)
	}
	bob := mailbox.Identifier{Type: mailbox.IDUser, Name: "bob"}
	if err := store.Set("A", mailbox.ACL{{Identifier: bob, Rights: "lr"}}); err != nil {
		t.Fatal(err)
	}
	indexed := func() []string {
		entries, err := store.ListSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Mailbox)
		}
		return names
	}
	if err := o.RenameFolder(box, store, "A", "B", "A", "B"); err != nil {
		t.Fatal(err)
	}
	if got := indexed(); fmt.Sprint(got) != "[B]" {
		t.Errorf("after rename the index names %v, want [B]", got)
	}
	if err := o.DeleteFolder(box, store, "B", "B"); err != nil {
		t.Fatal(err)
	}
	if got := indexed(); len(got) != 0 {
		t.Errorf("after delete the index names %v", got)
	}
}

// A rename takes every child through the parent's step: renamed in the
// store and the index, its entry in the namespace's ACL index moved, and
// announced. A child that cannot be renamed fails the command, the folders
// before it renamed (#2929).
func TestRenameTakesEachChildThroughTheParentsStep(t *testing.T) {
	o, box, rec, info := folderOps(t, 0)
	store := acl.New(info.Home, info.MailPath, info.Driver, "/", "", info.Username, "test", acl.Policy{}, nil)
	for _, n := range []string{"A", "A/B", "A/B/C"} {
		if err := o.CreateFolder(box, n, n); err != nil {
			t.Fatal(err)
		}
	}
	bob := mailbox.Identifier{Type: mailbox.IDUser, Name: "bob"}
	if err := store.Set("A/B", mailbox.ACL{{Identifier: bob, Rights: "lr"}}); err != nil {
		t.Fatal(err)
	}
	rec.mu.Lock()
	rec.events = nil
	rec.mu.Unlock()
	if err := o.RenameFolder(box, store, "A", "Z", "A", "Z"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	for name, want := range map[string]bool{"Z": true, "Z/B": true, "Z/B/C": true, "A/B": false, "A/B/C": false} {
		if ok, err := box.FolderExists(name); err != nil || ok != want {
			t.Errorf("%s exists=%v (%v), want %v", name, ok, err, want)
		}
	}
	entries, err := store.ListSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	var indexed []string
	for _, e := range entries {
		indexed = append(indexed, e.Mailbox)
	}
	if !slices.Contains(indexed, "Z/B") || slices.Contains(indexed, "A/B") {
		t.Errorf("the ACL index names %v after the rename, want Z/B and no A/B", indexed)
	}
	list := locks.MailboxListKey("u@example.com")
	rec.mu.Lock()
	for _, w := range []string{"A" + RenameSeparator + "Z", "A/B" + RenameSeparator + "Z/B", "A/B/C" + RenameSeparator + "Z/B/C"} {
		if !slices.Contains(rec.events, list+" "+string(locks.EventMailboxRename)+" "+w) {
			t.Errorf("no rename announced for %q among %q", w, rec.events)
		}
	}
	rec.mu.Unlock()

	restore := renameHook
	renameHook = func(rel string) error {
		if rel == "Z/B" {
			return errors.New("injected")
		}
		return nil
	}
	t.Cleanup(func() { renameHook = restore })
	err = o.RenameFolder(box, store, "Z", "Y", "Z", "Y")
	if err == nil || !strings.Contains(err.Error(), "Z/B") {
		t.Fatalf("a child that could not be renamed: %v, want the command to fail naming it", err)
	}
	if ok, _ := box.FolderExists("Y"); !ok {
		t.Error("the parent renamed before the failing child is not under its new name")
	}
}
