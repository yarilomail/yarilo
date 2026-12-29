package config

import (
	"strings"
	"testing"
)

// The search's poll stays below its stall time and the stall below the whole
// wait; a busy pass's first delay is not above its max. Each bound is tried on
// both sides.
func TestTheFTSWaitsStayInOrder(t *testing.T) {
	for _, tc := range []struct {
		name, fts, refused string
	}{
		{"left out", "", ""},
		{"poll just below the stall", "fts_search_poll_interval_ms: 1999\n", ""},
		{"poll at the stall", "fts_search_poll_interval_ms: 2000\n", "fts.fts_search_poll_interval_ms 2000 must stay below fts.fts_search_stall_timeout_ms 2000"},
		{"stall just below the timeout", "fts_search_stall_timeout_ms: 29999\n", ""},
		{"stall at the timeout", "fts_search_stall_timeout_ms: 30000\n", "fts.fts_search_stall_timeout_ms 30000 must stay below fts.fts_search_timeout 30 s"},
		{"delay at the max", "fts_index_busy_retry_delay_ms: 30000\n", ""},
		{"delay above the max", "fts_index_busy_retry_delay_ms: 30001\n", "fts.fts_index_busy_retry_delay_ms 30001 must not be above fts.fts_index_busy_retry_max_delay 30 s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			yaml := "mode: single\n"
			if tc.fts != "" {
				yaml = "fts:\n  " + tc.fts
			}
			cfg, err := loadYAML(t, yaml)
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("err %v, want it to say %q", err, tc.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.fts == "" {
				f := cfg.FTS
				if f.SearchPollIntervalMs != 250 || f.SearchStallTimeoutMs != 2000 || f.IndexBusyRetries != 6 ||
					f.IndexBusyRetryDelayMs != 500 || f.IndexBusyRetryMaxDelay != 30 {
					t.Errorf("left out, the keys load as %+v", f)
				}
			}
		})
	}
}
