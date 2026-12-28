package stand

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func diskFuncs(t *testing.T) string {
	t.Helper()
	return scriptFuncs(t, "disk-load.sh", "dl_rows", "dl_late", "dl_axis", "dl_trim_plan", "dl_series_delta", "dl_per_second", "dl_window_drops", "dl_deliver", "dl_compare")
}

// lmtpSummary is a loadtest summary as -json prints it: two-space indent, one
// key per line.
func lmtpSummary(rows map[string][2]string) string {
	full := make(map[string][5]string, len(rows))
	for k, v := range rows {
		full[k] = [5]string{v[0], v[1], "2", "3", "5"}
	}
	return summary(full)
}

// summary is lmtpSummary with count, perSecond, median, p95 and max per row.
func summary(rows map[string][5]string) string {
	var b strings.Builder
	b.WriteString("{\"time\":\"2026-12-28T10:00:00Z\",\"level\":\"INFO\",\"msg\":\"loadtest: done\"}\n{\n  \"durationSeconds\": 600.1,\n  \"commands\": {\n")
	var keys []string
	for k := range rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		b.WriteString("    \"" + k + "\": {\n      \"count\": " + rows[k][0] + ",\n      \"errors\": 0,\n      \"cancelled\": 0,\n" +
			"      \"perSecond\": " + rows[k][1] + ",\n      \"minMs\": 1,\n      \"medianMs\": " + rows[k][2] + ",\n      \"p95Ms\": " + rows[k][3] +
			",\n      \"p99Ms\": " + rows[k][3] + ",\n      \"maxMs\": " + rows[k][4] + "\n    }")
		if i < len(keys)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("  },\n  \"errors\": 0\n}\n")
	return b.String()
}

func write(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTheBackgroundIsNotValidAboveTheLateShare(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, data, late, want string
	}{
		{"none late", "6000", "", "background deliveries 6000, started late 0\n"},
		{"at the share", "6000", "60", "background deliveries 6000, started late 60\n"},
		{"above the share", "6000", "61", "background deliveries 6000, started late 61\nNOT VALID: 61 late is above 1 % of 6000 deliveries\n"},
		{"no delivery", "0", "", "background deliveries 0, started late 0\nNOT VALID: the background LMTP made no delivery\n"},
		{"resume arm prints only", "6000", "240", "background deliveries 6000, started late 240\n"},
	} {
		rows := map[string][2]string{"DATA": {tc.data, "10"}}
		if tc.late != "" {
			rows["RATE late"] = [2]string{tc.late, "0.1"}
		}
		log := write(t, filepath.Join(dir, tc.name+".log"), lmtpSummary(rows))
		pct := "1"
		if tc.name == "resume arm prints only" {
			pct = "-"
		}
		got := runFuncs(t, diskFuncs(t), `dl_rows '`+log+`' > '`+log+`.rows'; dl_late '`+log+`.rows' `+pct)
		if got != tc.want {
			t.Errorf("%s:\n%s\nwant:\n%s", tc.name, got, tc.want)
		}
	}
}

