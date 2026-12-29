package locks_test

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
)

// A hold outlives the deadline its caller gave the wait: a renewal past it
// keeps the lock, fn's context stays live, and a second owner is kept out
// past the TTL (#2835). Before, the first renewal after the deadline failed
// before it reached the service.
func TestTheHoldOutlivesTheCallersDeadline(t *testing.T) {
	dial := lockstest.Server(t)
	l, other := dial(), dial()
	ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), "test"), 100*time.Millisecond)
	defer cancel()
	const ttl, renew = 400 * time.Millisecond, 100 * time.Millisecond
	var busy error
	err := locks.WithLock(ctx, l, "test:hold", locks.Owner("a@example.com", "s1"), ttl, renew, func(work context.Context) error {
		time.Sleep(3 * ttl / 2)
		// Past the caller's deadline and past one TTL from the start.
		_, busy = other.Lock(locks.WithSite(context.Background(), "test"), "test:hold", locks.Owner("b@example.com", "s2"), ttl)
		time.Sleep(ttl)
		return work.Err()
	})
	if err != nil {
		t.Fatalf("a hold past its caller's deadline: %v", err)
	}
	if !errors.Is(busy, locks.ErrBusy) {
		t.Fatalf("a second owner past the deadline and the TTL: %v, want busy", busy)
	}
}

