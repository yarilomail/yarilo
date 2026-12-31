package locks

import (
	"context"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// limitRecorder is a waiting Locker that records the limit it was asked to
// wait and refuses at once.
type limitRecorder struct {
	Locker
	limit time.Duration
}

func (r *limitRecorder) LockWaiting(_ context.Context, resource, _ string, _, limit time.Duration, _ bool) (Lock, error) {
	r.limit = limit
	return Lock{Resource: resource}, ErrBusy
}

// A caller that names its limit or its deadline waits that long on the server,
// past locks_client_default_wait too; one that names neither waits that key.
func TestTheServerWaitIsTheCallersLimit(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.DefaultWait = 7 * time.Second })
	rows := []struct {
		name      string
		deadline  time.Duration
		waitLimit time.Duration
		want      time.Duration
	}{
		{"neither", 0, 0, 7 * time.Second},
		{"a limit past the default", 0, 80 * time.Second, 80 * time.Second},
		{"a limit under the default", 0, 2 * time.Second, 2 * time.Second},
		{"a deadline past the default", 35 * time.Second, 0, 35 * time.Second},
		{"a deadline before the limit", 10 * time.Second, 80 * time.Second, 10 * time.Second},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			ctx := WithSite(context.Background(), "test")
			if r.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, r.deadline)
				defer cancel()
			}
			rec := &limitRecorder{}
			_, _ = acquireWithin(ctx, rec, "r", "test.bin/1/u@example.com/a", time.Minute, r.waitLimit)
			if d := r.want - rec.limit; d < 0 || d > time.Second {
				t.Errorf("the server was asked to wait %v, want %v", rec.limit, r.want)
			}
		})
	}
}

// busyCounter is a Locker on a service with no queue that is always busy.
type busyCounter struct {
	Locker
	tries int
}

func (b *busyCounter) Lock(_ context.Context, resource, _ string, _ time.Duration) (Lock, error) {
	b.tries++
	return Lock{Resource: resource}, ErrBusy
}

// The pause between tries on a service with no queue grows up to
// locks_client_busy_backoff_max_ms and no further.
func TestTheBusyBackoffStopsAtItsKey(t *testing.T) {
	rows := []struct {
		name     string
		max      time.Duration
		min, top int
	}{
		{"1 ms", time.Millisecond, 50, 1 << 30},
		{"100 ms", 100 * time.Millisecond, 1, 15},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			locktimestest.With(t, func(lt *locktimes.Times) { lt.BusyBackoffMax = r.max })
			b := &busyCounter{}
			ctx, cancel := context.WithTimeout(WithSite(context.Background(), "test"), 200*time.Millisecond)
			defer cancel()
			_, _ = Acquire(ctx, b, "r", "test.bin/1/u@example.com/a", time.Minute)
			if b.tries < r.min || b.tries > r.top {
				t.Errorf("%d tries in 200 ms, want %d to %d", b.tries, r.min, r.top)
			}
		})
	}
}

// The first pause is locks_client_busy_backoff_min_ms: with it equal to the max,
// every pause is that long from the first try on (#3100).
func TestTheBusyBackoffStartsAtItsKey(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.BusyBackoffMin, lt.BusyBackoffMax = 50*time.Millisecond, 50*time.Millisecond
	})
	b := &busyCounter{}
	ctx, cancel := context.WithTimeout(WithSite(context.Background(), "test"), 200*time.Millisecond)
	defer cancel()
	_, _ = Acquire(ctx, b, "r", "test.bin/1/u@example.com/a", time.Minute)
	if b.tries < 3 || b.tries > 6 {
		t.Errorf("%d tries in 200 ms with every pause about 50 ms, want 3 to 6", b.tries)
	}
}