// The window compares the median delivery time of B with the higher A, not
// the rate: one serial client on a schedule shows no rate above it.
func TestTheIdleWindowComparesBWithTheHigherA(t *testing.T) {
	for _, tc := range []struct {
		name    string
		medians [3]string // A B A; "" is a run with no DELIVER row
		invalid int       // 1-based run that is not valid, 0 none
		over    string    // the OVER THRESHOLD line wanted, "" none
	}{
		{"B at the higher A", [3]string{"400", "420", "420"}, 0, ""},
		{"B just under the ceiling", [3]string{"400", "461", "420"}, 0, ""},
		{"B over the higher A, not the lower", [3]string{"400", "463", "420"}, 0, "OVER THRESHOLD: B 463 ms is more than 10 % over the higher A 420 ms"},
		{"B faster than both", [3]string{"400", "200", "420"}, 0, ""},
		{"the rate is no measure", [3]string{"400", "400", "400"}, 0, ""},
		{"an A run not valid", [3]string{"400", "400", "400"}, 3, "is not valid: NOT VALID: 70 late"},
		{"B with no row", [3]string{"400", "", "400"}, 0, "has no DELIVER row"},
	} {
		dir := t.TempDir()
		var dirs []string
		for i, m := range tc.medians {
			d := filepath.Join(dir, string(rune('1'+i)))
			rows := map[string][5]string{"IDLE seen": {"800", "1.9", "1", "21", "300"}}
			if m != "" {
				rate := "1.94"
				if tc.name == "the rate is no measure" && i == 1 {
					rate = "1.2"
				}
				rows["DELIVER"] = [5]string{"814", rate, m, "919", "1856"}
			}
			log := write(t, filepath.Join(d, "idle.log"), summary(rows))
			runFuncs(t, diskFuncs(t), `dl_rows '`+log+`' > '`+d+`/idle-rows.txt'`)
			body := "== verdict: ran\n"
			if tc.invalid == i+1 {
				body = "NOT VALID: 70 late is above 1 % of 6000 deliveries\n"
			}
			write(t, filepath.Join(d, "disk-load.log"), body)
			dirs = append(dirs, "'"+d+"'")
		}
		got := runFuncs(t, diskFuncs(t), `dl_compare 10 `+strings.Join(dirs, " "))
		if tc.over == "" && strings.Contains(got, "OVER THRESHOLD") {
			t.Errorf("%s: over the threshold:\n%s", tc.name, got)
		}
		if tc.over != "" && !strings.Contains(got, tc.over) {
			t.Errorf("%s: no %q in:\n%s", tc.name, tc.over, got)
		}
		if tc.medians[1] != "" && !strings.Contains(got, "p95 919 ms") || !strings.Contains(got, "delivery to EXISTS p95 21 ms") {
			t.Errorf("%s: the run lines have no p95, rate or EXISTS p95:\n%s", tc.name, got)
		}
	}
}

