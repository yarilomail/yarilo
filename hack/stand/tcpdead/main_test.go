package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"regexp"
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
			if !regexp.MustCompile(`\| [0-9]+\.[0-9] s \|$`).MatchString(row) {
				t.Errorf("%s: row has no Ran column: %s", tc.name, row)
			}
		}
		if got := setupFailures(cells); (got > unsupported) != tc.failures {
			t.Errorf("%s: %d setup failures (%d of them unsupported here), want failures %v", tc.name, got, unsupported, tc.failures)
		}
	}
}

// Only the probe's own read deadline is not closed. A read the kernel ends
// with ETIMEDOUT is a net.Error whose Timeout() is true as well, and it is a
// close: tcpdead-1 printed every such row as not closed.
func TestOnlyTheReadDeadlineIsNotClosed(t *testing.T) {
	limit := 240 * time.Second
	for _, tc := range []struct {
		name   string
		err    error
		closed bool
		want   string
	}{
		{"our deadline", &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, false, "not closed within 240 s"},
		{"ETIMEDOUT from the kernel", &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ETIMEDOUT)}, true, "closed after 10.0 s: read tcp: read: " + syscall.ETIMEDOUT.Error()},
		{"EOF", io.EOF, true, "closed after 10.0 s: EOF"},
	} {
		r := outcome(tc.err, 10*time.Second)
		if r.closed != tc.closed {
			t.Errorf("%s: closed %v, want %v", tc.name, r.closed, tc.closed)
		}
		if got := r.String(limit); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
