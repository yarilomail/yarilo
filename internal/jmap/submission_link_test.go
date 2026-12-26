package jmap

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/submission/proxy"
	"github.com/yarilomail/yarilo/v2/internal/submission/proxy/relaytest"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Through the real relay client: a link that breaks before the end of DATA is
// "try again later"; one that breaks after it is final, since the relay may
// have taken the message and a resend could deliver it twice (#2998).
func TestEmailSubmissionLinkBreakByStage(t *testing.T) {
	small := draftHeaders + "\r\nb\r\n"
	big := draftHeaders + "\r\n" + strings.Repeat(strings.Repeat("b", 998)+"\r\n", 16<<10)
	cases := []struct {
		stage      string
		raw        string
		wantMethod string
		wantSetErr string
		wantDesc   string
		wantStage  []string
		wantStored int
	}{
		{relaytest.None, small, "", "", "", nil, 1},
		{relaytest.BeforeMail, small, "serverUnavailable", "", "451 4.4.0 Upstream send error", []string{"MAIL"}, 0},
		{relaytest.AfterRcpt, small, "serverUnavailable", "", "451 4.4.0 Upstream send error", []string{"DATA"}, 0},
		{relaytest.MidData, big, "serverUnavailable", "", "451 4.4.0 Upstream send error", []string{"DATA", "end of DATA"}, 0},
		{relaytest.AfterFinalDot, small, "", "forbiddenToSend", mayHaveSent, []string{"end of DATA"}, 0},
	}
	for _, c := range cases {
		t.Run("stage "+c.stage, func(t *testing.T) {
			r := relaytest.Start(t, c.stage)
			s, emailID, _ := submissionServer(t, c.raw, &fakeRelay{}, Submission{})
			s.opts.Submission.Sender = proxy.New(config.RelayConfig{Host: r.Host, Port: r.Port, SSL: "no", ConnectTimeout: 5, CommandTimeout: 5}, "mx.test")

			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			name, out := callAs(t, s, testUser, "EmailSubmission/set", createSubmission(identityID(testUser), emailID, ""))
			slog.SetDefault(prev)

			switch {
			case c.wantMethod != "":
				if name != "error" || out["type"] != c.wantMethod || out["description"] != c.wantDesc {
					t.Fatalf("answered %s %v, want error %s %q", name, out, c.wantMethod, c.wantDesc)
				}
			case c.wantSetErr != "":
				if e := entry(out, "notCreated", "c1"); e["type"] != c.wantSetErr || e["description"] != c.wantDesc {
					t.Fatalf("notCreated c1 = %v, want %s %q", e, c.wantSetErr, c.wantDesc)
				}
			default:
				if entry(out, "created", "c1")["id"] == nil {
					t.Fatalf("answered %s %v, want c1 created", name, out)
				}
			}
			if c.wantStage != nil {
				if got := linkStage(t, &buf); !slices.Contains(c.wantStage, got) {
					t.Errorf("Warn line stage %q, want one of %v:\n%s", got, c.wantStage, buf.String())
				}
			}
			get := subCall(t, s, "EmailSubmission/get", `{"accountId":"`+testAccount+`","ids":null}`)
			if list, _ := get["list"].([]any); len(list) != c.wantStored {
				t.Errorf("records = %v, want %d", list, c.wantStored)
			}
		})
	}
}

// linkStage is the stage of the one Warn line about the broken relay link.
func linkStage(t *testing.T, buf *bytes.Buffer) string {
	t.Helper()
	var stages []string
	sc := bufio.NewScanner(buf)
	for sc.Scan() {
		var rec map[string]any
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		if msg, _ := rec["msg"].(string); rec["level"] == "WARN" && strings.Contains(msg, "relay link broke") {
			st, _ := rec["stage"].(string)
			stages = append(stages, st)
		}
	}
	if len(stages) != 1 {
		t.Fatalf("relay link lines = %v, want one", stages)
	}
	return stages[0]
}

// Through the real relay client and a relay without SMTPUTF8: a non-ASCII
// recipient is final, forbiddenToSend with 553 5.6.7, and not a broken link. A
// recipient with CR or LF never reaches the client: invalidRecipients (#3001).
func TestEmailSubmissionRefusalsBeforeTheRelayAreFinal(t *testing.T) {
	cases := []struct {
		name, raw, extra, wantType, wantDesc string
	}{
		{"a non-ASCII recipient", "From: <u1@example.com>\r\nTo: <жук@ext.test>\r\nSubject: hello\r\n\r\nb\r\n", "",
			"forbiddenToSend", "553 5.6.7 An address is not ASCII, and the relay does not support SMTPUTF8"},
		{"LF in a recipient", draftHeaders + "\r\nb\r\n", `,"envelope":{"mailFrom":{"email":"u1@example.com"},"rcptTo":[{"email":"x\n@ext.test"}]}`,
			"invalidRecipients", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := relaytest.Start(t, relaytest.None)
			s, emailID, _ := submissionServer(t, c.raw, &fakeRelay{}, Submission{})
			s.opts.Submission.Sender = proxy.New(config.RelayConfig{Host: r.Host, Port: r.Port, SSL: "no", ConnectTimeout: 5, CommandTimeout: 5}, "mx.test")

			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			_, out := callAs(t, s, testUser, "EmailSubmission/set", createSubmission(identityID(testUser), emailID, c.extra))
			slog.SetDefault(prev)

			e := entry(out, "notCreated", "c1")
			if e["type"] != c.wantType || c.wantDesc != "" && e["description"] != c.wantDesc {
				t.Fatalf("notCreated c1 = %v, want %s %q", e, c.wantType, c.wantDesc)
			}
			if strings.Contains(buf.String(), "relay link broke") {
				t.Errorf("logged as a broken link:\n%s", buf.String())
			}
			if r.Queued() != 0 {
				t.Errorf("queued %d, want 0", r.Queued())
			}
		})
	}
}
