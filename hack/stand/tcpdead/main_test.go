package main

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Every cell prints, one row each. A peer silenced as proven stays up and
// never answers: not closed within the run limit. A DROP rule that takes no
// effect, an iptables error, and a check that ends in anything but a timeout
// are setup failures, and count. A cell still running at the total limit
// prints as not closed. The total-limit row runs last: it holds its ports.
func TestEveryCellPrints(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	quiet := func(context.Context, int) error { return nil }
	timedOut := func(context.Context, string) error { return context.DeadlineExceeded }
	for _, tc := range []struct {
		name       string
		run, total time.Duration
		e          env
		want       string
		failures   bool
	}{
		{"silenced, never answers", time.Second, 10 * time.Second,
			env{silence: quiet, checkTimeout: time.Second, dialCheck: timedOut},
			"not closed within 1 s", false},
		{"the rule takes no effect", time.Second, 10 * time.Second,
			env{silence: quiet, checkTimeout: time.Second, dialCheck: dialAndClose},
			"was accepted", true},
		{"iptables fails", time.Second, 10 * time.Second,
			env{silence: func(context.Context, int) error { return errors.New("iptables --dport 18000: exit status 4: no table") }, checkTimeout: time.Second, dialCheck: timedOut},
			"setup failed: iptables --dport 18000: exit status 4: no table", true},
		{"the check is refused, not timed out", time.Second, 10 * time.Second,
			env{silence: quiet, checkTimeout: time.Second, dialCheck: func(context.Context, string) error { return syscall.ECONNREFUSED }},
			"not a timeout", true},
		{"total limit", 30 * time.Second, 3 * time.Second,
			env{silence: func(context.Context, int) error { <-block; return nil }, checkTimeout: time.Second, dialCheck: timedOut},
			"not closed within 30 s", false},
	} {
		start := time.Now()
		cells := run(t.Context(), tc.run, tc.total, tc.e)
		if took := time.Since(start); took > tc.total+2*time.Second {
			t.Errorf("%s: took %v, over the total limit %v", tc.name, took, tc.total)
		}
		out := table(cells, tc.run)
		rows := strings.Split(strings.TrimSpace(out), "\n")[2:]
		if len(rows) != len(cases)*len(setups) {
			t.Errorf("%s: %d rows, want %d:\n%s", tc.name, len(rows), len(cases)*len(setups), out)
		}
		unsupported := 0
		for _, row := range rows {
			want := tc.want
			if runtime.GOOS != "linux" && strings.Contains(row, "user timeout") {
				want = "TCP_USER_TIMEOUT: not supported on " + runtime.GOOS
				unsupported++
			}
			if !strings.Contains(row, want) {
				t.Errorf("%s: row lacks %q: %s", tc.name, want, row)
			}
		}
		if got := setupFailures(cells); (got > unsupported) != tc.failures {
			t.Errorf("%s: %d setup failures (%d of them unsupported here), want failures %v", tc.name, got, unsupported, tc.failures)
		}
	}
}
