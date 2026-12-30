package locks

import (
	"context"
	"testing"
	"time"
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
// past defaultWaitLimit too; one that names neither waits the default.
func TestTheServerWaitIsTheCallersLimit(t *testing.T) {
	rows := []struct {
		name      string
		deadline  time.Duration
		waitLimit time.Duration
		want      time.Duration
	}{
		{"neither", 0, 0, defaultWaitLimit},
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
