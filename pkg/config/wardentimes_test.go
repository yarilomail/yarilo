package config

import (
	"slices"
	"strings"
	"testing"
)

// The penalty delays load as written; the count cap is their number and the
// entry's life their sum.
func TestPenaltyDelaysGiveTheCapAndTheDecay(t *testing.T) {
	cfg, err := loadYAML(t, "auth:\n  penalty:\n    delays: [1, 3, 3, 10, 20]\n")
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Auth.Penalty
	if !slices.Equal(p.Delays, []int{1, 3, 3, 10, 20}) || p.MaxCount() != 5 || p.Decay() != 37 {
		t.Fatalf("delays %v, cap %d, decay %d; want 5 and 37", p.Delays, p.MaxCount(), p.Decay())
	}
	d := Defaults().Auth.Penalty
	if d.MaxCount() != 4 || d.Decay() != 29 {
		t.Fatalf("defaults: cap %d, decay %d; want 4 and 29", d.MaxCount(), d.Decay())
	}
}

// Each rule refuses at load, one value changed from the defaults, and names
// what it refuses: both keys for a pair.
func TestWardenTimesOutOfOrderAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"empty delays", "auth:\n  penalty:\n    delays: []\n", []string{"auth.penalty.delays is empty"}},
		{"zero delay", "auth:\n  penalty:\n    delays: [2, 0, 8]\n", []string{"auth.penalty.delays[1]", "positive"}},
		{"falling delay", "auth:\n  penalty:\n    delays: [2, 4, 3]\n", []string{"auth.penalty.delays[2]", "less than"}},
		{"sweep not below ttl", "warden_service:\n  sweep_interval: 90\n",
			[]string{"warden_service.sweep_interval", "warden_service.session_ttl"}},
		{"ttl not above sweep", "warden_service:\n  session_ttl: 15\n",
			[]string{"warden_service.sweep_interval", "warden_service.session_ttl"}},
		{"dial not below ttl", "warden_service:\n  client_dial_timeout: 90\n",
			[]string{"warden_service.client_dial_timeout", "warden_service.session_ttl"}},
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
	if _, err := loadYAML(t, "auth:\n  penalty:\n    delays: [5, 5]\nwarden_service:\n  sweep_interval: 89\n  client_dial_timeout: 89\n"); err != nil {
		t.Fatalf("values just inside the rules: %v", err)
	}
}
