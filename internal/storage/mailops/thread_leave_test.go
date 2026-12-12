package mailops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// countingLocker counts the requests for the account's thread lock.
type countingLocker struct {
	locks.Locker
	threadLocks atomic.Int64
}

func (c *countingLocker) Lock(ctx context.Context, resource, owner string, ttl time.Duration) (locks.Lock, error) {
	if strings.HasPrefix(resource, "threads:") {
		c.threadLocks.Add(1)
	}
	return c.Locker.Lock(ctx, resource, owner, ttl)
}

// leaveAccount is one fresh account against a real lock service, its
// sidecar and GUID store on disk.
type leaveAccount struct {
	o    *Ops
	box  mailbox.Box
	info *mailbox.UserInfo
	path string
	lock *countingLocker
	dial func() locks.Locker
}

func newLeaveAccount(t *testing.T) *leaveAccount {
	t.Helper()
	dial := lockstest.Server(t)
	info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: "maildir"}
	return openLeaveAccount(t, dial, info)
}

func openLeaveAccount(t *testing.T, dial func() locks.Locker, info *mailbox.UserInfo) *leaveAccount {
	t.Helper()
	store := maildir.New().OpenUser(info)
	idx := file.New().OpenUser(info)
	t.Cleanup(func() { _ = store.Close(); _ = idx.Close() })
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, idx)
	lk := &countingLocker{Locker: dial()}
	cfg := Config{Protocol: "test", Threads: threads.NewRecorder(nil), Locker: lk}
	return &leaveAccount{o: New(cfg, box, info), box: box, info: info, path: threads.PathFor(info), lock: lk, dial: dial}
}

func (a *leaveAccount) save(t *testing.T, folder, headers string, guid [16]byte) *mailbox.MessageMeta {
	t.Helper()
	body := headers + "\r\n\r\nbody\r\n"
	s, err := a.o.Save(a.box, folder, nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body)), GUID: guid})
	if err != nil {
		t.Fatal(err)
	}
	return s.Meta
}

