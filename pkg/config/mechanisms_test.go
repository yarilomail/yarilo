package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each refusal of auth.mechanisms on an input only that rule refuses, and the
// lists it accepts (#2830).
func TestMechanismsAreCheckedAtLoad(t *testing.T) {
	sqlChain := []PassdbEntry{{Driver: "mysql"}}
	for _, tc := range []struct {
		name     string
		mechs    []string
		passdb   []PassdbEntry
		oauth    bool
		password bool
		want     string // "" accepts
	}{
		{"unset", nil, nil, false, false, ""},
		{"PLAIN alone", []string{"PLAIN"}, nil, false, false, ""},
		{"SCRAM only, over SQL", []string{"SCRAM-SHA-256"}, sqlChain, false, false, ""},
		{"no SCRAM-SHA-1", []string{"PLAIN", "LOGIN", "SCRAM-SHA-256"}, sqlChain, false, false, ""},
		{"lower case", []string{"plain"}, nil, false, false, ""},
		{"an empty list", []string{}, nil, false, false, "an empty list"},
		{"an unknown name", []string{"PLAIN", "CRAM-MD5"}, nil, false, false, `"CRAM-MD5" is not a mechanism`},
		{"a -PLUS variant", []string{"SCRAM-SHA-256-PLUS"}, sqlChain, false, false, "follows its base mechanism"},
		{"SCRAM with no driver for it", []string{"SCRAM-SHA-256"}, nil, false, false, "no passdb driver can return SCRAM"},
		{"OAuth without auth.oauth2", []string{"OAUTHBEARER"}, nil, false, false, "without auth.oauth2"},
		{"OAuth with auth.oauth2", []string{"OAUTHBEARER", "XOAUTH2"}, nil, true, false, ""},
		{"SCRAM under password mode", []string{"PLAIN", "SCRAM-SHA-256"}, sqlChain, false, true, "user_key: password"},
		{"OAuth under password mode", []string{"PLAIN", "XOAUTH2"}, nil, true, true, "user_key: password"},
		{"PLAIN under password mode", []string{"PLAIN", "LOGIN"}, nil, false, true, ""},
	} {
		cfg := &Config{}
		cfg.Auth.Mechanisms = tc.mechs
		cfg.Auth.Passdb = tc.passdb
		if tc.oauth {
			cfg.Auth.OAuth2 = []OAuth2Entry{{}}
		}
		if tc.password {
			cfg.Storage.MailCrypt = MailCryptConfig{Keys: "folder", UserKey: "password"}
		}
		err := checkMechanisms(cfg)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want a refusal saying %q", tc.name, err, tc.want)
		}
	}
}

// login_greeting_timeout: 10 s by default, refused at 0 or below (#2830).
func TestLoginGreetingTimeoutIsLoaded(t *testing.T) {
	if got := Defaults().Login.LoginGreetingTimeout; got != 10 {
		t.Fatalf("default %d, want 10", got)
	}
	for v, want := range map[string]string{"0": "must be positive", "-1": "must be positive", "5": ""} {
		p := filepath.Join(t.TempDir(), "y.yaml")
		if err := os.WriteFile(p, []byte("login:\n  login_greeting_timeout: "+v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(p)
		switch {
		case want == "" && (err != nil || cfg.Login.LoginGreetingTimeout != 5):
			t.Errorf("%s: %v", v, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: %v, want a refusal", v, err)
		}
	}
}
