package stand

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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

// A labelled series with a space in its value stays one field, per pod and per
// reason, and the three series of #3092 are read (#3103).
func TestSurvivalIMAPReadsTheLabelledFTSSeries(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "b0-8085"), `# TYPE fts_index_reconciled_total counter
fts_index_reconciled_total{reason="deferred retractions"} 3
fts_index_reconciled_total{reason="more documents than messages"} 506
fts_index_retractions_deferred_total 12
fts_index_retractions_dropped_total 0
fts_index_reconcile_postponed_total 7
fts_index_lock_retry_total 9
`)
	funcs := scriptFuncs(t, "survival-lib.sh", "pod_counters")
	series := regexp.MustCompile(`(?m)^FTS_SERIES='[^']*'`).FindString(read(t, "survival-imap.sh"))
	fake := `D='` + dir + `'; NS=sb
kube() {
  case "$*" in
    "get pods -l app.kubernetes.io/component=backend -o name") printf 'pod/yarilo-backend-0\n' ;;
    "get pod yarilo-backend-0"*) printf '8085\n' ;;
    *) echo "unexpected kube $*" >&2; return 1 ;;
  esac
}
kubectl() { cat "$D/b0-8085"; }
` + series + "\n"
	got := runFuncs(t, funcs, fake+`pod_counters backend "$FTS_SERIES"`)
	want := "yarilo-backend-0/fts_index_reconcile_postponed_total 7\n" +
		`yarilo-backend-0/fts_index_reconciled_total{reason="deferred_retractions"} 3` + "\n" +
		`yarilo-backend-0/fts_index_reconciled_total{reason="more_documents_than_messages"} 506` + "\n" +
		"yarilo-backend-0/fts_index_retractions_deferred_total 12\nyarilo-backend-0/fts_index_retractions_dropped_total 0\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// The reconcile lines are counted per pod, from the load start or over the
