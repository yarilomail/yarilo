//go:build flatcurve

package ftsservice

import (
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	xapian "github.com/0kaba0hub/go-xapian"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// writeLockFree says whether another writer can open the user's write shard,
// as the yarilo-fts of another backend would.
func writeLockFree(t *testing.T, root string) bool {
	t.Helper()
	shard := ""
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && strings.HasPrefix(d.Name(), "current.") {
			shard = p
		}
		return err
	}); err != nil || shard == "" {
		t.Fatalf("no write shard under %s: %v", root, err)
	}
	w, err := xapian.OpenWDB(shard)
	if err != nil {
		if !strings.Contains(err.Error(), "DatabaseLockError") {
			t.Fatal(err)
		}
		return false
	}
	w.Close()
	return true
}

// clock is a time the row moves.
type clock struct{ ns atomic.Int64 }

func (c *clock) now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *clock) forward(d time.Duration) { c.ns.Add(int64(d)) }

// A user's write lock is given up once nothing was written for WriteIdle, and
// not before; the index stays open, and the next message is indexed (#3133).
func TestAnIdleIndexGivesUpItsWriteLock(t *testing.T) {
	for _, tc := range []struct {
		name string
		idle time.Duration
		pass time.Duration
		free bool
	}{
		{"idle for the time", time.Second, time.Second, true},
		{"written within the time", time.Second, 999 * time.Millisecond, false},
		{"0 keeps the lock", 0, time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, box, uidx, root := newTestServiceIn(t)
			var c clock
			c.forward(time.Hour)
			svc.opts.Clock, svc.opts.WriteIdle = c.now, tc.idle
			saveMessage(t, box, uidx, 1, "marker1")
			if err := svc.Index(testUser, testMbox, 1, 0); err != nil {
				t.Fatal(err)
			}
			waitIndexed(t, svc, 1)
			h := waitWritten(t, svc)
			if writeLockFree(t, root) {
				t.Skip("this platform's Xapian lets two writers open one shard")
			}
			before := testutil.ToFloat64(metricWriteReleased)
			c.forward(tc.pass)
			svc.releaseIdleWrites()
			svc.releaseIdleWrites() // nothing left to give up
			if got := writeLockFree(t, root); got != tc.free {
				t.Errorf("write lock free %v, want %v", got, tc.free)
			}
			want := 0.0
			if tc.free {
				want = 1
			}
			if got := testutil.ToFloat64(metricWriteReleased) - before; got != want {
				t.Errorf("released counter went up by %v, want %v", got, want)
			}
			svc.mu.Lock()
			if svc.users[testUser] != h || h.inUse != 0 {
				t.Errorf("handle kept %v, in use %d; want the same handle, unused", svc.users[testUser] == h, h.inUse)
			}
			svc.mu.Unlock()
			saveMessage(t, box, uidx, 2, "marker2")
			if err := svc.Index(testUser, testMbox, 2, 0); err != nil {
				t.Fatal(err)
			}
			waitIndexed(t, svc, 2)
			for uid, word := range map[uint32]string{1: "marker1", 2: "marker2"} {
				res, err := svc.Lookup(testUser, testMbox, lookupWord(word))
				if err != nil || len(res.Definite) != 1 || res.Definite[0] != uid {
					t.Errorf("uid %d: found %v, %v", uid, res, err)
				}
			}
		})
	}
}

// waitWritten waits until the pass has let go of the user's handle.
func waitWritten(t *testing.T, svc *Service) *userHandle {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		svc.mu.Lock()
		h := svc.users[testUser]
		ok := h != nil && h.writing == 0 && h.inUse == 0 && !h.wrote.IsZero()
		svc.mu.Unlock()
		if ok {
			return h
		}
	}
	t.Fatal("the pass never let go of the handle")
	return nil
}

// A pass that writes keeps its lock however long it takes.
func TestAPassInProgressKeepsItsWriteLock(t *testing.T) {
	svc, box, uidx, root := newTestServiceIn(t)
	var c clock
	c.forward(time.Hour)
	svc.opts.Clock, svc.opts.WriteIdle = c.now, time.Second
	saveMessage(t, box, uidx, 1, "marker1")
	if err := svc.Index(testUser, testMbox, 1, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexed(t, svc, 1)
	waitWritten(t, svc)
	if writeLockFree(t, root) {
		t.Skip("this platform's Xapian lets two writers open one shard")
	}
	held := make(chan bool, 1)
	svc.opts.afterList = func() {
		c.forward(time.Hour)
		svc.releaseIdleWrites()
		held <- !writeLockFree(t, root)
	}
	saveMessage(t, box, uidx, 2, "marker2")
	if err := svc.Index(testUser, testMbox, 2, 0); err != nil {
		t.Fatal(err)
	}
	if !<-held {
		t.Error("the lock was given up under a pass")
	}
	waitIndexed(t, svc, 2)
}

// The service itself gives up an idle lock, with no call from outside.
func TestTheWriteSweeperRuns(t *testing.T) {
	old, box, uidx, _ := newTestServiceIn(t)
	o := old.opts
	old.Close() //nolint:errcheck
	o.WriteIdle = 4 * time.Millisecond
	svc, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() }) //nolint:errcheck
	before := testutil.ToFloat64(metricWriteReleased)
	saveMessage(t, box, uidx, 1, "marker1")
	if err := svc.Index(testUser, testMbox, 1, 0); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); testutil.ToFloat64(metricWriteReleased) == before; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the idle lock was never given up")
		}
	}
	o.WriteIdle = -1
	if _, err := New(o); err == nil || !strings.Contains(err.Error(), "WriteIdle") {
		t.Errorf("a negative WriteIdle: %v, want refused by name", err)
	}
}
