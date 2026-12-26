package main

import (
	"context"
	"errors"
	"fmt"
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
			if strings.HasPrefix(row, "| D:") {
				// D's peer is alive and never silenced: it ends at the run limit here.
				want = fmt.Sprintf("not closed within %d s", int(tc.run/time.Second))
			}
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

// Case D needs no silence: the peer takes the connection and reads nothing, and
// the client's writes fill the buffers until the write deadline. Without a
// bound on untransmitted data it is not closed, and the row says how much went
// into the kernel.
func TestALivePeerThatReadsNothingFillsTheBuffers(t *testing.T) {
	never := env{silence: func(context.Context, int) error {
		t.Error("case D silenced its peer")
		return nil
	}}
	d := cases[len(cases)-1]
	if d.key != "D" {
		t.Fatalf("the last case is %s, want D", d.key)
	}
	start := time.Now()
	r := probe(t.Context(), 18100, d, setups[0], time.Second, never)
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("took %v, want about the 1 s limit", took)
	}
	if r.closed || r.setupErr != nil {
		t.Fatalf("closed %v setup %v err %v, want not closed", r.closed, r.setupErr, r.err)
	}
	if r.wrote < 64<<10 {
		t.Errorf("wrote %d bytes, want the buffers filled", r.wrote)
	}
	if r.stalled > 800*time.Millisecond {
		t.Errorf("the last write went through at %v of a 1 s limit: the window did not close", r.stalled)
	}
	if got := r.String(time.Second); !strings.HasPrefix(got, "not closed within 1 s (wrote ") {
		t.Errorf("row %q", got)
	}
}
