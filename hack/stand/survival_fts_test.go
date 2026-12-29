package stand

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A metrics page of yarilo-fts as it serves it on 8085, with the neighbours
// that the pattern must leave out.
const ftsMetricsPage = `# HELP fts_index_deferred_total Index passes requeued after finding the mailbox lock held.
# TYPE fts_index_deferred_total counter
fts_index_deferred_total DEFERRED
# HELP fts_index_dropped_total Index passes abandoned after exhausting lock-contention retries.
# TYPE fts_index_dropped_total counter
fts_index_dropped_total DROPPED
# HELP fts_index_lock_retry_total Index writes retried after the search database reported its own lock held.
# TYPE fts_index_lock_retry_total counter
fts_index_lock_retry_total 9
# HELP yarilo_fts_handles_evicted_total Per-user index handles closed after being idle, releasing their write lock.
# TYPE yarilo_fts_handles_evicted_total counter
yarilo_fts_handles_evicted_total 4
`

// The FTS series are read per backend pod from yarilo-fts's page: the pods
// are not summed together, a pod's ports are, and nothing else matches.
func TestSurvivalIMAPReadsTheFTSSeriesPerPod(t *testing.T) {
	dir := t.TempDir()
	page := func(name, deferred, dropped string) {
		p := strings.NewReplacer("DEFERRED", deferred, "DROPPED", dropped).Replace(ftsMetricsPage)
		write(t, filepath.Join(dir, name), p)
	}
	page("b0-8085", "7", "0")
	page("b1-8085", "2", "1")
	write(t, filepath.Join(dir, "imap-8080"), "# TYPE imap_command_seconds histogram\nimap_command_seconds_count 5\n")
	funcs := scriptFuncs(t, "survival-lib.sh", "pod_counters")
	series := regexp.MustCompile(`(?m)^FTS_SERIES='[^']*'`).FindString(read(t, "survival-imap.sh"))
	if series == "" {
		t.Fatal("survival-imap.sh has no FTS_SERIES")
	}
	fake := `D='` + dir + `'; NS=sb
kube() {
  case "$*" in
    "get pods -l app.kubernetes.io/component=backend -o name") printf 'pod/yarilo-backend-0\npod/yarilo-backend-1\n' ;;
    "get pod yarilo-backend-"*) printf '143\n8080\n9106\n8085\n' ;;
    *) echo "unexpected kube $*" >&2; return 1 ;;
  esac
}
kubectl() {
  case "$*" in
    *yarilo-backend-0:8085/proxy/metrics) cat "$D/b0-8085" ;;
    *yarilo-backend-1:8085/proxy/metrics) cat "$D/b1-8085" ;;
    *:8080/proxy/metrics) cat "$D/imap-8080" ;;
    *) echo "unexpected kubectl $*" >&2; return 1 ;;
  esac
}
` + series + "\n"
	got := runFuncs(t, funcs, fake+`pod_counters backend "$FTS_SERIES"`)
	want := "yarilo-backend-0/fts_index_deferred_total 7\nyarilo-backend-0/fts_index_dropped_total 0\n" +
		"yarilo-backend-1/fts_index_deferred_total 2\nyarilo-backend-1/fts_index_dropped_total 1\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// The names the script reads are the names yarilo-fts registers.
func TestSurvivalIMAPReadsTheFTSNamesOfTheCode(t *testing.T) {
	code := read(t, "../../internal/ftsservice/metrics.go")
	for _, name := range []string{"fts_index_deferred_total", "fts_index_dropped_total"} {
		if !strings.Contains(code, `Name: "`+name+`"`) {
			t.Errorf("internal/ftsservice/metrics.go registers no %s", name)
		}
		if !strings.Contains(ftsMetricsPage, "\n"+name+" ") {
			t.Errorf("the saved page has no %s", name)
		}
	}
}

// The searches that stopped waiting are counted per reason from the load start
// over the deleted pod's log and the log of the pods left, with the first and
// last time; a line before the start and other search warnings are not counted.
func TestSurvivalIMAPCountsTheSearchesThatGaveUp(t *testing.T) {
	dir := t.TempDir()
	deleted := filepath.Join(dir, "backend-deleted.log")
	left := filepath.Join(dir, "backend.log")
	write(t, deleted, `[pod/yarilo-backend-0/yarilo-imap] {"time":"2026-12-29T19:59:58.912Z","level":"WARN","msg":"search: fts catch-up giving up","user":"u26@d00001.test","folder":"INBOX","reason":"no progress","indexed":1,"want":4,"cold":false}
[pod/yarilo-backend-0/yarilo-imap] {"time":"2026-12-29T20:00:31Z","level":"WARN","msg":"search: fts catch-up giving up","user":"u26@d00001.test","folder":"INBOX","reason":"no progress","indexed":40,"want":52,"cold":false}
[pod/yarilo-backend-0/yarilo-imap] {"time":"2026-12-29T20:00:32Z","level":"WARN","msg":"search: fts status failed","user":"u26@d00001.test","err":"EOF"}
`)
	write(t, left, `[pod/yarilo-backend-1/yarilo-imap] {"time":"2026-12-29T20:01:10.437082563Z","level":"WARN","msg":"search: fts catch-up giving up","user":"u27@d00001.test","folder":"INBOX","reason":"no progress","indexed":3,"want":9,"cold":false}
[pod/yarilo-backend-1/yarilo-imap] {"time":"2026-12-29T20:01:40Z","level":"WARN","msg":"search: fts catch-up giving up","user":"u28@d00001.test","folder":"INBOX","reason":"timed out","indexed":3,"want":9,"cold":false}
[pod/yarilo-backend-1/yarilo-fts] {"time":"2026-12-29T20:01:41Z","level":"INFO","msg":"fts: index job done"}
`)
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_giving_up")
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{"both logs", "2026-12-29T20:00:00Z " + deleted + " " + left,
			"2 2026-12-29T20:00:31Z 2026-12-29T20:01:10Z no progress\n1 2026-12-29T20:01:40Z 2026-12-29T20:01:40Z timed out\n"},
		{"the logs in the other order", "2026-12-29T20:00:00Z " + left + " " + deleted,
			"2 2026-12-29T20:00:31Z 2026-12-29T20:01:10Z no progress\n1 2026-12-29T20:01:40Z 2026-12-29T20:01:40Z timed out\n"},
		{"the deleted pod only", "2026-12-29T20:00:00Z " + deleted, "1 2026-12-29T20:00:31Z 2026-12-29T20:00:31Z no progress\n"},
		{"a later start", "2026-12-29T20:01:10Z " + deleted + " " + left,
			"1 2026-12-29T20:01:10Z 2026-12-29T20:01:10Z no progress\n1 2026-12-29T20:01:40Z 2026-12-29T20:01:40Z timed out\n"},
		{"none", "2026-12-29T20:00:00Z " + filepath.Join(dir, "absent.log"), "none\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runFuncs(t, funcs, "survival_giving_up "+tc.args); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The SEARCH row comes with its first error, and no other row.
func TestSurvivalIMAPPrintsTheSearchRow(t *testing.T) {
	rows := filepath.Join(t.TempDir(), "rows.txt")
	write(t, rows, `FETCH                           900      2     3100.5
                             first error "imap: read after \"FETCH 1:20\": EOF"
SEARCH                           45      3     2400.1
                             first error "imap: SEARCH TEXT throughput: NO Mailbox is still being indexed, try again later"
STORE                           400      1       80.1
`)
	got := runFuncs(t, scriptFuncs(t, "survival-lib.sh", "survival_search_rows"), "survival_search_rows "+rows)
	want := "SEARCH                           45      3     2400.1\n" +
		`                             first error "imap: SEARCH TEXT throughput: NO Mailbox is still being indexed, try again later"` + "\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