func TestTheResumeArmCountsOnlyWindowDrops(t *testing.T) {
	dir := t.TempDir()
	before := write(t, filepath.Join(dir, "before"), `yarilo_login_sessions_dropped_total{protocol="imap",reason="window"} 2
yarilo_login_sessions_dropped_total{protocol="imap",reason="view_open"} 5
`)
	for _, tc := range []struct{ name, after, want string }{
		{"no new drop", `yarilo_login_sessions_dropped_total{protocol="imap",reason="window"} 2
yarilo_login_sessions_dropped_total{protocol="imap",reason="view_open"} 9
`, "0\n"},
		{"one window drop", `yarilo_login_sessions_dropped_total{protocol="imap",reason="window"} 3
`, "1\n"},
	} {
		after := write(t, filepath.Join(dir, tc.name), tc.after)
		if got := runFuncs(t, diskFuncs(t), `dl_window_drops '`+before+`' '`+after+`'`); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	empty := write(t, filepath.Join(dir, "empty"), "")
	after := write(t, filepath.Join(dir, "first"), `yarilo_login_sessions_dropped_total{protocol="imap",reason="window"} 4
`)
	if got := runFuncs(t, diskFuncs(t), `dl_window_drops '`+empty+`' '`+after+`'`); got != "4\n" {
		t.Errorf("no series before: %q, want 4", got)
	}
}

// The delta is taken per series and summed per name: a series that started
// again (a deleted pod) counts its after value, a new one in full, one gone
// nothing, and then the sums are said to be a lower bound.
func TestTheDiskDeltaHandlesCounterResets(t *testing.T) {
	const w = `container_fs_writes_bytes_total`
	const ts = " 1766916000000\n"
	for _, tc := range []struct {
		name, mode, before, after, want string
	}{
		{"growth summed over the containers", "cadvisor",
			w + `{container="imap",id="/a",pod="yarilo-backend-0"} 100` + ts + w + `{container="lmtp",id="/b",pod="yarilo-backend-0"} 50` + ts,
			w + `{container="imap",id="/a",pod="yarilo-backend-0"} 400` + ts + w + `{container="lmtp",id="/b",pod="yarilo-backend-0"} 250` + ts,
			w + " 500 (5.0/s)\n"},
		{"a container replaced: the new series counts, the old one is gone", "cadvisor",
			w + `{container="imap",id="/a",pod="yarilo-backend-0"} 900` + ts,
			w + `{container="imap",id="/c",pod="yarilo-backend-0"} 30` + ts,
			w + " 30 (0.3/s)\n~ lower bound: 0 series started again and 1 ended between the two reads\n"},
		{"a backend pod restarted: its counter started again", "backend",
			"yarilo_process_write_ops_total|yarilo-backend-0 1000\nyarilo_process_write_ops_total|yarilo-backend-1 500\n",
			"yarilo_process_write_ops_total|yarilo-backend-0 70\nyarilo_process_write_ops_total|yarilo-backend-1 800\n",
			"yarilo_process_write_ops_total 370 (3.7/s)\n~ lower bound: 1 series started again and 0 ended between the two reads\n"},
		{"labels of a backend name are kept", "backend",
			"mailbox_io_seconds_count{driver=\"maildir\",op=\"fsync\"}|yarilo-backend-0 10\n",
			"mailbox_io_seconds_count{driver=\"maildir\",op=\"fsync\"}|yarilo-backend-0 25\n",
			"mailbox_io_seconds_count{driver=\"maildir\",op=\"fsync\"} 15 (0.1/s)\n"},
	} {
		dir := t.TempDir()
		b := write(t, filepath.Join(dir, "before"), tc.before)
		a := write(t, filepath.Join(dir, "after"), tc.after)
		got := runFuncs(t, diskFuncs(t), `dl_series_delta '`+b+`' '`+a+`' `+tc.mode+` | dl_per_second 100`)
		if got != tc.want {
			t.Errorf("%s:\n%s\nwant:\n%s", tc.name, got, tc.want)
		}
	}
}

// The resume arm keeps the background users the director places off the
// backend the run deletes, prints the count of each store on each backend,
// and is not valid before the load when a store keeps fewer than it needs.
func TestTheResumeBackgroundStaysOffTheDeletedBackend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		min      string
		want     []string
		kept     string
		notValid bool
	}{
		{"enough on the other backend", "2",
			[]string{"-- background users of d00002.test on 10.0.0.1: 2, the backend the run deletes", "-- background users of d00002.test on 10.0.0.2: 2",
				"-- background users of d00003.test on 10.0.0.2: 2", "-- background users of d00003.test on none: 1"},
			"u52@d00002.test,u54@d00002.test,u101@d00003.test,u103@d00003.test", false},
		{"too few of one store", "3",
			[]string{"NOT VALID: 2 background users of d00002.test are off the backend the run deletes (10.0.0.1), fewer than 3",
				"NOT VALID: 2 background users of d00003.test"},
			"u52@d00002.test,u54@d00002.test,u101@d00003.test,u103@d00003.test", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fake := `OUT='` + dir + `'; PASSWORD=secret; DIRECTOR=d0; DL_BG_USERS='u51@d00002.test:4,u101@d00003.test:3'
dl_imap() { :; }
director_pin() {
  case "$2" in
    u51@*|u53@*) echo 10.0.0.1 ;;
    u102@*) ;;
    *) echo 10.0.0.2 ;;
  esac
}
`
			got := runFuncs(t, scriptFuncs(t, "disk-load.sh", "dl_expand", "dl_pick_background"), fake+`dl_pick_background 10.0.0.1 `+tc.min)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("output has no %q:\n%s", w, got)
				}
			}
			if strings.Contains(got, "NOT VALID") != tc.notValid {
				t.Errorf("NOT VALID is %v, want %v:\n%s", !tc.notValid, tc.notValid, got)
			}
			kept, _ := os.ReadFile(filepath.Join(dir, "bg-users.txt"))
			if strings.TrimSpace(string(kept)) != tc.kept {
				t.Errorf("kept %q, want %q", kept, tc.kept)
			}
		})
	}
}

