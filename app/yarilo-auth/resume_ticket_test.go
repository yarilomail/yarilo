package main

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// A key signs tickets only while protocol.imap.session_survival.enabled is true; an
// empty or unexpanded key signs none either way.
func TestResumeTicketKeyFollowsTheSwitch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		on      bool
		key     string
		wantKey string
		wantWhy string
	}{
		{"on with a key", true, "k1", "k1", ""},
		{"off with a key", false, "k1", "", ticketSurvivalOff},
		{"on with no key", true, "", "", ticketKeyEmpty},
		{"on with an unexpanded key", true, "${RESUME_TICKET_KEY}", "", ticketKeyEmpty},
		{"off with no key", false, "", "", ticketSurvivalOff},
	} {
		c := config.Defaults()
		c.Protocol.IMAP.SessionSurvival.Enabled = tc.on
		c.AuthService.ResumeTicketKey = tc.key
		key, why := resumeTicketKey(c)
		if key != tc.wantKey || why != tc.wantWhy {
			t.Errorf("%s: got %q, %q; want %q, %q", tc.name, key, why, tc.wantKey, tc.wantWhy)
		}
	}
}