// whole logs, with how many had an excess of one and the largest excess.
func TestSurvivalIMAPCountsTheReconciles(t *testing.T) {
	dir := t.TempDir()
	deleted := filepath.Join(dir, "backend-deleted.log")
	left := filepath.Join(dir, "backend.log")
	line := func(pod, at string, docs, msgs int) string {
		return `[pod/` + pod + `/yarilo-fts] {"time":"` + at + `","level":"INFO","msg":"fts: folder index holds documents of messages that are gone","service":"fts","job_id":1,"user":"u13@d00001.test","folder":"INBOX","documents":` +
			strconv.Itoa(docs) + `,"messages":` + strconv.Itoa(msgs) + `,"checkpoint_uid":201}` + "\n"
	}
	write(t, deleted, line("yarilo-backend-1", "2026-12-31T00:10:34.089Z", 200, 199)+
		line("yarilo-backend-1", "2026-12-31T00:22:29.9Z", 349, 143)+
		line("yarilo-backend-1", "2026-12-31T00:22:31Z", 202, 201)+
		`[pod/yarilo-backend-1/yarilo-fts] {"time":"2026-12-31T00:22:32Z","level":"INFO","msg":"fts: index job done"}`+"\n")
	write(t, left, line("yarilo-backend-0", "2026-12-31T00:24:00Z", 10, 9))
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_reconciles")
	for _, tc := range []struct {
		name, args, want string
	}{
		{"whole logs", `"" ` + deleted + " " + left,
			"1 2026-12-31T00:24:00Z 2026-12-31T00:24:00Z yarilo-backend-0 1 0 1\n" +
				"3 2026-12-31T00:10:34Z 2026-12-31T00:22:31Z yarilo-backend-1 2 1 206\n"},
		{"from the load start", "2026-12-31T00:22:30Z " + deleted + " " + left,
			"1 2026-12-31T00:24:00Z 2026-12-31T00:24:00Z yarilo-backend-0 1 0 1\n" +
				"1 2026-12-31T00:22:31Z 2026-12-31T00:22:31Z yarilo-backend-1 1 0 1\n"},
		{"none", "2026-12-31T00:00:00Z " + filepath.Join(dir, "absent.log"), "none\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runFuncs(t, funcs, "survival_reconciles "+tc.args); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The names the script reads are the names yarilo-fts registers.
func TestSurvivalIMAPReadsTheRetractionNamesOfTheCode(t *testing.T) {
	code := read(t, "../../internal/ftsservice/retract.go")
	for _, name := range []string{"fts_index_retractions_deferred_total", "fts_index_retractions_dropped_total", "fts_index_reconciled_total", "fts_index_reconcile_postponed_total"} {
		if !strings.Contains(code, `Name: "`+name+`"`) {
			t.Errorf("internal/ftsservice/retract.go registers no %s", name)
		}
	}
}

// Each reconcile with an excess of one is matched with the nearest EXPUNGE
// notice of the same user and folder on either side, with the signed distance
// and whether it removed the document or was deferred; another folder or user
// is not its pair, a failed notice is not one, and a larger excess is not
// listed. The summary puts a notice 60 s away in "farther", not near (#3103).
func TestSurvivalIMAPPairsAReconcileWithItsNearestExpunge(t *testing.T) {
	dir := t.TempDir()
	deleted := filepath.Join(dir, "backend-deleted.log")
	left := filepath.Join(dir, "backend.log")
	rec := func(pod, at, user string, docs, msgs int) string {
		return `[pod/` + pod + `/yarilo-fts] {"time":"` + at + `","level":"INFO","msg":"fts: folder index holds documents of messages that are gone","service":"fts","job_id":1,"user":"` + user + `","folder":"INBOX","documents":` +
			strconv.Itoa(docs) + `,"messages":` + strconv.Itoa(msgs) + `,"checkpoint_uid":201}` + "\n"
	}
	exp := func(pod, at, user, folder, ok string) string {
		return `[pod/` + pod + `/yarilo-fts] {"time":"` + at + `","level":"DEBUG","msg":"fts: expunge document","service":"fts","user":"` + user + `","folder":"` + folder + `","uid":7,"in_folder":false,"anywhere":false,"ok":` + ok + `}` + "\n"
	}
	deferred := func(pod, at, user string) string {
		return `[pod/` + pod + `/yarilo-fts] {"time":"` + at + `","level":"DEBUG","msg":"fts: expunge deferred to the folder's next pass, the index is held","service":"fts","user":"` + user + `","folder":"INBOX","uid":9,"err":"busy"}` + "\n"
	}
	write(t, deleted, exp("yarilo-backend-1", "2026-12-31T00:10:33.000Z", "u13@d00001.test", "INBOX", "true")+
		exp("yarilo-backend-1", "2026-12-31T00:10:34.060Z", "u13@d00001.test", "INBOX", "true")+
		rec("yarilo-backend-1", "2026-12-31T00:10:34.089Z", "u13@d00001.test", 200, 199)+
		exp("yarilo-backend-1", "2026-12-31T00:10:34.100Z", "u13@d00001.test", "Archive", "true")+
		exp("yarilo-backend-1", "2026-12-31T00:10:34.110Z", "u5@d00001.test", "INBOX", "true")+
		exp("yarilo-backend-1", "2026-12-31T00:10:34.300Z", "u13@d00001.test", "INBOX", "true")+
		rec("yarilo-backend-1", "2026-12-31T00:10:35Z", "u5@d00001.test", 201, 200)+
		exp("yarilo-backend-1", "2026-12-31T00:10:35.400Z", "u3@d00001.test", "INBOX", "false")+
		deferred("yarilo-backend-1", "2026-12-31T00:10:35.400Z", "u3@d00001.test")+
		rec("yarilo-backend-1", "2026-12-31T00:10:35.450Z", "u3@d00001.test", 300, 299)+
		rec("yarilo-backend-1", "2026-12-31T00:20:00Z", "u7@d00001.test", 50, 49)+
		exp("yarilo-backend-1", "2026-12-31T00:20:10Z", "u7@d00001.test", "INBOX", "false")+
		rec("yarilo-backend-1", "2026-12-31T00:22:29.9Z", "u26@d00001.test", 349, 143))
	write(t, left, exp("yarilo-backend-0", "2026-12-31T00:11:35Z", "u5@d00001.test", "INBOX", "true"))
	follow := runFuncs(t, scriptFuncs(t, "survival-lib.sh", "survival_reconcile_follow"), "survival_reconcile_follow "+deleted+" "+left)
	want := "2026-12-31T00:10:34.089Z yarilo-backend-1 u13@d00001.test INBOX -29 removed\n" +
		"2026-12-31T00:10:35.450Z yarilo-backend-1 u3@d00001.test INBOX -50 deferred\n" +
		"2026-12-31T00:10:35Z yarilo-backend-1 u5@d00001.test INBOX -890 removed\n" +
		"2026-12-31T00:20:00Z yarilo-backend-1 u7@d00001.test INBOX none none\n"
	if follow != want {
		t.Fatalf("got\n%s\nwant\n%s", follow, want)
	}
	file := filepath.Join(dir, "follow.txt")
	summary := scriptFuncs(t, "survival-lib.sh", "survival_follow_summary")
	for _, tc := range []struct{ name, lines, want string }{
		{"the run above", follow, "4 2 1 0 0 1\n"},
		{"a notice 60 s after is not near", "2026-12-31T00:11:00Z yarilo-backend-1 u3@d00001.test INBOX 60000 removed\n", "1 0 0 0 1 0\n"},
		{"a notice 5 s before", "2026-12-31T00:11:00Z yarilo-backend-1 u3@d00001.test INBOX -5000 removed\n", "1 0 0 1 0 0\n"},
		{"no reconcile", "none\n", "none\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, file, tc.lines)
			if got := runFuncs(t, summary, "survival_follow_summary "+file); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The report prints the reconciles from the load start and over the whole
// saved logs, which take in accept.sh before the run, and their followers.
func TestSurvivalIMAPReportsTheReconciles(t *testing.T) {
	script := read(t, "survival-imap.sh")
	for _, call := range []string{
		`survival_reconciles "$started" "$OUT/backend-deleted.log" "$OUT/backend.log"`,
		`survival_reconciles "" "$OUT/backend-deleted.log" "$OUT/backend.log"`,
		`survival_reconcile_follow "$OUT/backend-deleted.log" "$OUT/backend.log" > "$OUT/reconcile-follow.txt"`,
		`survival_follow_summary "$OUT/reconcile-follow.txt"`,
	} {
		if !strings.Contains(script, "\n"+call+"\n") {
			t.Errorf("survival-imap.sh does not run %s", call)
		}
	}
}