// A run whose cause cannot be read afterwards is half a run (docs-internal#635):
// the survival run keeps the directors' log and the deleted pod's log.
func TestTheSurvivalRunKeepsTheLogsOfItsCause(t *testing.T) {
	raw, err := os.ReadFile("survival-imap.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, want := range []string{
		`component=director --since=15m --tail=-1 --prefix`,
		`kube logs "$pod" --all-containers=true --prefix --tail=-1 > "$OUT/backend-deleted.log"`,
		`kubectl -n "$NS" logs -f "$pod" --all-containers=true --prefix --tail=-1 > "$OUT/backend-deleted.log"`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("survival-imap.sh has no %q", want)
		}
	}
	read := strings.Index(src, `kube logs "$pod"`)
	del := strings.Index(src, `kube delete pod "$pod"`)
	if read < 0 || del < 0 || read > del {
		t.Errorf("the forced delete's pod log is not read before the delete")
	}
}

// A background job that fails while the idle arm runs ends the wait at once,
// not at the limit, and the job's reason and exit code are kept.
func TestAFailedJobEndsTheWaitAndKeepsItsReason(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "polls"), "0")
	funcs := scriptFuncs(t, "disk-load.sh", "job_state", "wait_job", "save_job", "job_ended")
	fake := `D='` + dir + `'; OUT="$D"; DL_POLL=0.1
kube() {
  case "$*" in
    "get job yarilo-diskload-idle -o jsonpath={.status.succeeded}/{.status.failed}") echo "/" ;;
    "get job yarilo-diskload-lmtp -o jsonpath={.status.succeeded}/{.status.failed}")
      n=$(cat "$D/polls"); echo $(( n + 1 )) > "$D/polls"
      if [ "$n" -ge 2 ]; then echo "/1"; else echo "/"; fi ;;
    "get job yarilo-diskload-lmtp -o jsonpath="*) echo "condition Failed=True reason=BackoffLimitExceeded message=Job has reached the specified backoff limit" ;;
    "get pods -l job-name=yarilo-diskload-lmtp"*) echo "pod yarilo-diskload-lmtp-x phase=Failed exit=1 reason=Error" ;;
    "logs job/yarilo-diskload-lmtp") echo "the loadtest log" ;;
    *) echo "unexpected kube $*" >&2; return 1 ;;
  esac
}
`
	start := time.Now()
	got := runFuncs(t, funcs, fake+`st=$(wait_job yarilo-diskload-idle 30 yarilo-diskload-lmtp)
echo "$st"; job_ended "$st" "the idle job"; save_job yarilo-diskload-lmtp bg-lmtp`)
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the wait took %v: it ran to the limit, not to the failure", took)
	}
	for _, want := range []string{
		"yarilo-diskload-lmtp failed\n",
		"NOT VALID: yarilo-diskload-lmtp failed, while the script waited for the idle job\n",
		"-- bg-lmtp: condition Failed=True reason=BackoffLimitExceeded",
		"-- bg-lmtp: pod yarilo-diskload-lmtp-x phase=Failed exit=1 reason=Error\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output has no %q:\n%s", want, got)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "bg-lmtp.log")); err != nil || string(b) != "the loadtest log\n" {
		t.Errorf("bg-lmtp.log is %q (%v), want the job's log", b, err)
	}
	status, err := os.ReadFile(filepath.Join(dir, "bg-lmtp.status"))
	if err != nil || !strings.Contains(string(status), "exit=1 reason=Error") {
		t.Errorf("bg-lmtp.status is %q (%v), want the exit code and reason", status, err)
	}
}

// A rendered job that removes itself after it ends is refused before the run.
func TestARenderedJobMustNotRemoveItself(t *testing.T) {
	dir := t.TempDir()
	f := write(t, filepath.Join(dir, "job.yaml"), "name: x\nspec:\n  ttlSecondsAfterFinished: 600\n")
	got := runFuncs(t, scriptFuncs(t, "disk-load.sh", "need"), `need '`+f+`' "name: x" || true`)
	if !strings.Contains(got, "removes itself") {
		t.Errorf("need passed a job with a TTL: %q", got)
	}
	f = write(t, filepath.Join(dir, "ok.yaml"), "name: x\n")
	if got := runFuncs(t, scriptFuncs(t, "disk-load.sh", "need"), `need '`+f+`' "name: x"`); got != "" {
		t.Errorf("need refused a job without a TTL: %q", got)
	}
}

