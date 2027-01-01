package backendreg

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// withDefaults fills the reconnect settings o leaves zero from config.Defaults().
func withDefaults(o Options) Options {
	d := config.Defaults().BackendRegister
	if o.ReconnectBackoffMin == 0 {
		o.ReconnectBackoffMin = time.Duration(d.ReconnectBackoffMinMs) * time.Millisecond
	}
	if o.ReconnectBackoffMax == 0 {
		o.ReconnectBackoffMax = time.Duration(d.ReconnectBackoffMaxMs) * time.Millisecond
	}
	if o.DialTimeout == 0 {
		o.DialTimeout = time.Duration(d.DialTimeoutMs) * time.Millisecond
	}
	if o.BackoffResetIntervals == 0 {
		o.BackoffResetIntervals = d.BackoffResetIntervals
	}
	if o.LeaveFlush == 0 {
		o.LeaveFlush = time.Duration(d.LeaveFlushMs) * time.Millisecond
	}
	return o
}

// The pause after a connection and after a failed reconnect comes from the
// four backend_register keys, not from constants (#3125).
func TestTheReconnectPauseTakesItsTimesFromTheConfig(t *testing.T) {
	c := New(Options{
		Interval:              100 * time.Millisecond,
		ReconnectBackoffMin:   30 * time.Millisecond,
		ReconnectBackoffMax:   200 * time.Millisecond,
		BackoffResetIntervals: 3,
	})
	for _, r := range []struct {
		name          string
		backoff, live time.Duration
		want          time.Duration
	}{
		{"a connection past 3 intervals resets to the minimum", 200 * time.Millisecond, 301 * time.Millisecond, 30 * time.Millisecond},
		{"one of exactly 3 intervals keeps the pause", 200 * time.Millisecond, 300 * time.Millisecond, 200 * time.Millisecond},
		{"a short one keeps the pause", 120 * time.Millisecond, 250 * time.Millisecond, 120 * time.Millisecond},
	} {
		t.Run(r.name, func(t *testing.T) {
			if got := c.afterConnection(r.backoff, r.live); got != r.want {
				t.Errorf("afterConnection(%v, %v) = %v, want %v", r.backoff, r.live, got, r.want)
			}
		})
	}
	for _, r := range []struct {
		name          string
		backoff, want time.Duration
	}{
		{"a failed reconnect doubles the pause", 30 * time.Millisecond, 60 * time.Millisecond},
		{"the double stops at the maximum", 120 * time.Millisecond, 200 * time.Millisecond},
		{"the maximum stays", 200 * time.Millisecond, 200 * time.Millisecond},
	} {
		t.Run(r.name, func(t *testing.T) {
			if got := c.doubled(r.backoff); got != r.want {
				t.Errorf("doubled(%v) = %v, want %v", r.backoff, got, r.want)
			}
		})
	}
}