func (a *leaveAccount) expunge(t *testing.T, folder string, msgs ...*mailbox.MessageMeta) {
	t.Helper()
	f, err := a.box.Folder(folder, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, failed, err := a.o.ExpungeMarked(a.box, f, folder, msgs); err != nil || failed > 0 {
		t.Fatalf("expunge: %d failed, %v", failed, err)
	}
}

// members is the conversation's members as the sidecar folds them now.
func (a *leaveAccount) members(t *testing.T, thread string) []string {
	t.Helper()
	st, err := threads.Load(a.path)
	if err != nil {
		t.Fatal(err)
	}
	return st.GUIDsOfThread(thread)
}

func (a *leaveAccount) threadOf(t *testing.T, m *mailbox.MessageMeta) (string, bool) {
	t.Helper()
	st, err := threads.Load(a.path)
	if err != nil {
		t.Fatal(err)
	}
	return st.ThreadOfGUID(mailbox.FormatObjectID(m.GUID))
}

// An expunged message leaves its conversation; the last one to go ends it
// (#2839).
func TestAnExpungedMessageLeavesItsConversation(t *testing.T) {
	a := newLeaveAccount(t)
	parent := a.save(t, "INBOX", "Message-ID: <a@x>\r\nSubject: s", [16]byte{})
	reply := a.save(t, "INBOX", "Message-ID: <b@x>\r\nIn-Reply-To: <a@x>\r\nSubject: Re: s", [16]byte{})
	thread, _ := a.threadOf(t, parent)
	if got := a.members(t, thread); len(got) != 2 {
		t.Fatalf("before: %v", got)
	}
	a.expunge(t, "INBOX", reply)
	if got := a.members(t, thread); len(got) != 1 || got[0] != mailbox.FormatObjectID(parent.GUID) {
		t.Fatalf("after one expunge: %v, want the parent alone", got)
	}
	if _, ok := a.threadOf(t, reply); ok {
		t.Fatal("the expunged reply is still in a conversation")
	}
	a.expunge(t, "INBOX", parent)
	if got := a.members(t, thread); len(got) != 0 {
		t.Fatalf("after both: %v, want none", got)
	}
}

// A fresh account's GUID store is whole from its first copy: a message
// delivered, copied, and expunged in both places leaves its conversation
// once the second copy goes, not before (#2839).
func TestAFreshAccountsLastCopyLeaves(t *testing.T) {
	a := newLeaveAccount(t)
	if err := a.o.CreateFolder(a.box, "Other", "Other"); err != nil {
		t.Fatal(err)
	}
	m := a.save(t, "INBOX", "Message-ID: <a@x>\r\nSubject: s", [16]byte{})
	if !a.box.GUIDStoreComplete(nil) {
		t.Fatal("a fresh account's GUID store is not marked whole")
	}
	c := a.save(t, "Other", "Message-ID: <a@x>\r\nSubject: s", m.GUID)
	a.expunge(t, "INBOX", m)
	if _, ok := a.threadOf(t, m); !ok {
		t.Fatal("the message left its conversation while a copy was left")
	}
	a.expunge(t, "Other", c)
	if _, ok := a.threadOf(t, m); ok {
		t.Fatal("the last copy went and the message is still in its conversation")
	}
	raw, _ := os.ReadFile(a.path)
	if !strings.Contains(string(raw), "X\t"+mailbox.FormatObjectID(m.GUID)+"\t") {
		t.Fatalf("no X record for it in the sidecar:\n%s", raw)
	}
}

// A batch of expunges takes the thread lock once, however many messages it
// removes (#2839).
func TestAnExpungeBatchTakesTheThreadLockOnce(t *testing.T) {
	a := newLeaveAccount(t)
	var msgs []*mailbox.MessageMeta
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		msgs = append(msgs, a.save(t, "INBOX", "Message-ID: <"+id+"@x>\r\nSubject: "+id, [16]byte{}))
	}
	before := a.lock.threadLocks.Load()
	a.expunge(t, "INBOX", msgs...)
	if got := a.lock.threadLocks.Load() - before; got != 1 {
		t.Fatalf("an expunge of 5 took the thread lock %d times, want 1", got)
	}
	for _, m := range msgs {
		if _, ok := a.threadOf(t, m); ok {
			t.Fatalf("%x is still in a conversation", m.GUID)
		}
	}
}

// A COPY that lands between the check of the copies and the X keeps its
// message in the conversation: its own recording waits for the thread lock
// the leave holds, and finds the message gone (#2839).
func TestACopyBetweenTheCheckAndTheLeaveKeepsTheMessage(t *testing.T) {
	a := newLeaveAccount(t)
	if err := a.o.CreateFolder(a.box, "Other", "Other"); err != nil {
		t.Fatal(err)
	}
	m := a.save(t, "INBOX", "Message-ID: <a@x>\r\nSubject: s", [16]byte{})
	thread, _ := a.threadOf(t, m)
	// The copy is another session of the account, with its own lock client.
	b := openLeaveAccount(t, a.dial, a.info)
	copied := make(chan error, 1)
	leaveSeam = func() {
		go func() {
			body := "Message-ID: <a@x>\r\nSubject: s\r\n\r\nbody\r\n"
			_, err := b.o.Save(b.box, "Other", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body)), GUID: m.GUID})
			copied <- err
		}()
		// The copy's record is in the GUID store before the X is written.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if recs, _ := a.box.GUIDCopies([][16]byte{m.GUID}); len(recs) > 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	t.Cleanup(func() { leaveSeam = nil })
	a.expunge(t, "INBOX", m)
	leaveSeam = nil
	if err := <-copied; err != nil {
		t.Fatal(err)
	}
	got := a.members(t, thread)
	if len(got) != 1 || got[0] != mailbox.FormatObjectID(m.GUID) {
		t.Fatalf("after the copy that raced the leave: members %v, want the copied message", got)
	}
}

