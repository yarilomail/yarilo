package stand

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Under pipefail, printf or echo of an answer piped into a reader that
// leaves early (grep -q, grep -m, head) fails whenever the answer is longer
// than the pipe holds: the writer dies of SIGPIPE after the match. The smoke
// check read a whole FETCH as unfinished that way, 181 times in 200
// (docs-internal#391). Such checks read a here-string or a kept file.
func TestNoAnswerIsPipedIntoAnEarlyReaderUnderPipefail(t *testing.T) {
	early := regexp.MustCompile(`(^|[\s;($])(printf|echo)\b[^|()]*\|.*(\bgrep\s+(\S+\s+)*-[a-zA-Z]*[qm][a-zA-Z]*\b|\bhead\b)`)
	var files []string
	for _, dir := range []string{".", filepath.Join("..", "db"), filepath.Join("..", "sandbox")} {
		m, err := filepath.Glob(filepath.Join(dir, "*.sh"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	checked := 0
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "pipefail") {
			continue
		}
		checked++
		for i, line := range strings.Split(string(raw), "\n") {
			l := strings.TrimSpace(line)
			if strings.HasPrefix(l, "#") {
				continue
			}
			if early.MatchString(l) {
				t.Errorf("%s:%d pipes an answer into a reader that leaves early: %s", f, i+1, l)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no script under pipefail found: the check reads nothing")
	}
}

// pipefailExceptions are the conditions that pipe into an early reader and
// stay: the file, a piece of the line, and why it cannot fail that way.
var pipefailExceptions = []struct{ file, line, why string }{}

// Under pipefail, any command piped into a reader that leaves early (grep -q,
// grep -m, head) can fail the pipeline after the match: the writer dies of
// SIGPIPE on the rest. As a condition (if, elif, while, until, && or ||, a
// function's last word) that turns a match into none (docs-internal#391).
// Such a condition reads a variable through a here-string instead.
func TestNoConditionPipesIntoAnEarlyReaderUnderPipefail(t *testing.T) {
	pipe := regexp.MustCompile(`(^|[^|])\|\s*(grep\s+(\S+\s+)*-[a-zA-Z]*[qm][a-zA-Z]*\b|head\b)`)
	condition := regexp.MustCompile(`(^|[\s;{(])(if|elif|while|until)\s|&&|\|\|`)
	// A function whose last word is the grep answers with its status.
	statusFunc := regexp.MustCompile(`\|\s*grep\s+(\S+\s+)*-[a-zA-Z]*[qm][a-zA-Z]*\b[^|]*;\s*\}\s*$`)
	// || true and || : throw the status away: the pipeline is a value.
	ignored := regexp.MustCompile(`\|\|\s*(true|:)\b`)
	quoted := regexp.MustCompile(`'[^']*('|$)`)
	var files []string
	for _, dir := range []string{".", filepath.Join("..", "db"), filepath.Join("..", "sandbox")} {
		m, err := filepath.Glob(filepath.Join(dir, "*.sh"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	used := map[int]bool{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "pipefail") {
			continue
		}
	lines:
		for i, line := range strings.Split(string(raw), "\n") {
			l := strings.TrimSpace(line)
			if strings.HasPrefix(l, "#") {
				continue
			}
			// What a single-quoted string holds runs elsewhere (a template,
			// a remote shell) or is data.
			bare := ignored.ReplaceAllString(quoted.ReplaceAllString(l, "''"), "")
			if !pipe.MatchString(bare) || !(condition.MatchString(bare) || statusFunc.MatchString(bare)) {
				continue
			}
			for k, ex := range pipefailExceptions {
				if filepath.Base(f) == ex.file && strings.Contains(l, ex.line) {
					used[k] = true
					continue lines
				}
			}
			t.Errorf("%s:%d tests a pipe into a reader that leaves early: %s", f, i+1, l)
		}
	}
	for k, ex := range pipefailExceptions {
		if !used[k] {
			t.Errorf("exception %s %q matches nothing: remove it", ex.file, ex.line)
		}
	}
}

// kubectlIntoEarlyReader matches kubectl output, straight or through a kube
// helper, piped into a reader that leaves early.
var singleQuoted = regexp.MustCompile(`'[^']*'`)

var kubectlIntoEarlyReader = regexp.MustCompile(`\bkube(ctl)?\s[^|]*\|\s*(head\b|grep\s+(\S+\s+)*-[a-zA-Z]*[qm][a-zA-Z]*\b)`)

// kubectl writes a pod list line by line. Piped into head, it dies of SIGPIPE
// whenever head leaves before the second line, and under pipefail the lookup
// fails: fill-over-quota.sh ended with no line at all, once in 40 tries on
// two backend pods (docs-internal#458). Every script of the stand and of
// hack/db reads the first pod with first_pod from pods.sh, which takes the
// whole list.
func TestNoKubectlOutputIsCutByAnEarlyReader(t *testing.T) {
	for _, old := range []string{
		`BACKEND_POD=$(kube get pods -l app.kubernetes.io/component=backend -o name 2>/dev/null | head -1 | cut -d/ -f2)`,
		`ip=$(kube exec "$(kube get pods -l app.kubernetes.io/component=director -o name | head -1 | cut -d/ -f2)" -- \`,
		`kubectl -n x get pods -o name | grep -q backend`,
	} {
		if !kubectlIntoEarlyReader.MatchString(old) {
			t.Fatalf("the check misses the old form: %s", old)
		}
	}
	var files []string
	for _, dir := range []string{".", filepath.Join("..", "db"), filepath.Join("..", "sandbox")} {
		m, err := filepath.Glob(filepath.Join(dir, "*.sh"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) < 40 {
		t.Fatalf("found %d scripts: the check reads too little", len(files))
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			l := strings.TrimSpace(line)
			if strings.HasPrefix(l, "#") {
				continue
			}
			// A pipe inside a quoted remote command runs in the pod, on its
			// own output: kubectl carries one line back.
			if kubectlIntoEarlyReader.MatchString(singleQuoted.ReplaceAllString(l, "''")) {
				t.Errorf("%s:%d cuts kubectl output with an early reader; use first_pod or read the whole output: %s", f, i+1, l)
			}
		}
	}
}
