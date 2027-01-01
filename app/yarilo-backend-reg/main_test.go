package main

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/backendreg"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// The five backend_register reconnect and leave keys reach the client, each
// into its own option: values unlike the defaults and unlike each other (#3125).
func TestTheReconnectKeysReachTheClient(t *testing.T) {
	reg := config.Defaults().BackendRegister
	reg.ReconnectBackoffMinMs, reg.ReconnectBackoffMaxMs = 1234, 5678
	reg.DialTimeoutMs, reg.BackoffResetIntervals = 4321, 7
	reg.LeaveFlushMs = 987
	o := clientOptions(reg, "10.0.0.5", nil, nil)
	for _, r := range []struct {
		name      string
		got, want any
	}{
		{"reconnect_backoff_min_ms", o.ReconnectBackoffMin, 1234 * time.Millisecond},
		{"reconnect_backoff_max_ms", o.ReconnectBackoffMax, 5678 * time.Millisecond},
		{"dial_timeout_ms", o.DialTimeout, 4321 * time.Millisecond},
		{"backoff_reset_intervals", o.BackoffResetIntervals, 7},
		{"leave_flush_ms", waitedAtLeave(o), 987 * time.Millisecond},
	} {
		if r.got != r.want {
			t.Errorf("%s reaches the client as %v, want %v", r.name, r.got, r.want)
		}
	}
}

// waitedAtLeave is the wait the shutdown asks for after the LEAVE.
func waitedAtLeave(o backendreg.Options) time.Duration {
	var waited time.Duration
	leaveRing(backendreg.New(o), func(d time.Duration) { waited = d })
	return waited
}
