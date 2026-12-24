package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// gitCheckout makes a one-commit checkout at dir with the given subject.
func gitCheckout(t *testing.T, dir, subject string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", subject},
	} {
		if out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

// The run deploys ACCEPT_CHART's helm/ and helm_values/ when it is set, this
// checkout's when it is not, prints the chart's commit and the tag before the
// deploy, and refuses a chart checkout that is dirty or is not one.
func TestTheAcceptRunDeploysTheChartItIsGiven(t *testing.T) {
	raw, err := os.ReadFile("accept.sh")
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?ms)^accept_chart\(\) \{.*?^stand_deploy [^\n]*`).FindString(string(raw))
	if block == "" {
		t.Fatal("accept.sh has no accept_chart before its stand_deploy")
	}
	var kept []string
	for _, line := range strings.Split(block, "\n") {
		if !strings.HasPrefix(line, `. "$REPO/`) {
			kept = append(kept, line)
		}
	}

	repo := t.TempDir()
	gitCheckout(t, repo, "tooling head")
	chart := t.TempDir()
	gitCheckout(t, chart, "release chart")
	dirty := t.TempDir()
	gitCheckout(t, dirty, "dirty chart")
	if err := os.WriteFile(filepath.Join(dirty, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	plain := t.TempDir()

	cases := []struct {
		name, given string
		wantOK      bool
		wantDeploy  string
		wantChart   string
	}{
		{"no parameter", "", true, "deploy t1 " + repo + "/helm -f " + repo + "/helm_values/values-sandbox.yaml", "tooling head (" + repo + ") tag=t1"},
		{"a clean checkout", chart, true, "deploy t1 " + chart + "/helm -f " + chart + "/helm_values/values-sandbox.yaml", "release chart (" + chart + ") tag=t1"},
		{"a dirty checkout", dirty, false, "", ""},
		{"not a checkout", plain, false, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			script := "set -Eeuo pipefail\nREPO=" + repo + "\nTAG=t1\nOUT=o\n" +
				"JMAP_RANGES=x JMAP_FILL=x JMAP_CLIENTS=x JMAP_MIX=x JMAP_DURATION=x JMAP_MAX_ERRORS_IN_ROW=x JMAP_JOB_GRACE=x JMAP_BASELINE=x JMAP_MIN_SHARE=x\n" +
				"stand_deploy() { shift; echo \"deploy $*\"; }\n" + strings.Join(kept, "\n")
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "ACCEPT_CHART="+c.given)
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.wantOK {
				t.Fatalf("exit %v, want ok=%v:\n%s", err, c.wantOK, out)
			}
			got := string(out)
			if !c.wantOK {
				if strings.Contains(got, "deploy t1") {
					t.Errorf("deployed from a refused chart:\n%s", got)
				}
				return
			}
			chartAt := strings.Index(got, "-- chart: ")
			deployAt := strings.Index(got, c.wantDeploy)
			if deployAt < 0 {
				t.Errorf("output %q, want %q", got, c.wantDeploy)
			}
			if chartAt < 0 || deployAt >= 0 && chartAt > deployAt || !strings.Contains(got, c.wantChart) {
				t.Errorf("output %q, want the chart line %q before the deploy", got, c.wantChart)
			}
		})
	}
}
