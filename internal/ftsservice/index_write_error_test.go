//go:build flatcurve

package ftsservice

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	xapian "github.com/0kaba0hub/go-xapian"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

// lockedEngine is a real engine whose writes meet another process's lock:
// fail says, per write, whether this one is refused.
type lockedEngine struct {
	fts.Engine
	mu   sync.Mutex
	fail func(uid uint32, commit bool) bool
	hits int
	err  string // the lock when empty
}

func (e *lockedEngine) refuse(uid uint32, commit bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.fail(uid, commit) {
		return nil
	}
	e.hits++
	if e.err != "" {
		return fts.AsWriteError(errors.New(e.err))
	}
	return fts.AsWriteError(errors.New("xapian: DatabaseLockError: Unable to get write lock on current.1: already locked"))
}

func (e *lockedEngine) OpenUser(ctx context.Context, u fts.UserRef) (fts.UserIndex, error) {
	ui, err := e.Engine.OpenUser(ctx, u)
	return &lockedIndex{UserIndex: ui, e: e}, err
}

type lockedIndex struct {
	fts.UserIndex
	e *lockedEngine
}

func (i *lockedIndex) BeginUpdate(m fts.MailboxRef) (fts.Update, error) {
	up, err := i.UserIndex.BeginUpdate(m)
	return &lockedUpdate{Update: up, e: i.e}, err
}

func (i *lockedIndex) Rescan(m fts.MailboxRef, present []fts.Copy) ([]uint32, error) {
	missing, err := i.UserIndex.Rescan(m, present)
	if err == nil {
		err = i.e.refuse(0, true)
	}
	return missing, err
}

type lockedUpdate struct {
	fts.Update
	e   *lockedEngine
	uid uint32
}

// As in the engine, the document of one message is written at the first key of
// the next, so a refusal there costs the one before.
func (u *lockedUpdate) SetBuildKey(k fts.BuildKey) (bool, error) {
	if u.uid != 0 && k.UID != u.uid {
		if err := u.e.refuse(k.UID, false); err != nil {
			return false, err
		}
	}
	u.uid = k.UID
	return u.Update.SetBuildKey(k)
}

func (u *lockedUpdate) Commit() error {
	if err := u.e.refuse(u.uid, true); err != nil {
		return err
	}
	return u.Update.Commit()
}

func (u *lockedUpdate) Rollback() error {
	u.uid = 0
	return u.Update.Rollback()
}

// An index write that fails loses no message, whether another process holds the
// index or the disk is full: each is found once a write succeeds, none is
// counted as skipped, and each is counted as indexed once (#3133).
func TestAFailedIndexWriteLosesNoMessage(t *testing.T) {
	const n = 5 // a batch is two messages: commits after 2, 4 and at the end
	const full = "xapian: DatabaseError: Error writing block: No space left on device"
	key := func(at uint32) func(uint32, bool) bool {
		return func(uid uint32, c bool) bool { return !c && uid == at }
	}
	commit := func(at uint32) func(uint32, bool) bool {
		return func(uid uint32, c bool) bool { return c && uid == at }
	}
	for _, tc := range []struct {
		name    string
		err     string
		at      func(uid uint32, commit bool) bool
		refused int
		defers  float64
		errs    float64
	}{
		{"locked, waited out within the pass", "", key(2), 1, 0, 0},
		{"locked at the first write, longer than the pass waits", "", key(2), 3, 1, 0},
		{"locked after a commit", "", key(4), 3, 1, 0},
		{"locked at the last commit", "", commit(n), 3, 1, 0},
		{"disk full at a message", full, key(2), 1, 1, 1},
		{"disk full after a commit", full, key(4), 2, 2, 2},
		{"disk full at a batch commit", full, commit(2), 1, 1, 1},
		{"disk full at the last commit", full, commit(n), 1, 1, 1},
		{"engine handle closed", "xapian: DatabaseClosedError: Database has been closed", key(4), 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, box, uidx := newTestService(t)
			svc.opts.DBLockRetryDelay, svc.opts.BusyRetryDelay = time.Millisecond, time.Millisecond
			eng := &lockedEngine{Engine: svc.opts.Engine, err: tc.err}
			eng.fail = func(uid uint32, c bool) bool { return eng.hits < tc.refused && tc.at(uid, c) }
			svc.opts.Engine = eng
			for uid := uint32(1); uid <= n; uid++ {
				saveMessage(t, box, uidx, uid, fmt.Sprintf("marker%d", uid))
			}
			skipped := testutil.ToFloat64(metricIndexSkipped.WithLabelValues("other"))
			errs := testutil.ToFloat64(metricIndexErrors)
			deferred, indexed := testutil.ToFloat64(metricIndexDeferred), testutil.ToFloat64(metricIndexMessages)
			if err := svc.Index(testUser, testMbox, n, 0); err != nil {
				t.Fatal(err)
			}
			waitIndexed(t, svc, n)
			svc.Close() //nolint:errcheck // the pass has counted by now
			if eng.hits != tc.refused {
				t.Errorf("%d writes refused, want %d: the row did not stage its lock", eng.hits, tc.refused)
			}
			if got := testutil.ToFloat64(metricIndexSkipped.WithLabelValues("other")) - skipped; got != 0 {
				t.Errorf("%v messages skipped, want none", got)
			}
			if got := testutil.ToFloat64(metricIndexDeferred) - deferred; got != tc.defers {
				t.Errorf("%v passes deferred, want %v", got, tc.defers)
			}
			if got := testutil.ToFloat64(metricIndexErrors) - errs; got != tc.errs {
				t.Errorf("%v index errors, want %v", got, tc.errs)
			}
			if got := testutil.ToFloat64(metricIndexMessages) - indexed; got != n {
				t.Errorf("%v messages counted as indexed, want %d", got, n)
			}
			again := reopened(t, svc)
			for uid := uint32(1); uid <= n; uid++ {
				res, err := again.Lookup(testUser, testMbox, lookupWord(fmt.Sprintf("marker%d", uid)))
				if err != nil || len(res.Definite) != 1 || res.Definite[0] != uid {
					t.Errorf("uid %d: found %v, %v", uid, res, err)
				}
			}
		})
	}
}