// The idle folder step expunges the newest messages over the target and the
// arm is not valid before the load when the folder does not hold the target
// after it, with the way to fill one that holds fewer.
func TestTheIdleFolderStartsAtItsTarget(t *testing.T) {
	for _, tc := range []struct {
		name, count string
		stuck       bool   // the expunge leaves the count as it was
		trim        string // the search the step must send, "" none
		want        []string
		notValid    bool
	}{
		{"more", "5994", false, "c SEARCH RETURN (SAVE) 5001:5994",
			[]string{"held 5994 messages before the step, 5000 after it, target 5000"}, false},
		{"equal", "5000", false, "",
			[]string{"held 5000 messages before the step, 5000 after it, target 5000"}, false},
		{"less", "4800", false, "",
			[]string{"NOT VALID: u31@d00001.test INBOX holds 4800 messages, not 5000", "fill-mailboxes.sh 31 31 200"}, true},
		{"the expunge took nothing", "5994", true, "c SEARCH RETURN (SAVE) 5001:5994",
			[]string{"NOT VALID: u31@d00001.test INBOX holds 5994 messages, not 5000"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "count"), tc.count)
			stuck := ""
			if tc.stuck {
				stuck = "1"
			}
			fake := `D='` + dir + `'; OUT="$D"; PASSWORD=secret; KUBECONFIG=k; STUCK='` + stuck + `'
dl_imap() {
  printf '%b' "$1" >> "$D/sent"
  case "$1" in
    *STATUS*) printf '* STATUS INBOX (MESSAGES %s)\na OK\n' "$(cat "$D/count")" ;;
    *SEARCH*)
      if [ -z "$STUCK" ]; then
        from=$(printf '%b' "$1" | sed -n 's/^c SEARCH RETURN (SAVE) \([0-9]*\):.*/\1/p')
        echo $(( from - 1 )) > "$D/count"
      fi
      echo "f OK" ;;
  esac
}
`
			funcs := scriptFuncs(t, "disk-load.sh", "dl_count", "dl_set_folder")
			got := runFuncs(t, funcs, fake+`dl_set_folder u31@d00001.test 5000`)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("output has no %q:\n%s", w, got)
				}
			}
			if strings.Contains(got, "NOT VALID") != tc.notValid {
				t.Errorf("NOT VALID is %v, want %v:\n%s", !tc.notValid, tc.notValid, got)
			}
			sent, _ := os.ReadFile(filepath.Join(dir, "sent"))
			if tc.trim == "" && strings.Contains(string(sent), "EXPUNGE") {
				t.Errorf("the step expunged a folder at or under the target:\n%s", sent)
			}
			if tc.trim != "" && (!strings.Contains(string(sent), tc.trim) || !strings.Contains(string(sent), `UID STORE $ +FLAGS.SILENT (\Deleted)`) ||
				!strings.Contains(string(sent), "UID EXPUNGE $")) {
				t.Errorf("the trim is not %q with a UID STORE and UID EXPUNGE of the saved set:\n%s", tc.trim, sent)
			}
			if strings.Contains(got, "secret") {
				t.Errorf("the output carries the password:\n%s", got)
			}
		})
	}
}

