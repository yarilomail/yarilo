package stand

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// fakePods answers the backend pod list from the file pods and starts each
// logs call as a line "args: ..." in the follower's file.
func fakePods(t *testing.T) (bin, pods string) {
	t.Helper()
	bin = t.TempDir()
	pods = filepath.Join(bin, "pods")
	script := `#!/usr/bin/env bash
case " $* " in
  *" get "*) cat '` + pods + `' ;;
  *" logs "*) echo "args: $*" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, pods
}

// A scan follows each running yarilo-fts container once, with its own file:
// a pod deployed again or a container restarted is a new file, a container
// not running yet has none until a later scan (#3116).
func TestTheFTSFollowerTakesEachRunningContainerOnce(t *testing.T) {
	funcs := `kube() { kubectl -n "$NS" "$@"; }` + "\n" + scriptFuncs(t, "survival-lib.sh", "fts_follow_scan")
	bin, pods := fakePods(t)
	dir := t.TempDir()
	for _, scan := range []struct {
		name, pods string
		want       []string
	}{
		{"two running, one waiting",
			"yarilo-backend-0 aaaaaaaa-1 0 2026-12-31T17:20:00Z\nyarilo-backend-1 bbbbbbbb-1 0 2026-12-31T17:20:01Z\nyarilo-backend-2 cccccccc-1 0 \n",
			[]string{"fts-yarilo-backend-0-aaaaaaaa-0.log", "fts-yarilo-backend-1-bbbbbbbb-0.log"}},
		{"the same again, the third running",
			"yarilo-backend-0 aaaaaaaa-1 0 2026-12-31T17:20:00Z\nyarilo-backend-1 bbbbbbbb-1 0 2026-12-31T17:20:01Z\nyarilo-backend-2 cccccccc-1 0 2026-12-31T17:20:09Z\n",
			[]string{"fts-yarilo-backend-0-aaaaaaaa-0.log", "fts-yarilo-backend-1-bbbbbbbb-0.log", "fts-yarilo-backend-2-cccccccc-0.log"}},
		{"backend-1 deployed again, backend-0 restarted",
			"yarilo-backend-0 aaaaaaaa-1 1 2026-12-31T17:30:00Z\nyarilo-backend-1 dddddddd-1 0 2026-12-31T17:30:01Z\nyarilo-backend-2 cccccccc-1 0 2026-12-31T17:20:09Z\n",
			[]string{"fts-yarilo-backend-0-aaaaaaaa-0.log", "fts-yarilo-backend-0-aaaaaaaa-1.log", "fts-yarilo-backend-1-bbbbbbbb-0.log",
				"fts-yarilo-backend-1-dddddddd-0.log", "fts-yarilo-backend-2-cccccccc-0.log"}},
	} {
		if err := os.WriteFile(pods, []byte(scan.pods), 0o600); err != nil {
			t.Fatal(err)
		}
		runFuncs(t, funcs, `PATH='`+bin+`':$PATH NS=stand
fts_follow_scan '`+dir+`'
wait`)
		got, _ := filepath.Glob(filepath.Join(dir, "fts-*.log"))
		for i := range got {
			got[i] = filepath.Base(got[i])
		}
		sort.Strings(got)
		if strings.Join(got, " ") != strings.Join(scan.want, " ") {
			t.Fatalf("%s: followed %v, want %v", scan.name, got, scan.want)
		}
		pids := strings.Fields(read(t, filepath.Join(dir, "followers.pids")))
		if len(pids) != len(scan.want) {
			t.Errorf("%s: %d followers started over the scans, want %d", scan.name, len(pids), len(scan.want))
		}
	}
	if args := read(t, filepath.Join(dir, "fts-yarilo-backend-1-dddddddd-0.log")); !strings.Contains(args, "logs -f pod/yarilo-backend-1 -c yarilo-fts --prefix --tail=-1") {
		t.Errorf("follower called %q", args)
	}
}

// SURV_FOLLOW names the containers to follow, each with its own files, which
// the yarilo-fts readers do not take for theirs.
func TestTheFollowerTakesTheNamedContainers(t *testing.T) {
	funcs := `kube() { kubectl -n "$NS" "$@"; }` + "\n" + scriptFuncs(t, "survival-lib.sh", "fts_follow_scan")
	for _, tc := range []struct{ name, follow, want string }{
		{"by default", "", "fts-p-aaaaaaaa-0.log"},
		{"three", "yarilo-imap yarilo-lmtp yarilo-fts", "fts-p-aaaaaaaa-0.log imap-p-aaaaaaaa-0.log lmtp-p-aaaaaaaa-0.log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, pods := fakePods(t)
			dir := t.TempDir()
			write(t, pods, "p aaaaaaaa-1 0 2027-01-02T17:20:00Z\n")
			runFuncs(t, funcs, `PATH='`+bin+`':$PATH NS=stand SURV_FOLLOW='`+tc.follow+`'
fts_follow_scan '`+dir+`'
wait`)
			got, _ := filepath.Glob(filepath.Join(dir, "*.log"))
			for i, f := range got {
				got[i] = filepath.Base(f)
				c, _, _ := strings.Cut(got[i], "-")
				if args := read(t, f); !strings.Contains(args, "-c yarilo-"+c+" ") {
					t.Errorf("%s holds the log of %q", got[i], args)
				}
			}
			if g := strings.Join(got, " "); g != tc.want {
				t.Errorf("followed %q, want %q", g, tc.want)
			}
		})
	}
}

// A line the session follower kept and the scenario's own capture also holds
// is counted once by every reader (#3116).
func TestTheReadersCountALineInTwoLogsOnce(t *testing.T) {
	dir := t.TempDir()
	reconcile := `[pod/yarilo-backend-1/yarilo-fts] {"time":"2026-12-31T17:30:04Z","level":"INFO","msg":"fts: folder index holds documents of messages that are gone","service":"fts","job_id":1,"user":"u27@d00001.test","folder":"INBOX","documents":201,"messages":200,"checkpoint_uid":201}` + "\n"
	giving := `[pod/yarilo-backend-1/yarilo-imap] {"time":"2026-12-31T17:40:19.4Z","level":"WARN","msg":"search: fts catch-up giving up","user":"u27@d00001.test","reason":"status error"}` + "\n"
	refusal := `[pod/yarilo-backend-1/yarilo-imap] {"time":"2026-12-31T17:40:19.5Z","level":"WARN","msg":"imap: fts notify failed","user":"u27@d00001.test","folder":"INBOX","err":"locks: resource is busy"}` + "\n"
	one, two := filepath.Join(dir, "backend-deleted.log"), filepath.Join(dir, "fts-yarilo-backend-1-bbbbbbbb-0.log")
	write(t, one, reconcile+giving+refusal)
	write(t, two, reconcile+giving+refusal)
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_reconciles", "survival_giving_up", "survival_lock_holders")
	for _, tc := range []struct {
		name, call, want string
	}{
		{"reconcile", "survival_reconciles ''", "1 2026-12-31T17:30:04Z 2026-12-31T17:30:04Z yarilo-backend-1 1 0 1\n"},
		{"giving up", "survival_giving_up 2026-12-31T00:00:00Z", "1 2026-12-31T17:40:19Z 2026-12-31T17:40:19Z status error\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runFuncs(t, funcs, tc.call+" '"+one+"' '"+two+"'"); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("reconcile and its notice", func(t *testing.T) {
		notice := `[pod/yarilo-backend-1/yarilo-fts] {"time":"2026-12-31T17:30:04.050Z","level":"DEBUG","msg":"fts: expunge document","service":"fts","user":"u27@d00001.test","folder":"INBOX","uid":201,"ok":true}` + "\n"
		a, b := filepath.Join(dir, "follow-a.log"), filepath.Join(dir, "follow-b.log")
		write(t, a, reconcile+notice)
		write(t, b, reconcile+notice)
		got := runFuncs(t, scriptFuncs(t, "survival-lib.sh", "survival_reconcile_follow"), "survival_reconcile_follow '"+a+"' '"+b+"'")
		if n := strings.Count(strings.TrimSpace(got), "\n") + 1; strings.TrimSpace(got) == "" || n != 1 {
			t.Errorf("got %q, want one reconcile", got)
		}
	})
	t.Run("lock refusal", func(t *testing.T) {
		got := runFuncs(t, funcs, "survival_lock_holders 2026-12-31T00:00:00Z '"+one+"' '"+two+"'")
		if !strings.HasPrefix(got, "1 ") {
			t.Errorf("got %q, want one refusal", got)
		}
	})
}

// The report names each kept file with its size, lines and first and last
// times, so a stream that broke early or lost the start shows in it (#3116).
func TestTheKeptLogsAreReportedWithTheirSpan(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "fts-yarilo-backend-0-aaaaaaaa-0.log"),
		`[pod/yarilo-backend-0/yarilo-fts] {"time":"2026-12-31T17:20:01.5Z","msg":"fts: started"}`+"\n"+
			`[pod/yarilo-backend-0/yarilo-fts] {"time":"2026-12-31T17:42:46Z","msg":"fts: status"}`+"\n")
	write(t, filepath.Join(dir, "fts-yarilo-backend-1-bbbbbbbb-0.log"),
		`[pod/yarilo-backend-1/yarilo-fts] {"time":"2026-12-31T17:20:02Z","msg":"fts: started"}`+"\n")
	got := runFuncs(t, scriptFuncs(t, "survival-lib.sh", "fts_kept_logs"), "fts_kept_logs '"+dir+"'/fts-*.log '"+dir+"/absent.log'")
	want := "fts-yarilo-backend-0-aaaaaaaa-0.log 175 2 2026-12-31T17:20:01.5Z 2026-12-31T17:42:46Z\n" +
		"fts-yarilo-backend-1-bbbbbbbb-0.log 87 1 2026-12-31T17:20:02Z 2026-12-31T17:20:02Z\n"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The scenario prints the kept files' span when it reads them.
func TestSurvivalIMAPReportsTheKeptLogs(t *testing.T) {
	if !strings.Contains(read(t, "survival-imap.sh"), "\n  fts_kept_logs \"$SURV_FTS_LOGS\"/fts-*.log\n") {
		t.Error("survival-imap.sh does not report the kept files")
	}
}
