package ftsservice

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Two passes of this service meeting on one index is a wait, not an error a
// client sees: the second takes the lock after the first lets go (#1986).
func TestTwoPassesSerialiseOnTheUsersIndex(t *testing.T) {
	var mu sync.Mutex
	var live, peak int
	keys := map[string]int{}
	o := testOpts(Options{LockMailbox: func(user, folder string, fn func() error) error {
		mu.Lock()
		keys[user+"/"+folder]++
		live++
		if live > peak {
			peak = live
		}
		mu.Unlock()
		defer func() { mu.Lock(); live--; mu.Unlock() }()
		return fn()
	}})
	opts := &o

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := opts.lockIndex("u@test", func() error {
				time.Sleep(10 * time.Millisecond)
				return nil
			}); err != nil {
				t.Errorf("a pass answered an error: %v", err)
			}
		}()
	}
	wg.Wait()

	// The lock is the user's index, not a folder's: a folder in the key would
	// let two writers into one file.
	if n := keys["u@test/"]; n != 2 {
		t.Errorf("the passes took %v, want two holds of the user's index", keys)
	}
	_ = peak
}

// A database that refuses the write because another pass holds it is waited
// out, and the caller is told nothing about it.
func TestALockedDatabaseIsWaitedOutNotReported(t *testing.T) {
	attempts := 0
	o := testOpts(Options{LockMailbox: func(_, _ string, fn func() error) error { return fn() }})
	opts := &o
	err := opts.lockIndex("u@test", func() error {
		attempts++
		if attempts < 2 {
			return errors.New("xapian: DatabaseLockError: Unable to get write lock")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("the write answered %v, want the retry to have taken it", err)
	}
	if attempts != 2 {
		t.Errorf("the write was tried %d times, want a second attempt", attempts)
	}
}

// Any other error is the caller's, not something to sit on.
func TestAnOrdinaryErrorIsNotRetried(t *testing.T) {
	attempts := 0
	o := testOpts(Options{LockMailbox: func(_, _ string, fn func() error) error { return fn() }})
	opts := &o
	want := errors.New("disk is on fire")
	err := opts.lockIndex("u@test", func() error {
		attempts++
		return want
	})
	if !errors.Is(err, want) || attempts != 1 {
		t.Errorf("answered %v after %d attempts, want the error at once", err, attempts)
	}
}

// A write the database keeps refusing as locked is tried
// fts_index_db_lock_attempts times in all, and a retry is counted only before
// a try that follows it (#3095).
func TestALockedDatabaseIsTriedTheConfiguredTimes(t *testing.T) {
	for _, n := range []int{1, 2, 4} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			tries := 0
			o := testOpts(Options{DBLockAttempts: n, DBLockRetryDelay: time.Millisecond,
				LockMailbox: func(_, _ string, fn func() error) error { return fn() }})
			before := testutil.ToFloat64(metricIndexLockRetry)
			err := o.lockIndex("u@test", func() error {
				tries++
				return errors.New("xapian: DatabaseLockError: Unable to get write lock")
			})
			if err == nil || tries != n {
				t.Errorf("tried %d times and answered %v, want %d tries and the error", tries, err, n)
			}
			if got := testutil.ToFloat64(metricIndexLockRetry) - before; got != float64(n-1) {
				t.Errorf("fts_index_lock_retry_total went up by %v, want %d", got, n-1)
			}
		})
	}
}

// A service with no try for an index write, no time to close an unused handle
// or a negative reconcile wait is refused, naming the field; with one try, a
// positive time and a wait of 0 it is built (#3099, #3120).
func TestAServiceWithNoDBLockTryIsRefused(t *testing.T) {
	chain, err := language.NewMultiChain(nil, nil, nil, 100, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		attempts  int
		idle      time.Duration
		reconcile time.Duration
		field     string
	}{
		{0, time.Minute, 0, "DBLockAttempts"},
		{1, 0, 0, "HandleIdleTimeout"},
		{1, -time.Second, 0, "HandleIdleTimeout"},
		{1, time.Second, -time.Millisecond, "ReconcileAfter"},
		{1, time.Second, 0, ""},
		{1, time.Second, 5 * time.Second, ""},
	} {
		t.Run(fmt.Sprint(tc.attempts, " ", tc.idle, " ", tc.reconcile), func(t *testing.T) {
			o := testOpts(Options{Engine: stubEngine{}, Mailbox: maildir.New(), Index: fileindex.New(), Chain: chain,
				ResolveUser: func(string) (*mailbox.UserInfo, error) { return nil, errors.New("no user") }})
			o.DBLockAttempts, o.HandleIdleTimeout, o.ReconcileAfter = tc.attempts, tc.idle, tc.reconcile
			svc, err := New(o)
			if svc != nil {
				_ = svc.Close()
			}
			if refused := err != nil; refused != (tc.field != "") || (refused && !strings.Contains(err.Error(), tc.field)) {
				t.Errorf("DBLockAttempts %d, HandleIdleTimeout %v, ReconcileAfter %v: err %v, want refused naming %q", tc.attempts, tc.idle, tc.reconcile, err, tc.field)
			}
		})
	}
}
