package sieve

import (
	"bufio"
	"bytes"
	"net/textproto"
	"testing"

	"github.com/foxcpp/go-sieve/interp"
)

// Mail Sieve writes itself carries the reference's marks: X-Sieve on every
// such message, Auto-Submitted naming what wrote it, Precedence: bulk on a
// reply and a notification. X-Auto-Response-Suppress: All stays on all three,
// on a notification and a report beyond the reference. A redirect is the author's mail and carries
// X-Sieve and X-Sieve-Redirected-From only.
func TestGeneratedMailCarriesTheReferenceMarks(t *testing.T) {
	orig := textproto.MIMEHeader{"Message-Id": {"<1@ex.com>"}}
	report := buildReportMessage("u@ex.com", "abuse@x.com", "yarilo", "s@ex.com", "u@ex.com",
		interp.ActionReport{FeedbackType: "abuse", Message: "spam", Target: "abuse@x.com"}, []byte("Subject: x\r\n\r\nb\r\n"))
	for _, tc := range []struct {
		name string
		msg  []byte
		want map[string]string
	}{
		{"vacation", buildVacationReply("u@ex.com", "s@ex.com", "away", "gone", false, orig), map[string]string{
			"X-Sieve": "yarilo", "Auto-Submitted": "auto-replied (vacation)", "Precedence": "bulk", "X-Auto-Response-Suppress": "All",
		}},
		{"notify", buildNotifyMessage("u@ex.com", "n@ex.com", "new mail", "body", "u@ex.com"), map[string]string{
			"X-Sieve": "yarilo", "Auto-Submitted": `auto-notified; owner-email="u@ex.com"`, "Precedence": "bulk", "X-Auto-Response-Suppress": "All",
		}},
		{"report", report, map[string]string{
			"X-Sieve": "yarilo", "Auto-Submitted": "auto-generated (report)", "Precedence": "", "X-Auto-Response-Suppress": "All",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(tc.msg))).ReadMIMEHeader()
			if err != nil {
				t.Fatal(err)
			}
			for name, want := range tc.want {
				vals := h.Values(name)
				switch {
				case want == "" && len(vals) != 0:
					t.Errorf("%s: %q, the reference sends none", name, vals)
				case want != "" && (len(vals) != 1 || vals[0] != want):
					t.Errorf("%s: %q, want [%q]", name, vals, want)
				}
			}
		})
	}
}
