package pipelines

import (
	"regexp"
	"strings"
	"testing"
)

// shellcheck runs on every shell script a pull request changes, whatever else
// it changes, and the tree is recorded as gated only when it passed: in the
// scripts' own job it ran only for a pull request of scripts alone (#2839).
func TestEveryChangedShellScriptIsChecked(t *testing.T) {
	gate := readWorkflow(t, "gate.yml")
	job := regexp.MustCompile(`(?ms)^  shellcheck:\n(.*?)^  [a-z]`).FindStringSubmatch(gate)
	if job == nil {
		t.Fatal("gate.yml has no shellcheck job")
	}
	body := job[1]
	if strings.Contains(body, "needs:") || strings.Contains(body, "needs.changes") {
		t.Error("the shellcheck job waits on what else the pull request changes")
	}
	if !strings.Contains(body, `-- '*.sh'`) {
		t.Error("the shellcheck job does not take every changed *.sh")
	}
	if !strings.Contains(body, "shellcheck -S error") {
		t.Error("the shellcheck job does not run shellcheck")
	}
	record := regexp.MustCompile(`(?ms)^  record:\n(.*?)^    steps:`).FindStringSubmatch(gate)
	if record == nil || !strings.Contains(record[1], "shellcheck]") || !strings.Contains(record[1], "needs.shellcheck.result == 'success'") {
		t.Error("the gated tree is recorded without the shellcheck job passing")
	}
}
