package config

import (
	"strings"
	"testing"
)

func TestWelcomeDefaults(t *testing.T) {
	cfg, err := loadYAML(t, "mode: single\n")
	if err != nil {
		t.Fatal(err)
	}
	if w := cfg.Welcome; w.MessageFile != "" || w.LockTTL != 30 || w.LockWait != 35 {
		t.Errorf("defaults: %+v, want off, 30, 35", w)
	}
}

// The wait must stay above the lock's life, and the welcome needs a METADATA
// dict to keep whom it welcomed.
func TestWelcomeLoadRefuses(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"wait equal to ttl", "welcome:\n  welcome_lock_ttl: 30\n  welcome_lock_wait: 30\n", "welcome.welcome_lock_ttl"},
		{"wait below ttl", "welcome:\n  welcome_lock_ttl: 30\n  welcome_lock_wait: 10\n", "welcome.welcome_lock_wait"},
		{"file without a metadata dict", "welcome:\n  welcome_message_file: /etc/yarilo/welcome/%d.eml\n", "dicts.metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadYAML(t, "mode: single\n"+tc.yaml)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %s", err, tc.want)
			}
		})
	}
}

func TestWelcomeLoadAccepts(t *testing.T) {
	cfg, err := loadYAML(t, "mode: single\ndicts:\n  metadata:\n    driver: file\n    settings:\n      path: \"%h/yarilo-metadata.json\"\nwelcome:\n  welcome_message_file: /etc/yarilo/welcome/%d.eml\n  welcome_lock_ttl: 10\n  welcome_lock_wait: 11\n")
	if err != nil {
		t.Fatal(err)
	}
	if w := cfg.Welcome; w.MessageFile != "/etc/yarilo/welcome/%d.eml" || w.LockTTL != 10 || w.LockWait != 11 {
		t.Errorf("loaded %+v", w)
	}
}
