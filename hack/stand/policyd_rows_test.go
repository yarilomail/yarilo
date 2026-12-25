package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

// acceptFunc is one function of accept.sh, as the run defines it.
func acceptFunc(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("accept.sh")
	if err != nil {
		t.Fatal(err)
	}
	fn := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}`).FindString(string(raw))
	if fn == "" {
		t.Fatalf("accept.sh has no %s", name)
	}
	return fn
}

func runAcceptFunc(t *testing.T, fn, call string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "bash", "-c", "set -Eeuo pipefail\n"+fn+"\n"+call).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", call, err, out)
	}
	return string(out)
}

// The reply to RCPT TO is the fourth final reply; a continuation line is not
// a reply, and a transcript without the greeting gives none.
func TestTheRcptReplyOfAnMXProbe(t *testing.T) {
	fn := acceptFunc(t, "rcpt_reply")
	for _, tc := range []struct {
		name, transcript, want string
	}{
		{"accepted", "220 relay-mx ESMTP\r\n250-relay-mx\r\n250 8BITMIME\r\n250 2.1.0 Ok\r\n250 2.1.5 Ok\r\n354 go\r\n", "250 2.1.5 Ok\n"},
		{"refused", "220 relay-mx ESMTP\r\n250-relay-mx\r\n250 8BITMIME\r\n250 2.1.0 Ok\r\n450 4.7.1 <u40@d00001.test>: Recipient address rejected: limit\r\n554 5.5.1 no valid recipients\r\n", "450 4.7.1 <u40@d00001.test>: Recipient address rejected: limit\n"},
		{"no greeting", "error: pod not ready\r\n250 2.1.5 Ok\r\n", "none\n"},
		{"nothing", "", "none\n"},
	} {
		f := filepath.Join(t.TempDir(), "t.smtp")
		if err := os.WriteFile(f, []byte(tc.transcript), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := runAcceptFunc(t, fn, "rcpt_reply "+f); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A submission refusal is the first server reply of 4xx or 5xx in the curl -v
// transcript, enhanced code included; client lines and 2xx replies are not.
func TestTheRefusalOfASubmission(t *testing.T) {
	fn := acceptFunc(t, "submit_refusal")
	for _, tc := range []struct {
		name, transcript, want string
	}{
		{"over the limit", "> MAIL FROM:<u41@d00001.test>\r\n< 250 2.1.0 Ok\r\n> RCPT TO:<u2@d00001.test>\r\n< 450 4.7.1 send limit reached\r\n* RCPT failed: 450\r\n", "450 4.7.1 send limit reached\n"},
		{"multiline", "< 250-mail\r\n< 550-5.7.1 one\r\n< 550 5.7.1 two\r\n", "550-5.7.1 one\n"},
		{"accepted", "< 250 2.1.5 Ok\r\n< 250 2.0.0 queued\r\n", ""},
		{"a client line with a code", "> 450 4.7.1 typed\r\n", ""},
	} {
		f := filepath.Join(t.TempDir(), "t.smtp")
		if err := os.WriteFile(f, []byte(tc.transcript), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := runAcceptFunc(t, fn, "submit_refusal "+f); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// pd_used reads the direction asked from the status JSON of yarctl policyd.
func TestTheUsedCounterOfAPolicydStatus(t *testing.T) {
	fn := acceptFunc(t, "pd_used")
	const status = `{"user":"u40@d00001.test","send":{"used":7,"limit":300},"receive":{"used":2,"limit":3}}`
	for _, tc := range []struct{ dir, want string }{{"send", "7\n"}, {"receive", "2\n"}} {
		if got := runAcceptFunc(t, fn, "printf '%s' '"+status+"' | pd_used "+tc.dir); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.dir, got, tc.want)
		}
	}
}

// pd_submit keeps the server's replies and curl's status lines, never the
// client's lines (AUTH carries the password), and returns curl's exit.
func TestASubmitTranscriptHoldsNoClientLine(t *testing.T) {
	fn := acceptFunc(t, "pd_submit")
	for _, tc := range []struct {
		name, curl, wantRC string
	}{
		{"sent", "0", "rc=0"},
		{"refused", "55", "rc=55"},
	} {
		out := t.TempDir()
		fake := `curl_as() { printf '* Connected\n> EHLO x\n< 250-mail\n> AUTH PLAIN AHUxAHNlY3JldA==\n< 235 2.7.0 ok\n> RCPT TO:<u2@d00001.test>\n< 450 4.7.1 limit\n' >&2; return ` + tc.curl + `; }`
		call := "PASSWORD=p MAIL_HOST=h SUBMISSION_IP=i OUT=" + out + "; mkdir -p $OUT/policyd; set +e; pd_submit u41@d00001.test u2@d00001.test m1; echo rc=$?; cat $OUT/policyd/m1.smtp"
		got := runAcceptFunc(t, fake+"\n"+fn, call)
		want := tc.wantRC + "\n* Connected\n< 250-mail\n< 235 2.7.0 ok\n< 450 4.7.1 limit\n"
		if got != want {
			t.Errorf("%s: %q, want %q", tc.name, got, want)
		}
	}
}

// A probe the spam policy filed into Junk still counts as landed, and the
// folder is named; nowhere after the minute is a failure.
func TestTheReceiveProbeLandsInInboxOrJunk(t *testing.T) {
	fn := acceptFunc(t, "pd_landed")
	for _, tc := range []struct {
		name, folder, want string
	}{
		{"in INBOX", "INBOX", "INBOX\n"},
		{"filed into Junk", "Junk", "Junk\n"},
		{"nowhere", "none", "missing\n"},
	} {
		out := t.TempDir()
		if err := os.MkdirAll(filepath.Join(out, "policyd"), 0o755); err != nil {
			t.Fatal(err)
		}
		fake := `OUT=` + out + ` PASSWORD=x
sleep() { :; }
imap_session() { case "$1" in *"SELECT ` + tc.folder + `\r\n"*) echo '* ESEARCH (TAG "c") UID ALL 7' ;; *) echo 'c OK' ;; esac; }
`
		if got := runAcceptFunc(t, fake+fn, `pd_landed u40@d00001.test xpd-1 || echo missing`); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
