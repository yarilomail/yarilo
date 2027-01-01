package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Two samples of two pods, both there from the run's first sample.
const runMetricsFixture = `2026-12-07T10:00:00Z yarilo-backend-0:8080 yarilo_locks_client_holds_lost_total{class="mbox",reason="expired"} 2
2026-12-07T10:00:00Z yarilo-backend-0:8080 yarilo_locks_client_renew_retried_total{class="mbox"} 5
2026-12-07T10:00:00Z yarilo-backend-0:8080 yarilo_locks_client_hold_oldest_seconds{class="mbox"} 1.5
2026-12-07T10:00:00Z yarilo-backend-0:8080 yarilo_threads_leave_skipped_total{reason="x"} 100
2026-12-07T10:00:00Z yarilo-backend-1:8080 yarilo_threads_left_on_read_total 7
2026-12-07T10:00:30Z yarilo-backend-0:8080 yarilo_locks_client_holds_lost_total{class="mbox",reason="expired"} 5
2026-12-07T10:00:30Z yarilo-backend-0:8080 yarilo_locks_client_renew_retried_total{class="mbox"} 9
2026-12-07T10:00:30Z yarilo-backend-0:8080 yarilo_locks_client_hold_oldest_seconds{class="mbox"} 0.2
2026-12-07T10:00:30Z yarilo-backend-0:8080 yarilo_threads_leave_skipped_total{reason="x"} 103
2026-12-07T10:00:30Z yarilo-backend-1:8080 yarilo_threads_left_on_read_total 7
`

func runMetrics(t *testing.T, script string, env ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -Eeuo pipefail\n. ./run-metrics.sh\n"+script)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run-metrics: %v: %s", err, out)
	}
	return string(out)
}

