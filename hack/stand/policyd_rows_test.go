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

// The rows wait for the next hour only when it would come inside them: the
// counters are per clock hour.
func TestThePolicydRowsWaitOnlyForAnHourInsideThem(t *testing.T) {
	fn := acceptFunc(t, "pd_hour_wait")
	for _, tc := range []struct {
		name, now, margin, want string
	}{
		{"start of the hour", "1767225600", "300", "0\n"},
		{"room left", "1767226000", "300", "0\n"},
		{"exactly the margin left", "1767228900", "300", "0\n"},
		{"less than the margin left", "1767229000", "300", "205\n"},
		{"last second", "1767229199", "300", "6\n"},
		{"no margin", "1767229199", "0", "0\n"},
	} {
		if got := runAcceptFunc(t, fn, "pd_hour_wait "+tc.now+" "+tc.margin); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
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