// reopened is a second service on the same store, once the first has closed.
func reopened(t *testing.T, old *Service) *Service {
	t.Helper()
	o := old.opts
	if e, ok := o.Engine.(*lockedEngine); ok {
		o.Engine = e.Engine
	}
	svc, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() }) //nolint:errcheck
	return svc
}

// The same with the database's own lock, held by another writer until the pass
// has been deferred at least once.
func TestAnIndexHeldByAnotherWriterLosesNoMessage(t *testing.T) {
	svc, box, uidx, root := newTestServiceIn(t)
	svc.opts.DBLockRetryDelay, svc.opts.BusyRetryDelay = time.Millisecond, 20*time.Millisecond
	saveMessage(t, box, uidx, 1, "marker1")
	if err := svc.Index(testUser, testMbox, 1, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexed(t, svc, 1)
	svc.evict(testUser)
	var shards []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr == nil && d.IsDir() && strings.HasPrefix(d.Name(), "current.") {
			shards = append(shards, p)
		}
		return werr
	})
	if err != nil || len(shards) != 1 {
		t.Fatalf("shards %v, %v", shards, err)
	}
	holder, err := xapian.OpenWDB(shards[0])
	if err != nil {
		t.Fatal(err)
	}
	if second, serr := xapian.OpenWDB(shards[0]); serr == nil {
		second.Close()
		holder.Close()
		t.Skip("this platform's Xapian lets two writers open one shard")
	}
	for uid := uint32(2); uid <= 4; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("marker%d", uid))
	}
	deferred := testutil.ToFloat64(metricIndexDeferred)
	if err := svc.Index(testUser, testMbox, 4, 0); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); testutil.ToFloat64(metricIndexDeferred) == deferred; {
		if time.Now().After(end) {
			t.Fatal("the pass was never deferred while the index was held")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st, serr := svc.Status(testUser, testMbox); serr != nil || st.LastUID != 1 {
		t.Errorf("checkpoint %d, %v while the index is held, want 1", st.LastUID, serr)
	}
	holder.Close()
	waitIndexed(t, svc, 4)
	for uid := uint32(1); uid <= 4; uid++ {
		res, lerr := svc.Lookup(testUser, testMbox, lookupWord(fmt.Sprintf("marker%d", uid)))
		if lerr != nil || len(res.Definite) != 1 || res.Definite[0] != uid {
			t.Errorf("uid %d: found %v, %v", uid, res, lerr)
		}
	}
}

// A user's rescan refused at its second folder runs again and names each once.
func TestARescanRetriedOnALockNamesAFolderOnce(t *testing.T) {
	svc, box, uidx := newTestService(t)
	svc.opts.DBLockRetryDelay = time.Millisecond
	rescans := 0
	// uid 0 is a rescan: the first folder queues a pass, whose writes are not counted.
	eng := &lockedEngine{Engine: svc.opts.Engine, fail: func(uid uint32, _ bool) bool {
		if uid == 0 {
			rescans++
		}
		return uid == 0 && rescans == 2
	}}
	svc.opts.Engine = eng
	saveMessage(t, box, uidx, 1, "marker1")
	if err := box.Create("Second"); err != nil {
		t.Fatal(err)
	}
	names, err := svc.RescanUser(testUser)
	if err != nil || eng.hits != 1 {
		t.Fatalf("rescan: %v, %d refusals", err, eng.hits)
	}
	slices.Sort(names)
	if got := strings.Join(names, ","); got != "INBOX,Second" {
		t.Errorf("rescanned %q, want each folder once", got)
	}
}

// A pass whose writes keep failing is given up with its checkpoint where it
// was, and the folder's next pass indexes every message.
func TestAPassGivenUpOnWriteErrorsKeepsTheCheckpoint(t *testing.T) {
	svc, box, uidx := newTestService(t)
	svc.opts.BusyRetries, svc.opts.BusyRetryDelay = 2, time.Millisecond
	broken := true
	eng := &lockedEngine{Engine: svc.opts.Engine, err: "xapian: DatabaseError: No space left on device",
		fail: func(uint32, bool) bool { return broken }}
	svc.opts.Engine = eng
	for uid := uint32(1); uid <= 3; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("marker%d", uid))
	}
	before := testutil.ToFloat64(metricIndexDropped)
	if err := svc.Index(testUser, testMbox, 3, 0); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); testutil.ToFloat64(metricIndexDropped) == before; {
		if time.Now().After(end) {
			t.Fatal("the pass was never given up")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st, err := svc.Status(testUser, testMbox); err != nil || st.LastUID != 0 {
		t.Errorf("checkpoint %d, %v after the pass was given up, want 0", st.LastUID, err)
	}
	eng.mu.Lock()
	broken = false
	eng.mu.Unlock()
	if err := svc.Index(testUser, testMbox, 3, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexed(t, svc, 3)
	for uid := uint32(1); uid <= 3; uid++ {
		res, err := svc.Lookup(testUser, testMbox, lookupWord(fmt.Sprintf("marker%d", uid)))
		if err != nil || len(res.Definite) != 1 || res.Definite[0] != uid {
			t.Errorf("uid %d: found %v, %v", uid, res, err)
		}
	}
}
