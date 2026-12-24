package main

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Every cell prints, one row each: a peer that stays up but never answers is
// not closed within the run limit, a failed silence is a closed row with its
// error, and a cell still running at the total limit prints as not closed.
func TestEveryCellPrints(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	for _, tc := range []struct {
		name       string
		run, total time.Duration
		silence    func(int) error
		want       string
	}{
		{"peer never answers", time.Second, 10 * time.Second, func(int) error { return nil }, "not closed within 1 s"},
		{"silence fails", time.Second, 10 * time.Second, func(int) error { return errors.New("no iptables") }, "closed after 0.0 s: setup: no iptables"},
		{"total limit", 30 * time.Second, 3 * time.Second, func(int) error { <-block; return nil }, "not closed within 30 s"},
	} {
		start := time.Now()
		out := table(run(tc.run, tc.total, tc.silence), tc.run)
		if took := time.Since(start); took > tc.total+2*time.Second {
			t.Errorf("%s: took %v, over the total limit %v", tc.name, took, tc.total)
		}
		rows := strings.Count(out, "\n") - 2
		if rows != len(cases)*len(setups) {
			t.Errorf("%s: %d rows, want %d:\n%s", tc.name, rows, len(cases)*len(setups), out)
		}
		for _, row := range strings.Split(strings.TrimSpace(out), "\n")[2:] {
			want := tc.want
			if runtime.GOOS != "linux" && strings.Contains(row, "user timeout") {
				want = "TCP_USER_TIMEOUT: not supported on " + runtime.GOOS
			}
			if !strings.Contains(row, want) {
				t.Errorf("%s: row lacks %q: %s", tc.name, want, row)
			}
		}
	}
}