// A caller that cancels still stops the work under the lock: a stopped job
// must stop (#2835).
func TestACancelledCallerStillStopsTheWork(t *testing.T) {
	l := lockstest.Server(t)()
	ctx, cancel := context.WithCancel(locks.WithSite(context.Background(), "test"))
	time.AfterFunc(100*time.Millisecond, cancel)
	err := locks.WithLock(ctx, l, "test:cancel", locks.Owner("a@example.com", "s1"), time.Second, 300*time.Millisecond, func(work context.Context) error {
		select {
		case <-work.Done():
			return work.Err()
		case <-time.After(3 * time.Second):
			return errors.New("the work was not stopped")
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled caller: %v, want the work cancelled", err)
	}
}

// A caller with no deadline that cancels is seen by the work's next check,
// not some time later: a stopped job does no more work (#3074).
func TestACancelReachesTheWorkAtOnce(t *testing.T) {
	l := lockstest.Server(t)()
	ctx, cancel := context.WithCancel(locks.WithSite(context.Background(), "test"))
	defer cancel()
	err := locks.WithLock(ctx, l, "test:cancel-now", locks.Owner("a@example.com", "s1"), time.Second, 300*time.Millisecond, func(work context.Context) error {
		cancel()
		return work.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the work's check right after the cancel: %v, want cancelled", err)
	}
}

// failingRenewals fails every renewal while fail says so, with err.
type failingRenewals struct {
	locks.Locker
	fail  func() bool
	err   error
	tried atomic.Int64
}

func (f *failingRenewals) Renew(ctx context.Context, id string, ttl time.Duration) error {
	f.tried.Add(1)
	if f.fail() {
		return f.err
	}
	return f.Locker.Renew(ctx, id, ttl)
}

// One renewal that fails in the middle of a hold is tried again: the lock is
// still the holder's, and the hold goes on (#2835).
func TestOneFailedRenewalDoesNotEndTheHold(t *testing.T) {
	dial := lockstest.Server(t)
	var n atomic.Int64
	l := &failingRenewals{Locker: dial(), err: errors.New("locks: service unavailable: blip"),
		fail: func() bool { return n.Add(1) == 2 }}
	other := dial()
	const ttl, renew = 300 * time.Millisecond, 100 * time.Millisecond
	var busy error
	err := locks.WithLock(locks.WithSite(context.Background(), "test"), l, "test:blip", locks.Owner("a@example.com", "s1"), ttl, renew, func(work context.Context) error {
		time.Sleep(3 * ttl)
		_, busy = other.Lock(locks.WithSite(context.Background(), "test"), "test:blip", locks.Owner("b@example.com", "s2"), ttl)
		return work.Err()
	})
	if err != nil {
		t.Fatalf("a hold with one failed renewal: %v", err)
	}
	if !errors.Is(busy, locks.ErrBusy) {
		t.Fatalf("a second owner after the failed renewal: %v, want busy", busy)
	}
}

// A service out longer than the TTL ends the hold, at the TTL after the last
// renewal that went through, not at the first that failed (#2835).
func TestAServiceOutPastTheTTLEndsTheHold(t *testing.T) {
	var out atomic.Bool
	l := &failingRenewals{Locker: lockstest.Server(t)(), err: errors.New("locks: service unavailable: down"),
		fail: out.Load}
	const ttl, renew = 600 * time.Millisecond, 100 * time.Millisecond
	var cut time.Duration
	err := locks.WithLock(locks.WithSite(context.Background(), "test"), l, "test:down", locks.Owner("a@example.com", "s1"), ttl, renew, func(work context.Context) error {
		time.Sleep(250 * time.Millisecond) // renewed twice
		out.Store(true)
		down := time.Now()
		select {
		case <-work.Done():
			cut = time.Since(down)
		case <-time.After(5 * ttl):
		}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "renew failed") {
		t.Fatalf("a hold whose service stayed out past the TTL: %v, want renew failed", err)
	}
	// The last renewal that went through was at most one beat before the
	// outage: the hold ends between TTL less that beat and TTL.
	if cut < ttl-renew-50*time.Millisecond || cut > ttl+50*time.Millisecond {
		t.Fatalf("the hold ended %v into the outage, want about the TTL (%v) after the last renewal", cut, ttl)
	}
	if l.tried.Load() < 5 {
		t.Fatalf("%d renewals tried, want the failed ones tried again", l.tried.Load())
	}
}

// A service that answers the lock expired ends the hold at once: it is no
// longer the holder's (#2835).
func TestAnExpiredAnswerEndsTheHoldAtOnce(t *testing.T) {
	var gone atomic.Bool
	l := &failingRenewals{Locker: lockstest.Server(t)(), err: locks.ErrExpired, fail: gone.Load}
	const ttl, renew = 3 * time.Second, 100 * time.Millisecond
	var cut time.Duration
	err := locks.WithLock(locks.WithSite(context.Background(), "test"), l, "test:expired", locks.Owner("a@example.com", "s1"), ttl, renew, func(work context.Context) error {
		gone.Store(true)
		start := time.Now()
		select {
		case <-work.Done():
			cut = time.Since(start)
		case <-time.After(ttl):
		}
		return nil
	})
	if !errors.Is(err, locks.ErrExpired) {
		t.Fatalf("a hold answered expired: %v", err)
	}
	if cut == 0 || cut > 2*renew+50*time.Millisecond {
		t.Fatalf("the hold ended %v after the lock expired, want at the next renewal", cut)
	}
}

// Every hold is taken and renewed through the helper, which takes no deadline
// from its caller: outside this package nothing takes, renews or releases a
// lock itself (#2835).
func TestNoCallerTakesOrRenewsALockItself(t *testing.T) {
	root := filepath.Join("..", "..")
	var found []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", "testdata":
				return filepath.SkipDir
			}
			if rel, _ := filepath.Rel(root, path); rel == filepath.Join("pkg", "locks") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, _ := sel.X.(*ast.Ident)
			direct := false
			switch name := sel.Sel.Name; {
			case pkg != nil && pkg.Name == "locks":
				direct = name == "Acquire" || name == "AcquireShared"
			case pkg != nil && pkg.Name == "warden":
				// warden.Renew renews a login session, not a lock.
			default:
				// The Locker's own methods: Lock and LockShared(ctx, resource,
				// owner, ttl), Renew(ctx, id, ttl), Unlock(ctx, id).
				direct = (name == "Lock" || name == "LockShared") && len(call.Args) == 4 ||
					name == "Renew" && len(call.Args) == 3 ||
					name == "Unlock" && len(call.Args) == 2
			}
			if direct {
				found = append(found, fset.Position(call.Pos()).String())
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Fatalf("a lock taken, renewed or released outside the helper: %v", found)
	}
}

// Check passes while the goroutine's locks are its own and refuses once one
// went a TTL without a renewal, so a write about to become visible is
// refused (#2835).
func TestCheckRefusesOnceTheLockIsNotTheHolders(t *testing.T) {
	var out atomic.Bool
	l := &failingRenewals{Locker: lockstest.Server(t)(), err: errors.New("locks: service unavailable: down"), fail: out.Load}
	if err := locks.Check(); err != nil {
		t.Fatalf("no hold: %v", err)
	}
	const ttl, renew = 400 * time.Millisecond, 100 * time.Millisecond
	_ = locks.WithLock(locks.WithSite(context.Background(), "test"), l, "test:check", locks.Owner("a@example.com", "s1"), ttl, renew, func(context.Context) error {
		time.Sleep(250 * time.Millisecond)
		if err := locks.Check(); err != nil {
			t.Errorf("a hold renewed in time: %v", err)
		}
		out.Store(true)
		time.Sleep(ttl + renew)
		if err := locks.Check(); !errors.Is(err, locks.ErrHoldLost) {
			t.Errorf("a hold not renewed for a TTL: %v, want ErrHoldLost", err)
		}
		// Another goroutine holds nothing.
		done := make(chan error, 1)
		go func() { done <- locks.Check() }()
		if err := <-done; err != nil {
			t.Errorf("another goroutine: %v", err)
		}
		return nil
	})
	if err := locks.Check(); err != nil {
		t.Fatalf("after the release: %v", err)
	}
}

// oldestHold is the age of the oldest hold of class this process reports.
func oldestHold(t *testing.T, class string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "yarilo_locks_client_hold_oldest_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "class" && l.GetValue() == class {
					return m.GetGauge().GetValue()
				}
			}
		}
	}
	t.Fatalf("no yarilo_locks_client_hold_oldest_seconds for class %s", class)
	return 0
}