// The summary reads counters as last minus base per series and the oldest
// hold as the largest value seen, under the caller's set -e and pipefail.
func TestTheRunMetricsSummaryReadsTheSamples(t *testing.T) {
	f := filepath.Join(t.TempDir(), "m")
	if err := os.WriteFile(f, []byte(runMetricsFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runMetrics(t, `run_metrics_summary "$F"`, "F="+f)
	for _, want := range []string{
		"-- samples: 2, from 2026-12-07T10:00:00Z to 2026-12-07T10:00:30Z\n",
		"expired 3\n",
		"-- renewals retried (last minus base, summed)\n4\n",
		"mbox 1.5\n",
		"threads_leave_skipped_total: summed over pods and labels, last value, and last minus base\nlast 103, grew 3\n",
		"threads_left_on_read_total: summed over pods and labels, last value, and last minus base\nlast 7, grew 0\n",
		"threads_expunge_not_recorded_total: summed over pods and labels, last value, and last minus base\nlast 0, grew 0\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
}

// No samples at all is a summary that says so, not a run that dies.
func TestTheRunMetricsSummarySurvivesNoSamples(t *testing.T) {
	f := filepath.Join(t.TempDir(), "m")
	got := runMetrics(t, `run_metrics_summary "$F"; echo "count $(run_metrics_samples "$F")"`, "F="+f)
	for _, want := range []string{"-- samples: 0, from none to none", "none reported", "count 0"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
}

// The sampler reads every yarilo pod's metrics port through the pod proxy,
// keeps only the report's series, and stops on the stop file.
func TestTheRunMetricsSamplerStopsOnItsFile(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	kubectl := `#!/bin/sh
case "$*" in
  *"get pods -o name"*) printf 'pod/yarilo-backend-0\npod/other-0\n' ;;
  *"get pod yarilo-backend-0"*) printf '8080\n143\n' ;;
  *"get --raw /api/v1/namespaces/ns/pods/yarilo-backend-0:8080/proxy/metrics"*)
    printf 'yarilo_locks_client_renew_retried_total{class="mbox"} 1\nyarilo_other_total 9\n' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(kubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	out, stop := filepath.Join(dir, "out"), filepath.Join(dir, "stop")
	done := make(chan string, 1)
	go func() {
		done <- runMetrics(t, `run_metrics_sample "$OUTF" "$STOP"`,
			"PATH="+bin+":"+os.Getenv("PATH"), "NS=ns", "RUN_METRICS_EVERY=0.2", "OUTF="+out, "STOP="+stop)
	}()
	// Two samples written: the sampler has looped past its first pause.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, _ := os.ReadFile(out); strings.Count(string(b), "\n") >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sampler did not write two samples")
		}
	}
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the sampler did not stop on its file")
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) < 2 {
		t.Fatalf("want two samples or more, got %q", b)
	}
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) != 4 || f[1] != "yarilo-backend-0:8080" || f[2] != `yarilo_locks_client_renew_retried_total{class="mbox"}` || f[3] != "1" {
			t.Fatalf("sample line %q", l)
		}
	}
}

// accept.sh samples the metrics itself and fails a run whose report would go
// without them or without the pre-run FETCH times.
func TestTheAcceptanceRunCarriesItsMetricsAndFetchTimes(t *testing.T) {
	src := acceptSource(t)
	for _, want := range []string{
		`run_metrics_sample "$METRICS" "$OUT/run-metrics.stop" &`,
		`echo "== metrics"`,
		`verdict "lock and thread metrics sampled over the run" fail`,
		`echo "== pre-run check and FETCH times"`,
		`verdict "pre-run FETCH times recorded" fail`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("accept.sh lacks %q", want)
		}
	}
}

// A series that first shows in a later sample counts all it holds, its base
// being 0; one there from the run's first sample counts its growth alone. The
// later series may be of a metric no series carried at the first sample
// (reviewer, 2026-12-08).
func TestASeriesFromALaterSampleCountsWhole(t *testing.T) {
	const fixture = `2026-12-07T10:00:00Z yarilo-backend-0:8080 yarilo_locks_client_renew_retried_total{class="mbox"} 5
2026-12-07T10:00:00Z yarilo-backend-0:8080 yarilo_threads_leave_skipped_total{reason="x"} 100
2026-12-07T10:00:30Z yarilo-backend-0:8080 yarilo_locks_client_renew_retried_total{class="mbox"} 9
2026-12-07T10:00:30Z yarilo-backend-0:8080 yarilo_threads_leave_skipped_total{reason="x"} 103
2026-12-07T10:00:30Z yarilo-backend-2:8080 yarilo_locks_client_renew_retried_total{class="mbox"} 6
2026-12-07T10:00:30Z yarilo-backend-2:8080 yarilo_locks_client_holds_lost_total{class="mbox",reason="expired"} 2
2026-12-07T10:01:00Z yarilo-backend-0:8080 yarilo_locks_client_renew_retried_total{class="mbox"} 9
2026-12-07T10:01:00Z yarilo-backend-0:8080 yarilo_threads_leave_skipped_total{reason="x"} 103
2026-12-07T10:01:00Z yarilo-backend-2:8080 yarilo_locks_client_renew_retried_total{class="mbox"} 7
2026-12-07T10:01:00Z yarilo-backend-2:8080 yarilo_locks_client_holds_lost_total{class="mbox",reason="expired"} 3
2026-12-07T10:01:00Z yarilo-backend-2:8080 yarilo_threads_leave_skipped_total{reason="x"} 4
`
	f := filepath.Join(t.TempDir(), "m")
	if err := os.WriteFile(f, []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runMetrics(t, `run_metrics_summary "$F"`, "F="+f)
	for _, want := range []string{
		// backend-0 grew 4, backend-2 came later and counts all 7.
		"-- renewals retried (last minus base, summed)\n11\n",
		// No holds-lost series at the first sample: backend-2's 3 is all the run's.
		"expired 3\n",
		// backend-0 grew 3, backend-2's 4 counts whole.
		"threads_leave_skipped_total: summed over pods and labels, last value, and last minus base\nlast 107, grew 7\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
}
