package jmap

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	goSmtp "github.com/emersion/go-smtp"
)

// A 4xx of the relay is one Info line with the user, the session and the
// reply; a broken link stays Warn (#2990).
func TestEmailSubmissionRelayErrorLogLines(t *testing.T) {
	tempfail := &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 4, 0}, Message: "Failed to connect"}
	cases := []struct {
		name      string
		err       error
		okFirst   int
		wantLevel string
		wantMsg   string
		wantReply string
		wantLines int
	}{
		{"4xx before any send", tempfail, 0, "INFO", "jmap: EmailSubmission relay refused for now", "451 4.4.0 Failed to connect", 1},
		{"4xx after a send", tempfail, 1, "INFO", "jmap: EmailSubmission relay refused for now", "451 4.4.0 Failed to connect", 1},
		{"a sender error before any send", fmt.Errorf("dial: i/o timeout"), 0, "WARN", "jmap: EmailSubmission sender failed", "", 2},
		{"a sender error after a send", fmt.Errorf("dial: i/o timeout"), 1, "WARN", "jmap: EmailSubmission sender failed", "", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, emailID, _ := submissionServer(t, draftHeaders+"\r\nb\r\n", &fakeRelay{err: c.err, okFirst: c.okFirst}, Submission{})
			using, _ := json.Marshal(declaredCapabilities(s.opts.Limits))
			one := fmt.Sprintf(`{"identityId":%q,"emailId":%q}`, identityID(testUser), emailID)
			body := fmt.Sprintf(`{"using":%s,"methodCalls":[["EmailSubmission/set",{"accountId":%q,"create":{"c1":%s,"c2":%s}},"0"]]}`,
				using, testAccount, one, one)

			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			postAPIRaw(t, s, body)
			slog.SetDefault(prev)

			var relay []map[string]any
			sc := bufio.NewScanner(&buf)
			for sc.Scan() {
				var rec map[string]any
				if json.Unmarshal(sc.Bytes(), &rec) != nil {
					continue
				}
				if msg, _ := rec["msg"].(string); strings.Contains(msg, "relay") || strings.Contains(msg, "sender failed") {
					relay = append(relay, rec)
				}
			}
			if len(relay) != c.wantLines {
				t.Fatalf("relay lines = %v, want %d", relay, c.wantLines)
			}
			first := relay[0]
			if first["level"] != c.wantLevel || first["msg"] != c.wantMsg || first["user"] != testUser {
				t.Errorf("line = %v, want %s %q for %s", first, c.wantLevel, c.wantMsg, testUser)
			}
			if _, ok := first["session"]; !ok {
				t.Errorf("line = %v, want a session", first)
			}
			if got, _ := first["reply"].(string); got != c.wantReply {
				t.Errorf("reply = %q, want %q", got, c.wantReply)
			}
			for _, rec := range relay[1:] {
				if rec["level"] != "WARN" {
					t.Errorf("extra line = %v, want only the broken link's Warn lines", rec)
				}
			}
		})
	}
}
