package ftsservice

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// fts_index_busy_retries 2: the pass is deferred at its first busy attempt and
// dropped at the second, not before (#3064).
func TestTheBusyRetryCountDropsThePassOnTime(t *testing.T) {
	// The retries never fire inside the test.
	s := &Service{queue: newQueue(), opts: Options{BusyRetries: 2, BusyRetryDelay: time.Hour, BusyRetryMaxDelay: time.Hour}}
	for _, tc := range []struct {
		attempt  int
		deferred bool
	}{
		{0, true},
		{1, false},
	} {
		before := testutil.ToFloat64(metricIndexDropped)
		j := job{user: "u", mbox: fts.MailboxRef{Name: "INBOX"}, attempt: tc.attempt}
		if got := s.deferJob(j, locks.ErrBusy); got != tc.deferred {
			t.Errorf("busy attempt %d: deferred %v, want %v", tc.attempt+1, got, tc.deferred)
		}
		want := before
		if !tc.deferred {
			want++
		}
		if got := testutil.ToFloat64(metricIndexDropped); got != want {
			t.Errorf("busy attempt %d: fts_index_dropped_total %v, want %v", tc.attempt+1, got, want)
		}
	}
}

// A first delay of 70 ms and a largest of 300 ms: doubled per attempt, then held.
func TestTheBusyRetryDelaysComeFromTheKeys(t *testing.T) {
	s := &Service{opts: Options{BusyRetries: 6, BusyRetryDelay: 70 * time.Millisecond, BusyRetryMaxDelay: 300 * time.Millisecond}}
	for attempt, want := range []time.Duration{70, 140, 280, 300, 300} {
		if got := s.retryDelay(attempt); got != want*time.Millisecond {
			t.Errorf("attempt %d: %v, want %v", attempt, got, want*time.Millisecond)
		}
	}
}