// The resume arm puts one survival run on the axis of its delete: when each
// director stopped giving the deleted address, the first and last resumed
// session, and the late starts per 10 s. Only the late starts outside the
// delete window make the run not valid (docs-internal#651).
func TestTheResumeArmSplitsLateStartsAtTheDeleteWindow(t *testing.T) {
	surv := "-- u26@d00001.test on 10.1.114.5 (yarilo-backend-0)\n" +
		"-- deleting yarilo-backend-0 at 2026-12-28T12:16:07Z, 30 s in\n" +
		"== imap-login resume lines: time message user (the pod was deleted at 2026-12-28T12:16:07Z)\n" +
		"2026-12-28T12:11:08.5Z session resumed u29@d00001.test\n" +
		"2026-12-28T12:16:33.6Z session resumed u28@d00001.test\n" +
		"2026-12-28T12:17:03.4Z session resumed u30@d00001.test\n" +
		"== yarilo-backend-0 again\n"
	noResume := strings.Replace(strings.Replace(surv, "12:16:33.6Z", "12:10:33.6Z", 1), "12:17:03.4Z", "12:10:03.4Z", 1)
	pins := "29s d1=10.1.114.5 d2=10.1.114.5\n31s d1=10.1.114.5 d2=10.1.114.5\n55s d1= d2=10.1.114.5\n56s d1=10.1.114.27 d2=10.1.114.5\n"
	late := func(planned ...string) string {
		var b strings.Builder
		for _, p := range planned {
			b.WriteString(`{"time":"x","level":"INFO","msg":"loadtest: late start","row":"RATE late","planned":"` + p + `","delay_ms":1793.1}` + "\n")
		}
		return b.String()
	}
	head := "-- axis from the delete of yarilo-backend-0 (10.1.114.5), 30 s into the run\n" +
		"director d1 stopped giving 10.1.114.5 at +25 s\n" +
		"director d2 gave 10.1.114.5 in every sample after the delete\n"
	for _, tc := range []struct {
		name, surv, lines, late, want string
	}{
		{name: "late only in the window", surv: surv, late: "3",
			lines: late("2026-12-28T12:16:07.1Z", "2026-12-28T12:16:19.9Z", "2026-12-28T12:17:03.0Z"),
			want: head + "sessions resumed from +26.6 s to +56.4 s\nlate from +0 s: 1\nlate from +10 s: 1\nlate from +50 s: 1\n" +
				"late in the delete window (+0 to +56.4 s): 3; outside it: 0 of 5436 deliveries\n"},
		{name: "late outside the window above the share", surv: surv, late: "56",
			lines: late(append([]string{"2026-12-28T12:16:20Z"}, repeat("2026-12-28T12:15:59.5Z", 55)...)...),
			want: head + "sessions resumed from +26.6 s to +56.4 s\nlate from -10 s: 55\nlate from +10 s: 1\n" +
				"late in the delete window (+0 to +56.4 s): 1; outside it: 55 of 5436 deliveries\n" +
				"NOT VALID: 55 late outside the delete window is above 1 % of 5436 deliveries\n"},
		{name: "a loadtest that prints no late line", surv: surv, late: "240",
			want: head + "sessions resumed from +26.6 s to +56.4 s\nNOT VALID: 0 late lines for 240 late starts: the loadtest image prints no late line\n"},
		{name: "no session resumed after the delete", surv: noResume, late: "1", lines: late("2026-12-28T12:16:20Z"),
			want: head + "NOT VALID: no session resumed after the delete\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := write(t, filepath.Join(dir, "surv-busy.out"), tc.surv)
			write(t, filepath.Join(dir, "surv-busy", "pins.txt"), pins)
			log := write(t, filepath.Join(dir, "bg-lmtp.log"), tc.lines+lmtpSummary(map[string][2]string{"DATA": {"6000", "10"}, "RATE late": {tc.late, "0.4"}}))
			got := runFuncs(t, diskFuncs(t), `dl_axis '`+out+`' '`+dir+`/surv-busy' u26@d00001.test '`+log+`' 10 1`)
			if got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// The trim plan expunges only the oldest messages over the limit, and only in
// a folder over it; nothing at all when no folder is (docs-internal#651).
func TestTheTrimPlanCutsOnlyFoldersOverTheLimit(t *testing.T) {
	block := func(k, folder, n string) string {
		return `t` + k + `a SELECT ` + folder + `\r\nt` + k + `b SEARCH RETURN (SAVE) 1:` + n + `\r\nt` + k +
			`c UID STORE $ +FLAGS.SILENT (\\Deleted)\r\nt` + k + `d UID EXPUNGE $\r\n`
	}
	for _, tc := range []struct{ name, in, want string }{
		{"under the limit", "INBOX 200\nLoad1 12\n", ""},
		{"over the limit", "INBOX 350\nLoad1 200\nLoad2 201\n", block("1", "INBOX", "150") + block("2", "Load2", "1")},
		{"empty input", "", ""},
	} {
		in := write(t, filepath.Join(t.TempDir(), "counts"), tc.in)
		if got := runFuncs(t, diskFuncs(t), `dl_trim_plan 200 < '`+in+`'`); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}
