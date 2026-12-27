package config

import (
	"strings"
	"testing"
)

// Each resume rule refuses at load, one value changed from the defaults, and
// names every key of its rule; values just inside load.
func TestLoginResumeOutOfOrderIsRefused(t *testing.T) {
	directed := "imap_login_service:\n  director_addr: director:9090\n"
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"touch plus user timeout not below the window", "login:\n  backend_resume_window: 25\n",
			[]string{"backend_register.readiness_touch_interval", "login.backend_user_timeout", "login.backend_resume_window"}},
		{"user timeout fills the window", "login:\n  backend_user_timeout: 115\n",
			[]string{"backend_register.readiness_touch_interval", "login.backend_user_timeout", "login.backend_resume_window"}},
		{"touch interval fills the window", "backend_register:\n  readiness_touch_interval: 100\n",
			[]string{"backend_register.readiness_touch_interval", "login.backend_user_timeout", "login.backend_resume_window"}},
		{"window below backend expire plus touch, director routing", directed + "login:\n  backend_resume_window: 34\n  backend_user_timeout: 0\n",
			[]string{"login.backend_resume_window", "director_service.backend_expire", "backend_register.readiness_touch_interval"}},
		{"backend expire leaves the window no LOOKUP, director routing", directed + "director_service:\n  backend_expire: 116\n",
			[]string{"login.backend_resume_window", "director_service.backend_expire", "backend_register.readiness_touch_interval"}},
		{"state bound below its least", "protocol:\n  imap:\n    imap_resume_state_max_size: 1023\n",
			[]string{"protocol.imap.imap_resume_state_max_size"}},
		{"state bound over the preamble line", "protocol:\n  imap:\n    imap_resume_state_max_size: 783361\n",
			[]string{"protocol.imap.imap_resume_state_max_size"}},
		{"held commands zero", "login:\n  resume_held_commands: 0\n", []string{"login.resume_held_commands"}},
		{"window negative", "login:\n  backend_resume_window: -1\n", []string{"login.backend_resume_window"}},
		{"user timeout negative", "login:\n  backend_user_timeout: -1\n", []string{"login.backend_user_timeout"}},
	} {
		_, err := loadYAML(t, tc.body)
		if err == nil {
			t.Errorf("%s: loaded", tc.name)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %v, want it to name %q", tc.name, err, w)
			}
		}
	}
	for _, body := range []string{
		"",
		// Just inside: 5 + 20 < 26.
		"login:\n  backend_resume_window: 26\n",
		// The user timeout off: the window needs only the director rule.
		directed + "login:\n  backend_resume_window: 35\n  backend_user_timeout: 0\n",
		// A fixed backend is not checked against backend_expire.
		"imap_login_service:\n  backend_addr: backend:143\nlogin:\n  backend_resume_window: 26\ndirector_service:\n  backend_expire: 100\n",
		// The window off: nothing is checked against it.
		directed + "login:\n  backend_resume_window: 0\n  backend_user_timeout: 300\n",
		"protocol:\n  imap:\n    imap_resume_state_max_size: 1024\n",
		"protocol:\n  imap:\n    imap_resume_state_max_size: 783360\n",
		"login:\n  resume_held_commands: 1\n",
	} {
		if _, err := loadYAML(t, body); err != nil {
			t.Errorf("%q: %v", body, err)
		}
	}
}

// The defaults are the owner's (2026-12-26).
func TestLoginResumeDefaults(t *testing.T) {
	c := Defaults()
	if c.Login.BackendResumeWindow != 120 || c.Login.BackendUserTimeout != 20 || c.Login.ResumeHeldCommands != 32 ||
		c.Protocol.IMAP.ResumeStateMaxSize != 64<<10 {
		t.Fatalf("defaults: window %d, user timeout %d, held %d, state %d", c.Login.BackendResumeWindow,
			c.Login.BackendUserTimeout, c.Login.ResumeHeldCommands, c.Protocol.IMAP.ResumeStateMaxSize)
	}
}

// The window rules hold only while the switch is on: each body the rules
// refuse loads with login.session_survival.enabled false; the state bound
// is not a window and is still refused.
func TestLoginResumeWindowRulesFollowTheSwitch(t *testing.T) {
	directed := "imap_login_service:\n  director_addr: director:9090\n"
	off := "  session_survival:\n    enabled: false\n"
	for _, tc := range []struct {
		name, body string
		refusedOff bool
	}{
		{"touch plus user timeout not below the window", "login:\n" + off + "  backend_resume_window: 25\n", false},
		{"user timeout fills the window", "login:\n" + off + "  backend_user_timeout: 115\n", false},
		{"touch interval fills the window", "backend_register:\n  readiness_touch_interval: 100\nlogin:\n" + off, false},
		{"window below backend expire plus touch", directed + "login:\n" + off + "  backend_resume_window: 34\n  backend_user_timeout: 0\n", false},
		{"backend expire leaves no LOOKUP", directed + "director_service:\n  backend_expire: 116\nlogin:\n" + off, false},
		{"state bound below its least", "protocol:\n  imap:\n    imap_resume_state_max_size: 1023\nlogin:\n" + off, true},
	} {
		on := strings.Replace(tc.body, off, "", 1)
		if _, err := loadYAML(t, on); err == nil {
			t.Errorf("%s: loaded with the switch on", tc.name)
		}
		_, err := loadYAML(t, tc.body)
		if got := err != nil; got != tc.refusedOff {
			t.Errorf("%s: refused %v with the switch off, want %v (%v)", tc.name, got, tc.refusedOff, err)
		}
	}
}

// Both switches default to true; an explicit false in the file reaches the
// config, and each section's switch is its own.
func TestSessionSurvivalSwitchesLoad(t *testing.T) {
	for _, tc := range []struct {
		body             string
		wantLogin, wantJ bool
	}{
		{"", true, true},
		{"login:\n  session_survival:\n    enabled: false\n", false, true},
		{"jmap_login_service:\n  session_survival:\n    enabled: false\n", true, false},
	} {
		c, err := loadYAML(t, tc.body)
		if err != nil {
			t.Fatalf("%q: %v", tc.body, err)
		}
		if c.Login.SessionSurvival.Enabled != tc.wantLogin || c.JMAPLoginService.SessionSurvival.Enabled != tc.wantJ {
			t.Errorf("%q: login %v, jmap %v; want %v, %v", tc.body, c.Login.SessionSurvival.Enabled,
				c.JMAPLoginService.SessionSurvival.Enabled, tc.wantLogin, tc.wantJ)
		}
	}
}
