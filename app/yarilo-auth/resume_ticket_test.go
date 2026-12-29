package main

import (
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// A key signs tickets while the IMAP, POP3 or ManageSieve switch is true, for
// the services whose switch is true; an empty or unexpanded key signs none.
func TestResumeTicketKeyFollowsTheSwitch(t *testing.T) {
	for _, tc := range []struct {
		name         string
		imap, pop3   bool
		sieve        bool
		key          string
		wantKey      string
		wantWhy      string
		wantServices string
	}{
		{"all on with a key", true, true, true, "k1", "k1", "", "imap pop3 managesieve"},
		{"imap only", true, false, false, "k1", "k1", "", "imap"},
		{"pop3 only", false, true, false, "k1", "k1", "", "pop3"},
		{"managesieve only", false, false, true, "k1", "k1", "", "managesieve"},
		{"all off with a key", false, false, false, "k1", "", ticketSurvivalOff, ""},
		{"on with no key", true, true, true, "", "", ticketKeyEmpty, "imap pop3 managesieve"},
		{"on with an unexpanded key", true, true, true, "${RESUME_TICKET_KEY}", "", ticketKeyEmpty, "imap pop3 managesieve"},
		{"off with no key", false, false, false, "", "", ticketSurvivalOff, ""},
	} {
		c := config.Defaults()
		c.Protocol.IMAP.SessionSurvival.Enabled = tc.imap
		c.Protocol.POP3.SessionSurvival.Enabled = tc.pop3
		c.Protocol.ManageSieve.SessionSurvival.Enabled = tc.sieve
		c.AuthService.ResumeTicketKey = tc.key
		key, why := resumeTicketKey(c)
		if key != tc.wantKey || why != tc.wantWhy {
			t.Errorf("%s: got %q, %q; want %q, %q", tc.name, key, why, tc.wantKey, tc.wantWhy)
		}
		if got := strings.Join(resumeServices(c), " "); got != tc.wantServices {
			t.Errorf("%s: services %q, want %q", tc.name, got, tc.wantServices)
		}
	}
}
