package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const survivalSummary = `{"time":"2026-12-23T22:33:55Z","level":"INFO","msg":"loadtest: done"}
{
  "durationSeconds": 90.1,
  "commands": {
    "Email/get": {
      "count": 636,
      "errors": 1,
      "cancelled": 5,
      "firstError": "jmap: POST: context deadline exceeded",
      "perSecond": 7.05,
      "minMs": 21.068,
      "medianMs": 200.679,
      "p95Ms": 328.626,
      "p99Ms": 468.366,
      "maxMs": 30001.649
    },
    "Email/set destroy": {
      "count": 80,
      "errors": 3,
      "cancelled": 0,
      "perSecond": 0.9,
      "minMs": 30.1,
      "medianMs": 90.2,
      "p95Ms": 300.3,
      "p99Ms": 450.4,
      "maxMs": 500.1
    },
    "push eventsource gap": {
      "count": 737,
      "errors": 2,
      "cancelled": 0,
      "perSecond": 8.18,
      "minMs": 0.002,
      "medianMs": 176.746,
      "p95Ms": 2804.535,
      "p99Ms": 3100.147,
      "maxMs": 26100.5
    },
    "push eventsource tail": {
      "count": 4,
      "errors": 0,
      "cancelled": 0,
      "perSecond": 0.04,
      "minMs": 120.1,
      "medianMs": 900.2,
      "p95Ms": 1800.3,
      "p99Ms": 1800.3,
      "maxMs": 1800.3
    },
    "push websocket tail": {
      "count": 4,
      "errors": TAILERR,
      "cancelled": 0,
      "perSecond": 0.04,
      "minMs": 100.1,
      "medianMs": 800.2,
      "p95Ms": 1700.3,
      "p99Ms": 1700.3,
      "maxMs": 1700.3
    }
  },
  "errors": 3
}
`

func survivalFuncs(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("survival-jmap.sh")
	if err != nil {
		t.Fatal(err)
	}
	var fns []string
	for _, name := range []string{"survival_rows", "survival_counters", "survival_request_errors", "survival_verdict"} {
		fn := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}`).FindString(string(raw))
		if fn == "" {
			t.Fatalf("survival-jmap.sh has no %s", name)
		}
		fns = append(fns, fn)
	}
	return strings.Join(fns, "\n")
}

func survivalRun(t *testing.T, script string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "bash", "-c", "set -Eeuo pipefail\n"+survivalFuncs(t)+"\n"+script).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

// The rows carry the max per operation and the first error under its row. The
// verdict reads the rows, not the job's status: a job that failed on gap
// errors after the delete passes, a hung job or one with no summary fails, and
// so does a push stream with no tail row or a silent one.
func TestSurvivalRowsAndVerdict(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, result              string
		summary                   bool
		tailErrors, streams, want string
	}{
		{"passes", "succeeded", true, "0", "8", ""},
		{"failed on gap errors only", "failed", true, "0", "8", ""},
		{"failed without a summary", "failed", false, "0", "8", "job failed without a summary"},
		{"hung", "hung", false, "0", "8", "job hung"},
		{"a silent stream", "succeeded", true, "1", "8", "1 push streams silent at the end"},
		{"a missing tail row", "succeeded", true, "0", "9", "8 tail rows for 9 push streams"},
		{"both tail reasons", "failed", true, "2", "9", "8 tail rows for 9 push streams; 2 push streams silent at the end"},
	} {
		log := filepath.Join(dir, tc.name+".log")
		body := strings.Replace(survivalSummary, "TAILERR", tc.tailErrors, 1)
		if !tc.summary {
			body = body[:strings.Index(body, "\n")+1]
		}
		if err := os.WriteFile(log, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got := survivalRun(t, `survival_rows '`+log+`' > '`+log+`.rows'
printf '[%s]' "$(survival_verdict `+tc.result+` `+tc.streams+` '`+log+`.rows')"`)
		if got != "["+tc.want+"]" {
			t.Errorf("%s: verdict %s, want [%s]", tc.name, got, tc.want)
		}
	}
	rows := survivalRun(t, `survival_rows '`+filepath.Join(dir, "passes.log")+`'`)
	for _, want := range []string{
		"Email/get                       636      1  30001.649\n",
		"                             first error \"jmap: POST: context deadline exceeded\"\n",
		"push eventsource gap            737      2    26100.5\n",
		"push websocket tail               4      0     1700.3\n",
	} {
		if !strings.Contains(rows, want) {
			t.Errorf("rows lack %q:\n%s", want, rows)
		}
	}
}

// Request errors are every row's but push, named per row; gap errors are not among them.
func TestSurvivalRequestErrors(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "job.log")
	if err := os.WriteFile(log, []byte(strings.Replace(survivalSummary, "TAILERR", "1", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	clean := filepath.Join(dir, "clean.rows")
	if err := os.WriteFile(clean, []byte("Email/get                       636      0     300.1\npush eventsource gap            737      2    26100.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, script, want string }{
		{"two rows with errors", `survival_rows '` + log + `' > '` + log + `.rows'; survival_request_errors '` + log + `.rows'`, "4 (Email/get 1, Email/set destroy 3)"},
		{"none", `survival_request_errors '` + clean + `'`, "0"},
	} {
		if got := survivalRun(t, tc.script); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Counters print before and after per series; a series first seen after the
// delete started at 0, one gone after it is named.
func TestSurvivalCounters(t *testing.T) {
	dir := t.TempDir()
	before := filepath.Join(dir, "before")
	after := filepath.Join(dir, "after")
	for _, tc := range []struct {
		name, before, after, want string
	}{
		{"none", "", "", "none\n"},
		{"grows", "a{k=\"es\"} 4\n", "a{k=\"es\"} 8\n", "a{k=\"es\"} 4 8\n"},
		{"new", "", "b 2\n", "b 0 2\n"},
		{"gone", "c 3\n", "", "c 3 gone\n"},
	} {
		if err := os.WriteFile(before, []byte(tc.before), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(after, []byte(tc.after), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := survivalRun(t, `survival_counters '`+before+`' '`+after+`'`); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The scenario reads the counters on both sides of the job and exits on the verdict.
func TestSurvivalReadsCountersAroundTheJob(t *testing.T) {
	raw, err := os.ReadFile("survival-jmap.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, line := range []string{
		`counters > "$OUT/counters-before.txt"` + "\n" + `kube apply -f "$OUT/job.yaml"`,
		`counters > "$OUT/counters-after.txt"`,
		`[ -z "$fail" ] || exit 1`,
		`push_backend_silent|push_reconnects|request_retries`,
		`echo "== request errors: $(survival_request_errors "$OUT/rows.txt")"`,
	} {
		if !strings.Contains(src, line) {
			t.Errorf("survival-jmap.sh lacks %q", line)
		}
	}
}
