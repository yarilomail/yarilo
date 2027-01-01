//go:build flatcurve

package ftsservice

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// heldLock is the user's index lock held by someone else until free: a
// waiting lock waits for free and then reports busy, a try reports busy.
type heldLock struct {
	held  atomic.Bool
	freed chan struct{}
	once  sync.Once
}

func (h *heldLock) hold() { h.held.Store(true) }

func (h *heldLock) free() {
	h.held.Store(false)
	h.once.Do(func() { close(h.freed) })
}

// heldIndex puts a heldLock in front of the service's index lock; the test
// end frees it, so no pass stays parked on it.
func heldIndex(t *testing.T, svc *Service) *heldLock {
	h := &heldLock{freed: make(chan struct{})}
	t.Cleanup(h.free)
	svc.opts.LockMailbox = func(_, _ string, fn func() error) error {
		if h.held.Load() {
			<-h.freed
			return fmt.Errorf("test: %w", locks.ErrBusy)
		}
		return fn()
	}
	svc.opts.TryLockMailbox = func(_, _ string, fn func() error) error {
		if h.held.Load() {
			return fmt.Errorf("test: %w", locks.ErrBusy)
		}
		return fn()
	}
	return h
}

// removeMessage expunges a message from the store, body and record, as a
// session does; a record alone comes back from the folder's sync.
func removeMessage(t *testing.T, box mailbox.UserMailbox, uidx mailbox.UserIndex, folder string, uid uint32) {
	t.Helper()
	f, err := uidx.OpenFolder(folder, testMbox.UIDValidity)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := uidx.GetMessages(f.ID, mailbox.SeqSet{{From: uid, To: uid}})
	if err != nil || len(msgs) == 0 {
		t.Fatalf("%s uid %d: %v", folder, uid, err)
	}
	if removed, _, err := mailboxbase.Open(box, uidx).ExpungeMarked(f, folder, msgs); err != nil || len(removed) != 1 {
		t.Fatalf("expunge %s uid %d: %d removed, %v", folder, uid, len(removed), err)
	}
}

// passAgain runs one more pass of the folder up to maxUID and waits for it.
func passAgain(t *testing.T, svc *Service, maxUID uint32) {
	t.Helper()
	if err := svc.Index(testUser, testMbox, maxUID, 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := svc.Status(testUser, testMbox)
		if err == nil && st.Job == fts.JobIdle && st.LastUID >= maxUID {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pass did not end: %+v, %v", st, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func docsOf(t *testing.T, svc *Service) uint64 {
	t.Helper()
	docs, _, _, _, err := svc.Counts(testUser)
	if err != nil {
		t.Fatal(err)
	}
	return docs
}

// With the user's index held, 8 EXPUNGE notices over a pool of 4 answer at once
// and leave the pool to a STATUS sent with them; once the index is free, the
// folder's pass removes their documents (#3092). On the code before, each
// notice held a connection for the wait and the STATUS found none free.
func TestAHeldIndexDoesNotHoldThePool(t *testing.T) {
	svc, box, uidx := newTestService(t)
	lock := heldIndex(t, svc)
	guids := map[uint32][16]byte{}
	for uid := uint32(1); uid <= 8; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("gone%d", uid))
	}
	if err := svc.Index(testUser, testMbox, 8, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 8)
	for uid := uint32(1); uid <= 8; uid++ {
		guids[uid] = guidOfUID(t, uidx, uid)
		removeMessage(t, box, uidx, testMbox.Name, uid)
	}
	before := testutil.ToFloat64(metricReconciled.WithLabelValues("deferred retractions"))
	lock.hold()

	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go ftsproto.Serve(ln, svc) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	pool := ftsproto.NewPool(ln.Addr().String(), nil, 4, time.Second)
	t.Cleanup(func() { pool.Close() }) //nolint:errcheck

	// The lock stays held until every answer is in: an answer that waited
	// for it would not come, or would find the pool taken.
	var wg sync.WaitGroup
	errs := make(chan error, 9)
	for uid := uint32(1); uid <= 8; uid++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- pool.Expunge(testUser, testMbox, uid, guids[uid])
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := pool.Status(testUser, testMbox); err != nil {
			errs <- fmt.Errorf("STATUS with the notices: %w", err)
		}
	}()
	answered := make(chan struct{})
	go func() { wg.Wait(); close(answered) }()
	select {
	case <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("the notices and the STATUS did not answer while the index was held")
	}
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("expunge: %v", err)
		}
	}

	lock.free()
	deadline := time.Now().Add(10 * time.Second)
	for docsOf(t, svc) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := docsOf(t, svc); n != 0 {
		t.Errorf("%d documents left after the index was freed, want 0", n)
	}
	if got := testutil.ToFloat64(metricReconciled.WithLabelValues("deferred retractions")) - before; got < 1 {
		t.Errorf("fts_index_reconciled_total{reason=deferred retractions} went up by %v, want at least 1", got)
	}
}

