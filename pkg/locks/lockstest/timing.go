package lockstest

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// Timing records the lease every lock request asks for, by resource; with
// Busy set it refuses every request, so a waiter shows how long it waits.
type Timing struct {
	mu   sync.Mutex
	Busy bool
	ttls map[string][]time.Duration
}

var _ locks.Locker = (*Timing)(nil)

// TTLs are the leases asked for on resources starting with prefix, in order.
func (r *Timing) TTLs(prefix string) []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []time.Duration
	for res, ttls := range r.ttls {
		if strings.HasPrefix(res, prefix) {
			out = append(out, ttls...)
		}
	}
	return out
}

// Lock implements locks.Locker.
func (r *Timing) Lock(_ context.Context, resource, owner string, ttl time.Duration) (locks.Lock, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ttls == nil {
		r.ttls = map[string][]time.Duration{}
	}
	r.ttls[resource] = append(r.ttls[resource], ttl)
	if r.Busy {
		return locks.Lock{Resource: resource, Owner: "someone-else"}, locks.ErrBusy
	}
	return locks.Lock{ID: resource, Resource: resource, Owner: owner}, nil
}

// LockShared implements locks.Locker.
func (r *Timing) LockShared(ctx context.Context, resource, owner string, ttl time.Duration) (locks.Lock, error) {
	return r.Lock(ctx, resource, owner, ttl)
}

// Unlock implements locks.Locker.
func (r *Timing) Unlock(context.Context, string) error { return nil }

// Renew implements locks.Locker.
func (r *Timing) Renew(context.Context, string, time.Duration) error { return nil }

// Subscribe implements locks.Locker; nothing is ever released.
func (r *Timing) Subscribe(context.Context, string) (<-chan locks.Event, error) {
	return make(chan locks.Event), nil
}

// Emit implements locks.Locker.
func (r *Timing) Emit(context.Context, string, locks.EventType, string) error { return nil }

// HoldsResource implements locks.Locker.
func (r *Timing) HoldsResource(string) (locks.HoldMode, bool) { return locks.HoldNone, false }

// IncrementCounter implements locks.Locker.
func (r *Timing) IncrementCounter(context.Context, string, int64) (int64, error) { return 0, nil }

// Close implements locks.Locker.
func (r *Timing) Close() error { return nil }

// CheckTimes runs op on a Timing locker and checks every lease asked for on a
// resource starting with prefix is ttl; then, unless wait is zero, it runs op
// again with every request refused and checks op fails after about wait. The
// caller sets ttl and wait to values no default has, so a site that kept a
// constant fails here.
func CheckTimes(t testing.TB, prefix string, ttl, wait time.Duration, op func(locks.Locker) error) {
	t.Helper()
	rec := &Timing{}
	if err := op(rec); err != nil {
		t.Fatalf("with the lock free: %v", err)
	}
	ttls := rec.TTLs(prefix)
	if len(ttls) == 0 {
		t.Fatalf("no lock on %q was asked for", prefix)
	}
	for _, got := range ttls {
		if got != ttl {
			t.Errorf("lease on %q: %v, want the configured %v", prefix, got, ttl)
		}
	}
	if wait == 0 {
		return
	}
	busy := &Timing{Busy: true}
	start := time.Now()
	err := op(busy)
	took := time.Since(start)
	if err == nil || took < wait/2 || took > wait+1500*time.Millisecond {
		t.Errorf("with %q held: %v after %v, want refused after about the configured wait %v", prefix, err, took, wait)
	}
}
