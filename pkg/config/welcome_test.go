package config

import (
	"strings"
	"testing"
)

// The welcome is off with no file; set, it needs the metadata dict and a path
// whose %d names one file.
func TestValidateWelcome(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		metadata   bool
		want       string
	}{
		{"off", "", false, ""},
		{"set with metadata", "/etc/yarilo/welcome/%d.eml", true, ""},
		{"one file", "/etc/yarilo/welcome.eml", true, ""},
		{"no metadata", "/etc/yarilo/welcome/%d.eml", false, "needs dicts.metadata"},
		{"two %d", "/etc/%d/%d.eml", true, "%d may appear once"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Defaults()
			cfg.Welcome.MessageFile = tc.file
			if tc.metadata {
				cfg.Dicts = map[string]DictConfig{"metadata": {Driver: "memory"}}
			} else {
				cfg.Dicts = nil
			}
			err := validateWelcome(cfg)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err %v, want %q", err, tc.want)
			}
		})
	}
}
