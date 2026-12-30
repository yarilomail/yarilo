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

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// heldIndex makes the user's index lock look held while held is set: a waiting
// lock waits wait and is refused, a try is refused at once.
func heldIndex(svc *Service, held *atomic.Bool, wait time.Duration) {
	svc.opts.LockMailbox = func(_, _ string, fn func() error) error {
		if held.Load() {
			time.Sleep(wait)
			return fmt.Errorf("test: %w", locks.ErrBusy)
		}
		return fn()
	}
	svc.opts.TryLockMailbox = func(_, _ string, fn func() error) error {
		if held.Load() {
			return fmt.Errorf("test: %w", locks.ErrBusy)
		}
		return fn()
	}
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
	var held atomic.Bool
	heldIndex(svc, &held, 2*time.Second)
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
	held.Store(true)

	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go ftsproto.Serve(ln, svc) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	pool := ftsproto.NewPool(ln.Addr().String(), nil, 4, time.Second)
	t.Cleanup(func() { pool.Close() }) //nolint:errcheck

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for uid := uint32(1); uid <= 8; uid++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t0 := time.Now()
			err := pool.Expunge(testUser, testMbox, uid, guids[uid])
			if took := time.Since(t0); err == nil && took > 500*time.Millisecond {
				err = fmt.Errorf("uid %d answered after %v", uid, took)
			}
			errs <- err
		}()
	}
	t0 := time.Now()
	if _, err := pool.Status(testUser, testMbox); err != nil || time.Since(t0) > 500*time.Millisecond {
		t.Errorf("STATUS with the notices: %v after %v, want an answer at once", err, time.Since(t0))
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("expunge: %v", err)
		}
	}

	held.Store(false)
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
	var held atomic.Bool
	heldIndex(svc, &held, 20*time.Millisecond)
	t.Cleanup(func() { held.Store(false) })
	saveMessage(t, box, uidx, 1, "kept")
	held.Store(true)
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
// refused - is removed by the folder's next pass, which finds more documents
// than messages.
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
	if n := docsOf(t, svc); n != 2 {
		t.Errorf("%d documents after the pass, want 2: uid 3 and 4", n)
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
