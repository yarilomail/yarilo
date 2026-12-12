package mailops

import (
	"context"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
)

// countsWrite reads the summary write histogram for one part and caller.
func countsWrite(t *testing.T, part, caller string) (n uint64, sum float64) {
	t.Helper()
	var m dto.Metric
	h, err := metricCountsWrite.GetMetricWithLabelValues(part, caller)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.(interface{ Write(*dto.Metric) error }).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
}

// The summary write is observed in its two parts (#2823): a flush that waits
// for a held thread lock shows the wait as lock_wait and its work as write; a
// save's rows inside its thread record show as a write of thread_hold.
func TestTheSummaryWriteIsObservedInItsParts(t *testing.T) {
	dial := lockstest.Server(t)

	box, o, _ := openUser(t, dial, "waits@example.com", t.TempDir())
	o.cfg.Threads = nil // the rows go through the flush, not a thread record
	ctx := locks.WithSite(context.Background(), "test")
	holder := dial()
	held, err := holder.Lock(ctx, locks.ThreadsKey("waits@example.com"), locks.Owner("waits@example.com", "other"), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Released 300 ms after the flush asks for the lock, not after the save
	// starts: what the save does before its flush is no part of the wait.
	asked := make(chan struct{})
	o.cfg.Locker = &firstAsk{Locker: o.cfg.Locker, resource: locks.ThreadsKey("waits@example.com"), asked: asked}
	go func() {
		<-asked
		time.Sleep(300 * time.Millisecond)
		_ = holder.Unlock(ctx, held.ID)
	}()
	waitN, waitSum := countsWrite(t, "lock_wait", countsFlush)
	writeN, _ := countsWrite(t, "write", countsFlush)
	save(t, o, box, "INBOX", 2)
	n, sum := countsWrite(t, "lock_wait", countsFlush)
	if n <= waitN || sum-waitSum < 0.2 {
		t.Errorf("lock_wait/flush: %d samples summing %.3fs more, want one of about 0.3s", n-waitN, sum-waitSum)
	}
	if n, _ := countsWrite(t, "write", countsFlush); n <= writeN {
		t.Error("write/flush: no sample for the flush's write")
	}

	box2, o2, _ := openUser(t, dial, "holds@example.com", t.TempDir())
	holdN, _ := countsWrite(t, "write", countsThreadHold)
	save(t, o2, box2, "INBOX", 2)
	if n, _ := countsWrite(t, "write", countsThreadHold); n <= holdN {
		t.Error("write/thread_hold: no sample for the save's rows inside its thread record")
	}
}

// firstAsk closes asked at the first request for resource.
type firstAsk struct {
	locks.Locker
	resource string
	once     sync.Once
	asked    chan struct{}
}

func (f *firstAsk) Lock(ctx context.Context, resource, owner string, ttl time.Duration) (locks.Lock, error) {
	if resource == f.resource {
		f.once.Do(func() { close(f.asked) })
	}
	return f.Locker.Lock(ctx, resource, owner, ttl)
}
