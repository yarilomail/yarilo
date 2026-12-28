package stand

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A saved client log keeps no password: imaptest prints the whole command of
// a stalled LOGIN, and the summary of a failed one quoted it too (#3062).
func TestASavedClientLogHidesTheLoginPassword(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`1 LOGIN "u8@d00001.test" "Secr3t!x"`, `1 LOGIN "u8@d00001.test" <PW>`},
		{`stalled for 16 secs in command: 1 LOGIN "u109@d00003.test" "a b"`, `stalled for 16 secs in command: 1 LOGIN "u109@d00003.test" <PW>`},
		{`1 LOGIN "u1@d00001.test" "p\"w"`, `1 LOGIN "u1@d00001.test" <PW>`},
		{`"firstError": "imap: LOGIN \"u29@d00001.test\" \"zz9-Q\": NO [UNAVAILABLE]",`, `"firstError": "imap: LOGIN \"u29@d00001.test\" <PW>: NO [UNAVAILABLE]",`},
		{`a1 LOGIN u1 plainpw`, `a1 LOGIN u1 <PW>`},
		{`a2 AUTHENTICATE PLAIN AHUxAHB3`, `a2 AUTHENTICATE PLAIN <PW>`},
		{`a3 login u1@d00001.test lowpw`, `a3 login u1@d00001.test <PW>`},
		{`a4 Login "u2@d00001.test" "Mixed pw"`, `a4 Login "u2@d00001.test" <PW>`},
		{`a5 authenticate plain AHUyAHB3`, `a5 authenticate plain <PW>`},
		{`a3 SELECT INBOX`, `a3 SELECT INBOX`},
		{`imap: LOGIN: NO [AUTHENTICATIONFAILED]`, `imap: LOGIN: NO [AUTHENTICATIONFAILED]`},
	} {
		cmd := exec.CommandContext(t.Context(), "bash", "mask-login.sh")
		cmd.Stdin = strings.NewReader(tc.in + "\n")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSuffix(string(out), "\n"); got != tc.want {
			t.Errorf("%s\n got %s\nwant %s", tc.in, got, tc.want)
		}
	}
}

// Every script that saves the log of a client job saves it through the
// filter; a new one that does not turns this red.
func TestEverySavedClientLogGoesThroughTheFilter(t *testing.T) {
	for _, f := range []string{"accept.sh", "accept-freebsd.sh", "auth-outage.sh", "crypt-scenarios.sh", "run-job.sh", "store-parallel.sh"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for i, l := range strings.Split(string(b), "\n") {
			saves := (strings.Contains(l, "kube logs") || strings.Contains(l, `as_client "$IMAPTEST`)) && strings.Contains(l, "> \"")
			if !saves {
				continue
			}
			n++
			if !strings.Contains(l, "mask-login.sh") {
				t.Errorf("%s:%d saves a client log without mask-login.sh: %s", f, i+1, strings.TrimSpace(l))
			}
		}
		if n == 0 {
			t.Errorf("%s: no saved client log found; the check no longer sees the script", f)
		}
	}
}

// No script of hack/ puts a password on a command line, where the process
// list of the runner or of a pod shows it: mysql reads MYSQL_PWD, openssl
// reads stdin (docs-internal#651).
func TestNoScriptPutsAPasswordOnACommandLine(t *testing.T) {
	bad := regexp.MustCompile(`mysql\b[^\n|]*\s-p["$]|openssl passwd( -[0-9a-z]+)* "\$`)
	n := 0
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".sh") {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		n++
		for i, l := range strings.Split(string(b), "\n") {
			if bad.MatchString(l) {
				t.Errorf("%s:%d puts a password on a command line: %s", path, i+1, strings.TrimSpace(l))
			}
		}
		return nil
	})
	if err != nil || n == 0 {
		t.Fatalf("walked %d scripts: %v", n, err)
	}
}

// A job template gives a password through env and a -*-env flag that names
// the variable; $(VAR) in args puts the value in the argv of the pod's
// process (#3063). imaptest reads its password only from argv, so its job is
// the one exception.
func TestNoJobTemplatePutsAPasswordInItsArgs(t *testing.T) {
	bad := regexp.MustCompile(`^\s*- -[a-z0-9-]+=.*\$\([A-Z_]*PASSWORD\)`)
	n := 0
	for _, dir := range []string{"../loadtest", "../smoketest"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			n++
			for i, l := range strings.Split(string(b), "\n") {
				if bad.MatchString(l) {
					t.Errorf("%s:%d puts a password in its args: %s", path, i+1, strings.TrimSpace(l))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if n < 7 {
		t.Fatalf("read %d job templates, want the 6 loadtest ones and the smoketest one", n)
	}
}