// The age of the oldest hold grows while a lock is held and reads 0 once it
// is released: what the chart's alert on a hung holder reads (#2835).
func TestTheOldestHoldGaugeGrowsAndReturnsToZero(t *testing.T) {
	l := lockstest.Server(t)()
	if got := oldestHold(t, "mbox"); got != 0 {
		t.Fatalf("before any hold: %v", got)
	}
	h, err := locks.Take(locks.WithSite(context.Background(), "test"), l, "mbox:alice@example.com:Work", locks.Owner("a@example.com", "s1"), time.Second, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	first := oldestHold(t, "mbox")
	time.Sleep(300 * time.Millisecond)
	second := oldestHold(t, "mbox")
	if first < 0.15 || second < first+0.25 {
		t.Fatalf("while held: %v then %v, want it to grow with the hold", first, second)
	}
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	if got := oldestHold(t, "mbox"); got != 0 {
		t.Fatalf("after the release: %v, want 0", got)
	}
}

// TryTake answers a held resource at once with ErrBusy, and its own hold is
// renewed past the TTL until it is released.
func TestTryTakeNeverWaits(t *testing.T) {
	dial := lockstest.Server(t)
	l, other := dial(), dial()
	ctx := locks.WithSite(context.Background(), "test")
	const ttl = 300 * time.Millisecond
	h, err := locks.TryTake(ctx, l, "test:try", locks.Owner("a@example.com", "s1"), ttl)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := locks.TryTake(ctx, other, "test:try", locks.Owner("b@example.com", "s2"), ttl); !errors.Is(err, locks.ErrBusy) {
		t.Fatalf("a held resource answered %v, want busy", err)
	}
	if waited := time.Since(start); waited > ttl {
		t.Errorf("the refusal took %v, longer than the lease", waited)
	}
	time.Sleep(2 * ttl)
	if _, err := other.Lock(ctx, "test:try", locks.Owner("b@example.com", "s2"), ttl); !errors.Is(err, locks.ErrBusy) {
		t.Fatalf("past two leases the hold was not renewed: %v", err)
	}
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := locks.TryTake(ctx, other, "test:try", locks.Owner("b@example.com", "s2"), ttl); err != nil {
		t.Errorf("after the release: %v", err)
	}
}
