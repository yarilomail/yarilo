package config

import (
	"strings"
	"testing"
	"time"
)

// The startup deadline of the lock client is the startup wait plus one dial,
// both from config (#3018).
func TestLocksClientStartupDeadline(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wait, dial int
		want       time.Duration
	}{
		{"defaults", 30, 10, 40 * time.Second},
		{"no wait", 0, 5, 5 * time.Second},
		{"long dial", 30, 25, 55 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := LocksClientConfig{StartupWaitSeconds: tc.wait, DialTimeoutSeconds: tc.dial}
			if got := c.StartupDeadline(); got != tc.want {
				t.Errorf("StartupDeadline() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A lock client built in code, not loaded, still refuses a dial timeout that
// would end its startup context at once.
func TestLocksClientCheckRefusesADialTimeoutThatIsNotPositive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lc      LocksClientConfig
		refused bool
	}{
		{"embedded, zero", LocksClientConfig{Mode: "embedded", Socket: "/s"}, true},
		{"remote, negative", LocksClientConfig{Mode: "remote", Endpoints: []string{"l:9104"}, DialTimeoutSeconds: -1}, true},
		{"embedded, positive", LocksClientConfig{Mode: "embedded", Socket: "/s", DialTimeoutSeconds: 10}, false},
		{"off, zero", LocksClientConfig{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.lc.Check(false)
			if tc.refused != (err != nil && strings.Contains(err.Error(), "locks_client_dial_timeout")) {
				t.Errorf("Check() = %v, refused naming the key: want %v", err, tc.refused)
			}
		})
	}
}
