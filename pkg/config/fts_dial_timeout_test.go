package config

import (
	"testing"
	"time"
)

// The FTS pool dials within fts_dial_timeout (#3020).
func TestFTSDialTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		secs int
		want time.Duration
	}{
		{"default", Defaults().FTS.DialTimeoutSeconds, 10 * time.Second},
		{"short", 2, 2 * time.Second},
		{"long", 45, 45 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (FTSConfig{DialTimeoutSeconds: tc.secs}).DialTimeout(); got != tc.want {
				t.Errorf("DialTimeout() = %v, want %v", got, tc.want)
			}
		})
	}
}
