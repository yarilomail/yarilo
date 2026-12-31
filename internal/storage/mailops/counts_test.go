package mailops

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/foldercounts"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// countRig is a maildir account under a real lock service, threads on.
func countRig(t *testing.T) (*mailbox.UserInfo, func() (mailbox.Box, *Ops), string) {
	t.Helper()
	dial := lockstest.Server(t)
	info := &mailbox.UserInfo{Username: "c@example.com", Home: t.TempDir(), Driver: "maildir", SessionID: "s",
		QuotaRules: []string{"*:storage=1G"}}
	store := mailbox.Validating(maildir.New(), mailbox.NameRules{}).OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	open := func() (mailbox.Box, *Ops) {
		box := mailboxbase.Open(store, file.New().OpenUser(info))
		cfg := Config{Protocol: "test", Locker: dial(), Threads: threads.NewRecorder(nil),
			Quota: QuotaConfig{Engine: true, Policy: quota.Policy{StoragePercentage: 100, MessagePercentage: 100}}}
		return box, New(cfg, box, info)
	}
	box, _ := open()
	return info, open, box.(interface{ StoreRoot() string }).StoreRoot()
}

func save(t *testing.T, o *Ops, box mailbox.Box, folder string, n int) {
	t.Helper()
	body := fmt.Sprintf("Message-ID: <%d@x>\r\nSubject: s\r\n\r\n%s\r\n", n, strings.Repeat("b", n))
	if _, err := o.Save(box, folder, nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
}

// rowIsFresh fails when the summary's row for folder differs from a count of
// its index made now.
func rowIsFresh(t *testing.T, box mailbox.Box, dir, folder string) {
	t.Helper()
	fc, err := mailbox.Counting(box).(mailbox.FolderCounter).CountFolder(folder)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := foldercounts.Read(dir)[folder]
	if !ok {
		t.Fatalf("%s: no row", folder)
	}
	if r.VSize != fc.VSize || r.Messages != fc.Messages {
		t.Fatalf("%s: row %+v, index %d bytes %d messages", folder, r, fc.VSize, fc.Messages)
	}
}

// Every mailops writer leaves its folders' rows equal to their index (#2812).
func TestEveryWriterLeavesItsRowFresh(t *testing.T) {
	_, open, dir := countRig(t)
	box, o := open()
	if err := o.CreateFolder(box, "Work", "Work"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		save(t, o, box, "INBOX", i)
		save(t, o, box, "Work", 10*i)
	}
	rowIsFresh(t, box, dir, "INBOX")
	rowIsFresh(t, box, dir, "Work")

	f, err := box.Folder("Work", 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{})
	if err != nil || len(msgs) != 3 {
		t.Fatalf("messages %d, %v", len(msgs), err)
	}
	if _, _, err := o.ExpungeMarked(box, f, "Work", msgs[:1]); err != nil {
		t.Fatal(err)
	}
	rowIsFresh(t, box, dir, "Work")

	inbox, err := box.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	src, err := box.Messages(inbox.ID, mailbox.SeqSet{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.MoveIn(MoveRequest{Src: box, SrcFolder: inbox, SrcName: "INBOX", Dst: box, DstFolder: f, DstName: "Work", Msgs: src[:1]}); err != nil {
		t.Fatal(err)
	}
	rowIsFresh(t, box, dir, "Work")
}

// A deleted folder's row goes; a rename drops the summary, children included.
func TestDeleteAndRenameDropRows(t *testing.T) {
	_, open, dir := countRig(t)
	box, o := open()
	for _, f := range []string{"A", "B"} {
		if err := o.CreateFolder(box, f, f); err != nil {
			t.Fatal(err)
		}
		save(t, o, box, f, 5)
	}
	if err := o.DeleteFolder(box, nil, "A", "A"); err != nil {
		t.Fatal(err)
	}
	if _, ok := foldercounts.Read(dir)["A"]; ok {
		t.Fatal("a deleted folder kept its row")
	}
	if err := o.RenameFolder(box, nil, "B", "C", "B", "C"); err != nil {
		t.Fatal(err)
	}
	if rows := foldercounts.Read(dir); len(rows) != 0 {
		t.Fatalf("after a rename the summary holds %v", rows)
	}
}

// Writers to different folders of one account at once lose no row, and a row
// is the folder's state when written, read again under the lock.
func TestConcurrentWritersLoseNoRow(t *testing.T) {
	_, open, dir := countRig(t)
	box, o := open()
	names := []string{"F0", "F1", "F2", "F3"}
	for _, f := range names {
		if err := o.CreateFolder(box, f, f); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for i, f := range names {
		wg.Go(func() {
			b, oo := open()
			for j := range 5 {
				save(t, oo, b, f, 100*i+j+1)
			}
		})
	}
	wg.Wait()
	for _, f := range names {
		rowIsFresh(t, box, dir, f)
	}
}

// The delivery's count from the summary equals the count from every index.
func TestTheSummaryCountsAsTheIndexes(t *testing.T) {
	info, open, dir := countRig(t)
	box, o := open()
	for _, f := range []string{"X", "Y"} {
		if err := o.CreateFolder(box, f, f); err != nil {
			t.Fatal(err)
		}
		save(t, o, box, f, 7)
	}
	save(t, o, box, "INBOX", 3)
	names := []string{"INBOX", "X", "Y"}
	lim := quota.ParseRules(info.QuotaRules)
	with := o.Quota.countFilled(names, lim)
	if err := foldercounts.Drop(dir); err != nil {
		t.Fatal(err)
	}
	without := o.Quota.countFilled(names, lim)
	if with != without || with.Messages != 3 {
		t.Fatalf("with the summary %+v, from the indexes %+v", with, without)
	}
}

// The summary adds no lock request to a delivery: its rows ride the thread
// record's hold.
func TestADeliveryWritesItsRowInTheThreadHold(t *testing.T) {
	log, o, box, _, _ := deliveryRig(t, true)
	deliver(t, o, box, 1)
	want := []string{"LOCK-EMIT threads:" + lockEventsUser + " delivered", "UNLOCK-EMIT threads"}
	if got := log.requests(); !eq(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
	if _, ok := foldercounts.Read(box.(interface{ StoreRoot() string }).StoreRoot())["INBOX"]; !ok {
		t.Error("the delivery wrote no row")
	}
}

// Two flushes that would overlap between the summary's read and its write are
// kept apart by the account's lock: the first is held between its read and its
// write while the second tries, and the second's row survives.
func TestOverlappingFlushesLoseNoRow(t *testing.T) {
	_, open, dir := countRig(t)
	box, o := open()
	for _, f := range []string{"P", "Q"} {
		if err := o.CreateFolder(box, f, f); err != nil {
			t.Fatal(err)
		}
	}
	bp, op := open()
	bq, oq := open()
	save(t, op, bp, "P", 3) // rows for P now; Q not yet
	firstHeld := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	foldercounts.SetSeam(func() {
		once.Do(func() {
			close(firstHeld)
			<-release
		})
	})
	t.Cleanup(func() { foldercounts.SetSeam(nil) })
	done := make(chan struct{})
	go func() { defer close(done); save(t, op, bp, "P", 4) }() // held between read and write
	<-firstHeld
	second := make(chan struct{})
	go func() { defer close(second); save(t, oq, bq, "Q", 5) }()
	select {
	case <-second: // finished inside the first's window: only without a lock
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	<-done
	<-second
	rowIsFresh(t, box, dir, "P")
	rowIsFresh(t, box, dir, "Q")
}

// openUser is one user's own box and session under the given lock service.
func openUser(t *testing.T, dial func() locks.Locker, name, home string) (mailbox.Box, *Ops, string) {
	t.Helper()
	info := &mailbox.UserInfo{Username: name, Home: home, Driver: "maildir", SessionID: "s-" + name,
		QuotaRules: []string{"*:storage=1G"}}
	store := mailbox.Validating(maildir.New(), mailbox.NameRules{}).OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	box := mailboxbase.Open(store, file.New().OpenUser(info))
	cfg := Config{Protocol: "test", Locker: dial(), Threads: threads.NewRecorder(nil),
		Quota: QuotaConfig{Engine: true, Policy: quota.Policy{StoragePercentage: 100, MessagePercentage: 100}}}
	return box, NewDelivery(cfg, box, info), box.StoreRoot()
}

// A write by another user into the owner's folder drops the owner's row for
// it, under the owner's lock; the owner's next delivery counts it and writes
// it back whole.
func TestAnotherUsersWriteDropsTheOwnersRow(t *testing.T) {
	dial := lockstest.Server(t)
	aliceBox, alice, aliceDir := openUser(t, dial, "alice@example.com", t.TempDir())
	_, bob, _ := openUser(t, dial, "bob@example.com", t.TempDir())
	if err := alice.CreateFolder(aliceBox, "Team", "Team"); err != nil {
		t.Fatal(err)
	}
	save(t, alice, aliceBox, "Team", 4)
	rowIsFresh(t, aliceBox, aliceDir, "Team")
	save(t, bob, aliceBox, "Team", 9) // bob's session writing into alice's folder
	if _, ok := foldercounts.Read(aliceDir)["Team"]; ok {
		t.Fatal("alice's row for Team survived bob's write")
	}
	if err := alice.Quota.CheckSave("INBOX", 10); err != nil {
		t.Fatal(err)
	}
	save(t, alice, aliceBox, "INBOX", 1)
	rowIsFresh(t, aliceBox, aliceDir, "Team")
}

// The first delivery to an account writes a row for every folder its count
// took from the index, not only the one it delivered to.
func TestTheFirstDeliveryWritesEveryFoldersRow(t *testing.T) {
	dial := lockstest.Server(t)
	box, o, dir := openUser(t, dial, "wide@example.com", t.TempDir())
	names := []string{"INBOX"}
	for i := range 10 {
		f := fmt.Sprintf("F%02d", i)
		if err := box.Create(f); err != nil {
			t.Fatal(err)
		}
		names = append(names, f)
	}
	if err := o.Quota.CheckSave("INBOX", 10); err != nil {
		t.Fatal(err)
	}
	save(t, o, box, "INBOX", 1)
	for _, f := range names {
		rowIsFresh(t, box, dir, f)
	}
}

// A drop outside mailops waits for the owner's thread lock, so a writer that
// read the summary before it cannot put the dropped rows back.
func TestDropSummaryTakesTheThreadLock(t *testing.T) {
	dial := lockstest.Server(t)
	_, _, dir := openUser(t, dial, "d@example.com", t.TempDir())
	if err := foldercounts.Update(dir, map[string]*foldercounts.Row{"INBOX": {VSize: 1, Messages: 1}}); err != nil {
		t.Fatal(err)
	}
	ctx := locks.WithSite(context.Background(), "test")
	holder := dial()
	held, err := holder.Lock(ctx, locks.ThreadsKey("d@example.com"), locks.Owner("d@example.com", "other"), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	drop := &waitCounter{Locker: dial(), reached: make(chan struct{})}
	go func() { done <- DropSummary(drop, "d@example.com", dir) }()
	select {
	case <-drop.reached: // the drop waits for the held lock
	case err := <-done:
		t.Fatalf("the drop ended (%v) without waiting for the held thread lock", err)
	}
	if foldercounts.Read(dir) == nil {
		t.Fatal("the summary went while the thread lock was held elsewhere")
	}
	if err := holder.Unlock(ctx, held.ID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if foldercounts.Read(dir) != nil {
		t.Fatal("the summary is still there after the drop")
	}
}

// A save that found the thread lock busy does not wait a second time for its
// row: the row waits for the summary's next write in this process.
func TestABusyLockLeavesTheRowForTheNextWrite(t *testing.T) {
	dial := lockstest.Server(t)
	box, o, dir := openUser(t, dial, "busy@example.com", t.TempDir())
	if err := o.CreateFolder(box, "Late", "Late"); err != nil {
		t.Fatal(err)
	}
	ctx := locks.WithSite(context.Background(), "test")
	holder := dial()
	held, err := holder.Lock(ctx, locks.ThreadsKey("busy@example.com"), locks.Owner("busy@example.com", "other"), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	save(t, o, box, "Late", 3)
	if took := time.Since(start); took > threadLockWait()+time.Second {
		t.Fatalf("the save took %v under a held lock, want about the %v bound", took, threadLockWait())
	}
	if _, ok := foldercounts.Read(dir)["Late"]; ok {
		t.Fatal("a row was written without the lock")
	}
	if err := holder.Unlock(ctx, held.ID); err != nil {
		t.Fatal(err)
	}
	save(t, o, box, "INBOX", 1)
	rowIsFresh(t, box, dir, "Late")
}

// A save with threads off has waited for nothing yet: with the thread lock held
// elsewhere for less than the wait, it waits and writes its row before it
// returns.
func TestAnUnthreadedSaveWaitsForItsRow(t *testing.T) {
	dial := lockstest.Server(t)
	saver := &waitCounter{Locker: dial(), reached: make(chan struct{})}
	box, o, dir := openUser(t, func() locks.Locker { return saver }, "nothreads@example.com", t.TempDir())
	o.cfg.Threads = nil
	ctx := locks.WithSite(context.Background(), "test")
	holder := dial()
	held, err := holder.Lock(ctx, locks.ThreadsKey("nothreads@example.com"), locks.Owner("nothreads@example.com", "other"), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-saver.reached // the save waits for its row
		_ = holder.Unlock(ctx, held.ID)
	}()
	save(t, o, box, "INBOX", 2)
	rowIsFresh(t, box, dir, "INBOX")
}

// Every reader of the quota counts through quota.CountUsage, which takes a
// folder's row (#2812): a planted row shows in the session's usage, and only a
// recount from the indexes ignores it.
func TestEveryQuotaReaderTakesTheRow(t *testing.T) {
	dial := lockstest.Server(t)
	box, o, dir := openUser(t, dial, "readers@example.com", t.TempDir())
	save(t, o, box, "INBOX", 2)
	if err := foldercounts.Update(dir, map[string]*foldercounts.Row{"INBOX": {VSize: 12345, Messages: 7}}); err != nil {
		t.Fatal(err)
	}
	session := New(o.cfg, box, o.user) // an IMAP session's Ops
	u, err := session.Quota.Usage("getquota", false)
	if err != nil {
		t.Fatal(err)
	}
	if u.StorageBytes != 12345 || u.Messages != 7 {
		t.Fatalf("the session's usage %+v did not take the row", u)
	}
	lim := quota.ParseRules(o.user.QuotaRules)
	if got := quota.CountUsage(box, []string{"INBOX"}, lim); got != u {
		t.Fatalf("CountUsage %+v, the session %+v", got, u)
	}
	if got := quota.CountUsageFromIndexes(box, []string{"INBOX"}, lim); got.Messages != 1 {
		t.Fatalf("the recount took the row: %+v", got)
	}
}

// An account written only through sessions gets a row for every folder its
// count reads, not only for those it writes to: the folders a session counted
// from their index have their rows written at the command's end (#2814).
func TestASessionCountWritesTheRowsItCounted(t *testing.T) {
	dial := lockstest.Server(t)
	box, d, dir := openUser(t, dial, "imaponly@example.com", t.TempDir())
	names := []string{"INBOX"}
	for i := range 8 {
		f := fmt.Sprintf("S%02d", i)
		if err := box.Create(f); err != nil {
			t.Fatal(err)
		}
		names = append(names, f)
	}
	session := New(d.cfg, box, d.user)
	if _, err := session.Quota.Usage("getquota", false); err != nil {
		t.Fatal(err)
	}
	session.FlushCounts() // the command's end
	for _, f := range names {
		rowIsFresh(t, box, dir, f)
	}
	// Tried once a session: nothing is marked again for the same folders.
	if _, err := session.Quota.Usage("getquota", false); err != nil {
		t.Fatal(err)
	}
	if len(session.Quota.uncounted) != 0 {
		t.Fatalf("a second count marked %v again", session.Quota.uncounted)
	}
}
