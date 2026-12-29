package stand

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeKubectl answers a pod's container list with containers x's and records a
// logs call's arguments in the log file it writes.
func fakeKubectl(t *testing.T, containers int) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/usr/bin/env bash
case " $* " in
  *" get "*) printf '` + strings.Repeat("x", containers) + `' ;;
  *" logs "*) echo "args: $*" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func followFuncs(t *testing.T) string {
	t.Helper()
	return `kube() { kubectl -n "$NS" "$@"; }` + "\n" +
		scriptFuncs(t, "survival-lib.sh", "survival_follow", "survival_unfollow", "survival_whole_log")
}

// A pod's log is followed with a stream for each of its containers, prefixed;
// a job's log bare, so its JSON lines stay JSON.
func TestSurvivalFollowsEveryContainer(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		containers   int
		want, not    []string
	}{
		{"backend pod", "pod/yarilo-backend-0", 9, []string{"logs -f pod/yarilo-backend-0", "--all-containers=true --prefix", "--tail=-1", "--max-log-requests=9"}, nil},
		{"pod with no answer", "pod/gone", 0, []string{"--max-log-requests=1"}, nil},
		{"job", "job/yarilo-survival-managesieve", 9, []string{"logs -f job/yarilo-survival-managesieve", "--tail=-1", "--max-log-requests=1"}, []string{"--prefix", "--all-containers"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, out := fakeKubectl(t, tc.containers), filepath.Join(t.TempDir(), "log")
			runFuncs(t, followFuncs(t), `PATH='`+bin+`':$PATH NS=stand
survival_follow '`+tc.target+`' '`+out+`'
survival_unfollow "$SURV_FOLLOWER" 5`)
			raw, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.want {
				if !strings.Contains(string(raw), w) {
					t.Errorf("%q lacks %q", raw, w)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(string(raw), n) {
					t.Errorf("%q has %q", raw, n)
				}
			}
		})
	}
}

// A follower that does not end with its stream is stopped once its time is up.
func TestSurvivalUnfollowStopsAFollowerThatHangs(t *testing.T) {
	got := runFuncs(t, followFuncs(t), `sleep 300 &
pid=$!
survival_unfollow "$pid" 1
kill -0 "$pid" 2> /dev/null && echo alive || echo stopped`)
	if strings.TrimSpace(got) != "stopped" {
		t.Errorf("got %q, want stopped", got)
	}
}

// A job log is whole only when its first line is the driver's start line.
func TestSurvivalWholeLog(t *testing.T) {
	for _, tc := range []struct{ name, log, want string }{
		{"whole", `{"msg":"loadtest: starting","protocol":"managesieve"}` + "\n" + `{"msg":"loadtest: done"}` + "\n", "whole"},
		{"start rotated away", `{"msg":"managesieve: command refused, the session goes on"}` + "\n" + `{"msg":"loadtest: starting"}` + "\n", "cut"},
		{"empty", "", "cut"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "job.log")
			if err := os.WriteFile(f, []byte(tc.log), 0o644); err != nil {
				t.Fatal(err)
			}
			got := runFuncs(t, followFuncs(t), `survival_whole_log '`+f+`' && echo whole || echo cut`)
			if strings.TrimSpace(got) != tc.want {
				t.Errorf("got %q, want %s", got, tc.want)
			}
		})
	}
}
