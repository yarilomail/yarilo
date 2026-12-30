package config

import (
	"strings"
	"testing"
)

// The four lock keys of #3095 load their defaults when left out, and a 0 or a
// negative value is refused at load, naming the key.
func TestTheLockWaitKeysArePositive(t *testing.T) {
	keys := []struct{ section, key string }{
		{"fts", "fts_index_db_lock_attempts"},
		{"fts", "fts_index_db_lock_retry_delay_ms"},
		{"locks_client", "locks_client_default_wait"},
		{"locks_client", "locks_client_busy_backoff_max_ms"},
	}
	cfg, err := loadYAML(t, "mode: single\n")
	if err != nil {
		t.Fatal(err)
	}
	if f, l := cfg.FTS, cfg.LocksClient; f.IndexDBLockAttempts != 3 || f.IndexDBLockRetryDelayMs != 200 || l.DefaultWait != 30 || l.BusyBackoffMaxMs != 100 {
		t.Errorf("left out, the keys load as %d %d %d %d, want 3 200 30 100",
			f.IndexDBLockAttempts, f.IndexDBLockRetryDelayMs, l.DefaultWait, l.BusyBackoffMaxMs)
	}
	for _, k := range keys {
		for _, v := range []string{"0", "-1"} {
			t.Run(k.key+"="+v, func(t *testing.T) {
				_, err := loadYAML(t, k.section+":\n  "+k.key+": "+v+"\n")
				if err == nil || !strings.Contains(err.Error(), k.section+"."+k.key) {
					t.Errorf("err %v, want a refusal naming %s.%s", err, k.section, k.key)
				}
			})
		}
	}
}
