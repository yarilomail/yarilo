package stand

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A conversation piped into nc closes the client's side once it is written,
// and the login proxies give the backend 5 s after that: a longer answer came
// back cut (docs-internal#390). Every stand script talks through
// stand_session, or keeps its side open until the replies are read.
func TestNoStandScriptClosesItsSideBeforeTheAnswer(t *testing.T) {
	// Scripts that hold a named pipe open and read every reply before they
	// close it: the pattern stand_session generalises.
	keepsOpen := map[string]bool{
		"session.sh":        true,
		"fill-mailboxes.sh": true,
		"lmtp-rate.sh":      true,
		"lmtp-phases.sh":    true,
		// Runs on the FreeBSD host against its own ports, not through the
		// cluster's login proxies; its timed sessions are an open question
		// (docs-internal#390).
		"accept-freebsd.sh": true,
	}
	// nc fed by a pipe, a here-string or a plain file: each ends its input,
	// and so the client's side, as soon as it is written.
	closes := regexp.MustCompile(`\|\s*(\S+\s+)*nc\s|(^|[\s;(])nc\s[^|]*<\s*[/"$]`)
	var files []string
	for _, dir := range []string{".", filepath.Join("..", "db")} {
		m, err := filepath.Glob(filepath.Join(dir, "*.sh"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	for _, f := range files {
		if keepsOpen[filepath.Base(f)] {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(raw), "\n")
		for i, line := range lines {
			l := strings.TrimSpace(line)
			if strings.HasPrefix(l, "#") || !strings.Contains(l, "nc ") {
				continue
			}
			// The in-pod storm holds its input open in a loop until LOGOUT is
			// answered; the loop sits on the line before the nc.
			if i > 0 && strings.Contains(lines[i-1], "grep -q '^c '") {
				continue
			}
			if closes.MatchString(l) {
				t.Errorf("%s:%d closes its side as soon as the conversation is written: %s", f, i+1, l)
			}
		}
	}
}