// Deleting a folder takes its messages out of their conversations (#2839).
func TestDeletingAFolderEndsItsConversations(t *testing.T) {
	a := newLeaveAccount(t)
	if err := a.o.CreateFolder(a.box, "Box", "Box"); err != nil {
		t.Fatal(err)
	}
	m := a.save(t, "Box", "Message-ID: <a@x>\r\nSubject: s", [16]byte{})
	r := a.save(t, "Box", "Message-ID: <b@x>\r\nIn-Reply-To: <a@x>\r\nSubject: Re: s", [16]byte{})
	thread, ok := a.threadOf(t, m)
	if got := a.members(t, thread); !ok || len(got) != 2 {
		t.Fatalf("before the delete: thread %q, members %v, want both", thread, got)
	}
	if err := a.o.DeleteFolder(a.box, nil, "Box", "Box"); err != nil {
		t.Fatal(err)
	}
	if got := a.members(t, thread); len(got) != 0 {
		t.Fatalf("after the folder went: %v", got)
	}
	if _, ok := a.threadOf(t, r); ok {
		t.Fatal("the reply is still in a conversation")
	}
}

// An expunge whose X was never written, a crash between the two, is
// recovered by the read path: the member the account keeps no copy of is
// taken out, and counted (#2839).
func TestAReadTakesOutAMemberWithNoCopy(t *testing.T) {
	a := newLeaveAccount(t)
	m := a.save(t, "INBOX", "Message-ID: <a@x>\r\nSubject: s", [16]byte{})
	f, err := a.box.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	// The store's own expunge, without the ops' leave: what a crash right
	// after the expunge leaves.
	if _, _, err := a.box.ExpungeMarked(f, "INBOX", []*mailbox.MessageMeta{m}); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.threadOf(t, m); !ok {
		t.Fatal("the setup left no stale member")
	}
	before := testutil.ToFloat64(metricThreadLeftOnRead)
	gone := a.o.LeaveConversations(a.box, [][16]byte{m.GUID}, true)
	if !gone[m.GUID] {
		t.Fatalf("the read took out %v", gone)
	}
	if _, ok := a.threadOf(t, m); ok {
		t.Fatal("the stale member is still in its conversation")
	}
	if got := testutil.ToFloat64(metricThreadLeftOnRead) - before; got != 1 {
		t.Errorf("left_on_read_total grew by %v, want 1", got)
	}
}

// An account whose GUID store is not marked whole writes no X: it cannot
// tell a gone message from one the store missed. Each such message is
// counted with its reason (#2839).
func TestAnIncompleteGUIDStoreWritesNoLeave(t *testing.T) {
	a := newLeaveAccount(t)
	m := a.save(t, "INBOX", "Message-ID: <a@x>\r\nSubject: s", [16]byte{})
	a.save(t, "INBOX", "Message-ID: <b@x>\r\nSubject: t", [16]byte{})
	// The store as an upgrade from a build without it leaves it: made after
	// the account held mail, so never marked whole.
	var matches []string
	_ = filepath.WalkDir(a.info.Home, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), file.GUIDIndexFileName) {
			matches = append(matches, p)
		}
		return nil
	})
	if len(matches) == 0 {
		t.Fatal("no GUID store found to remove")
	}
	for _, p := range matches {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	b := openLeaveAccount(t, a.dial, a.info)
	b.save(t, "INBOX", "Message-ID: <c@x>\r\nSubject: u", [16]byte{})
	if b.box.GUIDStoreComplete(nil) {
		t.Fatal("a store made for an account with mail was marked whole")
	}
	before := testutil.ToFloat64(metricThreadLeaveSkipped.WithLabelValues("guid_store_incomplete"))
	// A read's recovery asks too, at every read: it is not counted
	// (reviewer, 2026-12-07).
	for range 3 {
		b.o.LeaveConversations(b.box, [][16]byte{m.GUID}, true)
	}
	if got := testutil.ToFloat64(metricThreadLeaveSkipped.WithLabelValues("guid_store_incomplete")) - before; got != 0 {
		t.Errorf("three reads grew leave_skipped_total by %v, want 0", got)
	}
	b.expunge(t, "INBOX", m)
	if got := testutil.ToFloat64(metricThreadLeaveSkipped.WithLabelValues("guid_store_incomplete")) - before; got != 1 {
		t.Errorf("leave_skipped_total{reason=guid_store_incomplete} grew by %v, want 1", got)
	}
	if _, ok := b.threadOf(t, m); !ok {
		t.Fatal("an X was written from a store not marked whole")
	}
}
