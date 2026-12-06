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
	"testing"
	"time"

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

// Every hold renews through the helper, which takes no deadline from its
// caller: outside this package nothing calls a lock's Renew itself (#2835).
func TestNoCallerRenewsALockItself(t *testing.T) {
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
			// Locker.Renew(ctx, lockID, ttl). warden.Renew renews a login
			// session, not a lock.
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Renew" && len(call.Args) == 3 {
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "warden" {
					return true
				}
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
		t.Fatalf("a lock renewed outside the helper, with whatever deadline its caller has: %v", found)
	}
}
