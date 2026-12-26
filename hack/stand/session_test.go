package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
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
			// The in-pod storm and accept.sh's mx_probe hold their input open in
			// a loop until LOGOUT or QUIT is answered, on the line before the nc.
			if i > 0 && (strings.Contains(lines[i-1], "grep -q '^c '") || strings.Contains(lines[i-1], "grep -q '^221 '")) {
				continue
			}
			if closes.MatchString(l) {
				t.Errorf("%s:%d closes its side as soon as the conversation is written: %s", f, i+1, l)
			}
		}
	}
}

// stubServer stands in for kubectl exec … nc: it answers with STUB_LINES
// FETCH lines, the tagged answer to LOGOUT and more than a pipe holds after
// it, and then holds the connection until the client closes its side.
const stubServer = `#!/usr/bin/env bash
# A background job's stdin is /dev/null unless the descriptor is kept first.
exec 3<&0
cat <&3 > "$STUB_DIR/in" &
reader=$!
printf '* OK ready\r\na OK logged in\r\n'
i=1
while [ "$i" -le "$STUB_LINES" ]; do
  printf '* %d FETCH (UID %d BODY[HEADER.FIELDS ("SUBJECT")] {14}\r\nSubject: x %d\r\n\r\n)\r\n' "$i" "$i" "$i"
  i=$((i + 1))
done
printf 'c OK UID FETCH completed\r\n* BYE Logging out\r\nz OK LOGOUT completed\r\n* one more line after the tag\r\n'
# More after the tag than a pipe holds: a reader that leaves at the match
# then kills the writer of the rest, which pipefail reports.
i=1
while [ "$i" -le 4000 ]; do
  printf '* trailing line %d after the tag, long enough to fill a pipe\r\n' "$i"
  i=$((i + 1))
done
wait "$reader"
printf '* closed after the client\r\n'
`

// stand_session finds the tagged answer to the last command in a reply of
// more than 20,000 lines where it is not the last line, under the caller's
// pipefail, closes the client's side at once and returns the whole reply. A
// pipe into grep -q there read as no match under pipefail and left the
// session waiting out its limit (docs-internal#391).
func TestTheSessionHelperFindsTheAnswerInALongReply(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stubServer), 0o755); err != nil {
		t.Fatal(err)
	}
	script := `set -Eeuo pipefail
. ./session.sh
stand_session pod ctr host 143 30 'a LOGIN u p\r\nb EXAMINE INBOX\r\nc UID FETCH 1:* (UID)\r\nz LOGOUT\r\n'`
	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "STUB_DIR="+dir, "STUB_LINES=22000")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	start := time.Now()
	out, err := cmd.Output()
	took := time.Since(start)
	if err != nil {
		t.Fatalf("stand_session: %v: %s", err, stderr.String())
	}
	if strings.Contains(stderr.String(), "no answer") || took > 15*time.Second {
		t.Fatalf("the tagged answer was not found: waited %v for a 30 s limit; %s", took, stderr.String())
	}
	lines := strings.Count(string(out), "\n")
	for _, want := range []string{"c OK UID FETCH completed", "z OK LOGOUT completed", "* one more line after the tag", "* closed after the client"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the reply (%d lines) lacks %q", lines, want)
		}
	}
	if !regexp.MustCompile(`(?m)^stand_session: host:143 [0-9.]+s$`).MatchString(stderr.String()) {
		t.Errorf("stderr lacks the conversation's time: %q", stderr.String())
	}
	if lines < 4*22000 {
		t.Errorf("the reply has %d lines, want the whole answer", lines)
	}
	sent, err := os.ReadFile(filepath.Join(dir, "in"))
	if err != nil || !strings.Contains(string(sent), "z LOGOUT\r\n") {
		t.Errorf("the conversation the server got: %q, %v", sent, err)
	}
}

// The pre-run check keeps each account's FETCH time, per folder, in
// SMOKE_TIMES, from the session's own line: every run's report carries it
// without reading a log.
func TestThePreRunCheckKeepsEachFetchsTime(t *testing.T) {
	times := filepath.Join(t.TempDir(), "times")
	script := `set -Eeuo pipefail
. ./smoke-sealed.sh
smoke_folders() { printf 'INBOX\nJunk\n'; }
stand_session() { printf 'b OK\r\nc OK UID FETCH completed\r\nz OK\r\n'; echo "stand_session: host:143 1.250s" >&2; }
# As smoke_check calls it: in a condition.
SMOKE_PASSWORD=x
if ! found=$(smoke_unreadable u1@d00001.test); then exit 3; fi`
	cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
	cmd.Env = append(os.Environ(), "SMOKE_TIMES="+times)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("smoke_unreadable: %v: %s", err, out)
	}
	got, err := os.ReadFile(times)
	if err != nil {
		t.Fatal(err)
	}
	if want := "u1@d00001.test INBOX 1.250s\nu1@d00001.test Junk 1.250s\n"; string(got) != want {
		t.Fatalf("SMOKE_TIMES: %q, want %q", got, want)
	}
}