// 1000 EXPUNGE notices of one folder on a held index leave one entry, with the
// count and the UID range, and at most one pass in the queue.
func TestDeferredRetractionsMergeIntoOneEntry(t *testing.T) {
	svc, box, uidx := newTestService(t)
	lock := heldIndex(t, svc)
	saveMessage(t, box, uidx, 1, "kept")
	lock.hold()
	for uid := uint32(1); uid <= 1000; uid++ {
		if err := svc.Expunge(testUser, testMbox, uid, [16]byte{byte(uid), byte(uid >> 8), 1}); err != nil {
			t.Fatalf("expunge %d: %v", uid, err)
		}
	}
	svc.retract.mu.Lock()
	entries, p := len(svc.retract.byKey), svc.retract.byKey[jobKey{user: testUser, folder: testMbox.Name}]
	svc.retract.mu.Unlock()
	if entries != 1 || p.count != 1000 || p.minUID != 1 || p.maxUID != 1000 {
		t.Errorf("%d entries, %+v; want one with 1000 retractions of uid 1 to 1000", entries, p)
	}
	if d := svc.queue.depth(); d > 1 {
		t.Errorf("%d passes queued, want at most one for the folder", d)
	}
}

// A retraction that never reached the index - lost at a restart, dropped, or
// refused - is removed once two passes in a row find more documents than
// messages; the first only notes it (#3103).
func TestALostRetractionIsRemovedByTheNextPass(t *testing.T) {
	svc, box, uidx := newTestService(t)
	for uid := uint32(1); uid <= 3; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("word%d", uid))
	}
	if err := svc.Index(testUser, testMbox, 3, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 3)
	removeMessage(t, box, uidx, testMbox.Name, 1)
	removeMessage(t, box, uidx, testMbox.Name, 2)
	before := testutil.ToFloat64(metricReconciled.WithLabelValues("more documents than messages"))
	saveMessage(t, box, uidx, 4, "word4")
	if err := svc.Index(testUser, testMbox, 4, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 4)
	if n := docsOf(t, svc); n != 4 {
		t.Errorf("%d documents after the first pass, want 4: the excess is noted, not reconciled", n)
	}
	passAgain(t, svc, 4)
	if n := docsOf(t, svc); n != 2 {
		t.Errorf("%d documents after the second pass, want 2: uid 3 and 4", n)
	}
	svc.excess.mu.Lock()
	left := len(svc.excess.byKey)
	svc.excess.mu.Unlock()
	if left != 0 {
		t.Errorf("%d folders still noted after the reconcile, want 0", left)
	}
	if got := testutil.ToFloat64(metricReconciled.WithLabelValues("more documents than messages")) - before; got != 1 {
		t.Errorf("fts_index_reconciled_total{reason=more documents than messages} went up by %v, want 1", got)
	}
}

// A hit for a message that left this folder and stays in another resolves to
// no UID here, though its document was never retracted.
func TestAHitForAMessageNoLongerInTheFolderIsDropped(t *testing.T) {
	svc, box, uidx := newTestService(t)
	saveMessage(t, box, uidx, 1, "moved")
	if err := svc.Index(testUser, testMbox, 1, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 1)
	copyInto(t, svc, box, uidx, "Archive", guidOfUID(t, uidx, 1), 7)
	removeMessage(t, box, uidx, testMbox.Name, 1)
	res, err := svc.Lookup(testUser, testMbox, lookupWord("moved"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Definite)+len(res.Maybe) != 0 {
		t.Errorf("INBOX answers %v/%v for a message only in Archive, want nothing", res.Definite, res.Maybe)
	}
}

// Messages above the checkpoint have no document yet: counting them would let
// new mail hide documents of messages that are gone.
func TestNewMailDoesNotHideALostRetraction(t *testing.T) {
	svc, box, uidx := newTestService(t)
	for uid := uint32(1); uid <= 6; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("old%d", uid))
	}
	if err := svc.Index(testUser, testMbox, 6, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 6)
	for uid := uint32(1); uid <= 4; uid++ {
		removeMessage(t, box, uidx, testMbox.Name, uid)
	}
	for uid := uint32(7); uid <= 16; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("new%d", uid))
	}
	before := testutil.ToFloat64(metricReconciled.WithLabelValues("more documents than messages"))
	if err := svc.Index(testUser, testMbox, 16, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 16)
	passAgain(t, svc, 16)
	if n := docsOf(t, svc); n != 12 {
		t.Errorf("%d documents, want 12: uid 5, 6 and the 10 new", n)
	}
	if got := testutil.ToFloat64(metricReconciled.WithLabelValues("more documents than messages")) - before; got != 1 {
		t.Errorf("fts_index_reconciled_total{reason=more documents than messages} went up by %v, want 1", got)
	}
}

