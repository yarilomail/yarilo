package config

import (
	"strings"
	"testing"
)

// pop3_idle_timeout has RFC 1939's floor of 600 seconds; left out, both POP3
// keys keep the values the code had before they were keys.
func TestThePOP3IdleTimeoutKeepsTheRFCsFloor(t *testing.T) {
	for _, tc := range []struct {
		name, yaml   string
		idle, bad    int
		refusedNamed string
	}{
		{"left out", "mode: single\n", 600, 20, ""},
		{"at the floor", "protocol:\n  pop3:\n    pop3_idle_timeout: 600\n    pop3_max_bad_commands: 3\n", 600, 3, ""},
		{"above it", "protocol:\n  pop3:\n    pop3_idle_timeout: 1800\n", 1800, 20, ""},
		{"below it", "protocol:\n  pop3:\n    pop3_idle_timeout: 599\n", 0, 0, "protocol.pop3.pop3_idle_timeout 599 must be at least 600"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadYAML(t, tc.yaml)
			if tc.refusedNamed != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusedNamed) {
					t.Fatalf("err %v, want it to say %q", err, tc.refusedNamed)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p := cfg.Protocol.POP3; p.IdleTimeout != tc.idle || p.MaxBadCommands != tc.bad {
				t.Errorf("loads as %d, %d; want %d, %d", p.IdleTimeout, p.MaxBadCommands, tc.idle, tc.bad)
			}
		})
	}
}