// Every stand or seed script that talks through stand_session sources
// session.sh itself: a script run on its own has nothing else that defines it,
// and the call then answers nothing. crypt-checks.sh did so from 4c46bc4e
// on, and every MAILCRYPT window's size and reference checks read the empty
// answer as FAIL.
func TestEveryStandSessionCallerSourcesTheHelper(t *testing.T) {
	var scripts []string
	for _, glob := range []string{"*.sh", "../db/*.sh"} {
		m, err := filepath.Glob(glob)
		if err != nil {
			t.Fatal(err)
		}
		scripts = append(scripts, m...)
	}
	callers := 0
	for _, p := range scripts {
		if filepath.Base(p) == "session.sh" {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		if !regexp.MustCompile(`(?m)^[^#\n]*\bstand_session\s`).MatchString(src) {
			continue
		}
		callers++
		if !regexp.MustCompile(`(?m)^\s*\.\s.*session\.sh"`).MatchString(src) {
			t.Errorf("%s calls stand_session and does not source session.sh", p)
		}
	}
	if callers < 5 {
		t.Fatalf("found %d scripts calling stand_session; the scan reads none of them", callers)
	}
}

// The reference check takes its vector out through IMAP, so the index drops
// the row with the file; rm only for a file the index never saw (no uid). It
// then counts u99 and holds that to failed 0 (docs-internal#399).
func TestTheReferenceCheckTakesItsVectorOutThroughIMAP(t *testing.T) {
	b, err := os.ReadFile("crypt-checks.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	expunge := strings.Index(src, "UID EXPUNGE $uid")
	rm := strings.Index(src, `in_pod "rm -f $home/tmp/reference-window.$ARM $home/new/reference-window`)
	guard := strings.Index(src, `if [ -n "$uid" ]; then`)
	if guard < 0 {
		t.Fatal("the uid guard is gone")
	}
	elseAt := strings.Index(src[guard:], "\nelse\n")
	fiAt := strings.Index(src[guard:], "\nfi\n")
	switch {
	case expunge < 0:
		t.Fatal("the reference check takes no vector out through UID EXPUNGE")
	case rm < 0 || elseAt < 0 || fiAt < 0:
		t.Fatal("the rm fallback or its branch is gone")
	case !(expunge < guard+elseAt && guard+elseAt < rm && rm < guard+fiAt):
		t.Fatal("rm runs outside the branch for a vector the index never saw")
	case !strings.Contains(src, "verdict reference-clean") || !strings.Contains(src, `"${cfailed:-x}" != 0`):
		t.Fatal("no reference-clean verdict holding u99's count to failed 0")
	}
}

// quitServer stands in for kubectl exec … busybox nc after a QUIT: it answers,
// the server closes, and nc keeps running until its own input ends.
const quitServer = `#!/usr/bin/env bash
printf '220 ready\r\n250 ok\r\n221 2.0.0 Bye\r\n'
cat >/dev/null
`

// A conversation that ends in QUIT is done at the answer to QUIT, not at the
// limit; an empty done-regex, a wait for the server's close that busybox nc
// never reports, is refused at once (docs-internal#442).
func TestASessionEndingInQUITIsDoneAtItsAnswer(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(quitServer), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, done string
		refused    bool
	}{
		{"the answer to QUIT", "^221 ", false},
		{"an empty done-regex", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := `set -Eeuo pipefail
. ./session.sh
stand_session pod ctr host 24 30 'LHLO x\r\nQUIT\r\n' "$DONE"`
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "DONE="+tc.done)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			start := time.Now()
			out, err := cmd.Output()
			took := time.Since(start)
			if took > 5*time.Second {
				t.Fatalf("waited %v of a 30 s limit: %s", took, stderr.String())
			}
			if tc.refused {
				if err == nil || !strings.Contains(stderr.String(), "empty done-regex") {
					t.Fatalf("an empty done-regex was taken: %v %q", err, stderr.String())
				}
				return
			}
			if err != nil || !strings.Contains(string(out), "221 2.0.0 Bye") {
				t.Fatalf("stand_session: %v, out %q, %s", err, out, stderr.String())
			}
		})
	}
}

// No caller hands stand_session an empty done-regex (docs-internal#442).
func TestNoStandSessionCallerWaitsForTheClose(t *testing.T) {
	scripts, err := filepath.Glob("*.sh")
	if err != nil {
		t.Fatal(err)
	}
	empty := regexp.MustCompile(`\bstand_session\s.*\s''(\s|$)`)
	for _, p := range scripts {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		// A call continued over lines with a backslash is read as one line.
		for i, l := range strings.Split(strings.ReplaceAll(string(b), "\\\n", " "), "\n") {
			if empty.MatchString(l) {
				t.Errorf("%s: call %d passes an empty done-regex: %s", p, i+1, strings.TrimSpace(l))
			}
		}
	}
}

// stand_session refuses an empty done-regex (docs-internal#442), so a call
// that passes one fails every time it runs. fill-over-quota.sh kept one after
// the refusal landed; accept.sh never reached it, since its account is already
// over quota, and the COMPRESS window's seed failed on it five times running.
// Every call in the stand, db and sandbox scripts names the answer it waits for.
func TestNoStandSessionCallPassesAnEmptyDoneRegex(t *testing.T) {
	empty := regexp.MustCompile(`\bstand_session\b.*\s(''|"")(\s|$)`)
	if !empty.MatchString(`  } | stand_session "$POD" yarilo-imap "$HOST" 24 120 - '' 2>&1`) {
		t.Fatal("the check misses the form fill-over-quota.sh had")
	}
	var files []string
	for _, dir := range []string{".", filepath.Join("..", "db"), filepath.Join("..", "sandbox")} {
		m, err := filepath.Glob(filepath.Join(dir, "*.sh"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	calls := 0
	for _, f := range files {
		if filepath.Base(f) == "session.sh" {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			l := strings.TrimSpace(line)
			if strings.HasPrefix(l, "#") || !strings.Contains(l, "stand_session ") {
				continue
			}
			calls++
			if empty.MatchString(l) {
				t.Errorf("%s:%d passes stand_session an empty done-regex, which it refuses: %s", f, i+1, l)
			}
		}
	}
	if calls < 10 {
		t.Fatalf("found %d stand_session calls: the scan reads too little", calls)
	}
}