// A healthy folder's pass decides on its own snapshot and does not read the
// folder's messages under the lock.
func TestAHealthyFolderPassTakesNoLockedRead(t *testing.T) {
	svc, box, uidx := newTestService(t)
	var reads atomic.Int32
	svc.opts.onPresentRead = func() { reads.Add(1) }
	for uid := uint32(1); uid <= 5; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("a%d", uid))
	}
	if err := svc.Index(testUser, testMbox, 5, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 5)
	for uid := uint32(6); uid <= 10; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("b%d", uid))
	}
	if err := svc.Index(testUser, testMbox, 10, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 10)
	if n := reads.Load(); n != 0 {
		t.Errorf("%d locked reads of the folder's messages over two healthy passes, want 0", n)
	}
}

// The recorded retractions and the noted excess of a folder deleted before its pass do not stay in
// memory: DROPFOLDER and a pass that finds no folder both clear them.
func TestTheRetractionsOfADeletedFolderAreCleared(t *testing.T) {
	gone := fts.MailboxRef{GUID: "00000000000000000000000000000077", Name: "Gone", UIDValidity: 1}
	rows := []struct {
		name  string
		clear func(*testing.T, *Service)
	}{
		{"dropfolder", func(t *testing.T, svc *Service) {
			if err := svc.DropFolder(testUser, gone); err != nil {
				t.Fatal(err)
			}
		}},
		{"a pass on a folder with no index", func(t *testing.T, svc *Service) {
			if err := svc.Index(testUser, gone, 3, 0); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			svc, _, _ := newTestService(t)
			// As yarilo-fts opens it (#993): a deleted folder is not made again.
			svc.opts.Index = file.New(file.WithNoCreate())
			svc.retract.add(jobKey{user: testUser, folder: gone.Name}, 3)
			svc.excess.due(jobKey{user: testUser, folder: gone.Name}, time.Time{}, 0)
			r.clear(t, svc)
			deadline := time.Now().Add(5 * time.Second)
			for {
				svc.retract.mu.Lock()
				svc.excess.mu.Lock()
				n := len(svc.retract.byKey) + len(svc.excess.byKey)
				svc.excess.mu.Unlock()
				svc.retract.mu.Unlock()
				if n == 0 {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("%d entries still held for the deleted folder", n)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// An excess whose EXPUNGE notice arrives before the folder's next pass is not
// reconciled: the notice removes the document, and the next pass finds the
// folder healthy and forgets the excess (#3103).
func TestAnExcessWhoseNoticeArrivesIsNotReconciled(t *testing.T) {
	svc, box, uidx := newTestService(t)
	for uid := uint32(1); uid <= 3; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("word%d", uid))
	}
	if err := svc.Index(testUser, testMbox, 3, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 3)
	guid := guidOfUID(t, uidx, 2)
	removeMessage(t, box, uidx, testMbox.Name, 2)
	reconciled := testutil.ToFloat64(metricReconciled.WithLabelValues("more documents than messages"))
	postponed := testutil.ToFloat64(metricReconcilePostponed)
	passAgain(t, svc, 3)
	if err := svc.Expunge(testUser, testMbox, 2, guid); err != nil {
		t.Fatal(err)
	}
	passAgain(t, svc, 3)
	passAgain(t, svc, 3)
	if n := docsOf(t, svc); n != 2 {
		t.Errorf("%d documents, want 2: the notice removed uid 2", n)
	}
	if got := testutil.ToFloat64(metricReconciled.WithLabelValues("more documents than messages")) - reconciled; got != 0 {
		t.Errorf("fts_index_reconciled_total{reason=more documents than messages} went up by %v, want 0", got)
	}
	if got := testutil.ToFloat64(metricReconcilePostponed) - postponed; got != 1 {
		t.Errorf("fts_index_reconcile_postponed_total went up by %v, want 1", got)
	}
	svc.excess.mu.Lock()
	left := len(svc.excess.byKey)
	svc.excess.mu.Unlock()
	if left != 0 {
		t.Errorf("%d folders still noted after a healthy pass, want 0", left)
	}
}

// A noted excess that the locked read does not confirm is forgotten: the
// snapshot was behind, and the next excess counts as a first again (#3103).
func TestAnExcessTheLockedReadDoesNotConfirmIsForgotten(t *testing.T) {
	svc, box, uidx := newTestService(t)
	for uid := uint32(1); uid <= 3; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("word%d", uid))
	}
	if err := svc.Index(testUser, testMbox, 3, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 3)
	h, err := svc.handle(testUser)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.release(h)
	j := job{id: 1, user: testUser, mbox: testMbox}
	svc.excess.due(j.key(), time.Time{}, 0)
	reconciled := testutil.ToFloat64(metricReconciled.WithLabelValues("more documents than messages"))
	// An empty snapshot: the excess is only there.
	if err := svc.opts.lockIndex(testUser, func() error { return svc.reconcileIfStale(h, j, nil, 3) }); err != nil {
		t.Fatal(err)
	}
	svc.excess.mu.Lock()
	left := len(svc.excess.byKey)
	svc.excess.mu.Unlock()
	if left != 0 {
		t.Errorf("%d folders still noted after the locked read found the folder healthy, want 0", left)
	}
	if got := testutil.ToFloat64(metricReconciled.WithLabelValues("more documents than messages")) - reconciled; got != 0 {
		t.Errorf("reconciled %v times on an excess the locked read did not confirm, want 0", got)
	}
}

// A folder's excess is reconciled by a pass that sees it fts_index_reconcile_after_ms
// after its first sighting, on the service's clock; a pass before that leaves
// the mark and its time, and the notice in between clears it (#3120).
func TestAnExcessIsReconciledTheSetTimeAfterItsFirstSighting(t *testing.T) {
	const after = 5 * time.Second
	rows := []struct {
		name       string
		after      time.Duration
		passes     []time.Duration
		noticeAt   int
		docs       uint64
		reconciled float64
		postponed  float64
		marked     bool
	}{
		{"seen again before the time", after, []time.Duration{0, after - time.Millisecond}, -1, 3, 0, 2, true},
		{"the second sighting keeps the first time", after, []time.Duration{0, after - time.Second, after}, -1, 2, 1, 2, false},
		{"seen again after the time", after, []time.Duration{0, after + time.Second}, -1, 2, 1, 1, false},
		{"0 reconciles at the second sighting", 0, []time.Duration{0, 0}, -1, 2, 1, 1, false},
		{"the notice in between clears the mark", after, []time.Duration{0, after + time.Second}, 1, 2, 0, 1, false},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			svc, box, uidx := newTestService(t)
			var now atomic.Int64
			t0 := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
			svc.opts.Clock = func() time.Time { return t0.Add(time.Duration(now.Load())) }
			svc.opts.ReconcileAfter = r.after
			for uid := uint32(1); uid <= 3; uid++ {
				saveMessage(t, box, uidx, uid, fmt.Sprintf("word%d", uid))
			}
			if err := svc.runIndex(job{user: testUser, mbox: testMbox, maxUID: 3}); err != nil {
				t.Fatal(err)
			}
			guid := guidOfUID(t, uidx, 2)
			removeMessage(t, box, uidx, testMbox.Name, 2)
			reconciled := testutil.ToFloat64(metricReconciled.WithLabelValues("more documents than messages"))
			postponed := testutil.ToFloat64(metricReconcilePostponed)
			for i, at := range r.passes {
				if i == r.noticeAt {
					if err := svc.Expunge(testUser, testMbox, 2, guid); err != nil {
						t.Fatal(err)
					}
				}
				now.Store(int64(at))
				if err := svc.runIndex(job{user: testUser, mbox: testMbox, maxUID: 3}); err != nil {
					t.Fatalf("pass at +%v: %v", at, err)
				}
			}
			if n := docsOf(t, svc); n != r.docs {
				t.Errorf("%d documents, want %d", n, r.docs)
			}
			if got := testutil.ToFloat64(metricReconciled.WithLabelValues("more documents than messages")) - reconciled; got != r.reconciled {
				t.Errorf("fts_index_reconciled_total{reason=more documents than messages} went up by %v, want %v", got, r.reconciled)
			}
			if got := testutil.ToFloat64(metricReconcilePostponed) - postponed; got != r.postponed {
				t.Errorf("fts_index_reconcile_postponed_total went up by %v, want %v", got, r.postponed)
			}
			if got := excessMarked(svc, jobKey{user: testUser, folder: testMbox.Name}); got != r.marked {
				t.Errorf("folder still marked %v, want %v", got, r.marked)
			}
		})
	}
}
