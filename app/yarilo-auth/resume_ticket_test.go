package main

import (
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// A key signs tickets while the IMAP or the ManageSieve switch is true, for the
// services whose switch is true; an empty or unexpanded key signs none.
func TestResumeTicketKeyFollowsTheSwitch(t *testing.T) {
	for _, tc := range []struct {
		name         string
		imap, sieve  bool
		key          string
		wantKey      string
		wantWhy      string
		wantServices string
	}{
		{"both on with a key", true, true, "k1", "k1", "", "imap managesieve"},
		{"imap only", true, false, "k1", "k1", "", "imap"},
		{"managesieve only", false, true, "k1", "k1", "", "managesieve"},
		{"both off with a key", false, false, "k1", "", ticketSurvivalOff, ""},
		{"on with no key", true, true, "", "", ticketKeyEmpty, "imap managesieve"},
		{"on with an unexpanded key", true, true, "${RESUME_TICKET_KEY}", "", ticketKeyEmpty, "imap managesieve"},
		{"off with no key", false, false, "", "", ticketSurvivalOff, ""},
	} {
		c := config.Defaults()
		c.Protocol.IMAP.SessionSurvival.Enabled = tc.imap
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
