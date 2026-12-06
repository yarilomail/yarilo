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
