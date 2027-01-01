package config

import (
	"strings"
	"testing"
)

// The lock keys of #3095, #3100, #3114 and #3117 load their defaults when left out, and a 0
// or a negative value is refused at load, naming the key.
func TestTheLockWaitKeysArePositive(t *testing.T) {
	keys := []struct{ section, key string }{
		{"fts", "fts_index_db_lock_attempts"},
		{"fts", "fts_index_db_lock_retry_delay_ms"},
		{"locks_client", "locks_client_default_wait"},
		{"locks_client", "locks_client_busy_backoff_max_ms"},
		{"locks_client", "locks_client_busy_backoff_min_ms"},
		{"locks_service", "locks_service_wait_backstop_ms"},
		{"locks_service", "locks_service_wake_ping_ms"},
		{"locks_service", "locks_service_wake_retry_ms"},
	}
	cfg, err := loadYAML(t, "mode: single\n")
	if err != nil {
		t.Fatal(err)
	}
	if f, l := cfg.FTS, cfg.LocksClient; f.IndexDBLockAttempts != 3 || f.IndexDBLockRetryDelayMs != 200 || l.DefaultWait != 30 || l.BusyBackoffMaxMs != 100 || l.BusyBackoffMinMs != 1 {
		t.Errorf("left out, the keys load as %d %d %d %d %d, want 3 200 30 100 1",
			f.IndexDBLockAttempts, f.IndexDBLockRetryDelayMs, l.DefaultWait, l.BusyBackoffMaxMs, l.BusyBackoffMinMs)
	}
	if s := cfg.LocksService; s.WaitBackstopMs != 1000 || s.WakePingMs != 15000 || s.WakeRetryMs != 100 {
		t.Errorf("left out, the locks_service keys load as %d %d %d, want 1000 15000 100", s.WaitBackstopMs, s.WakePingMs, s.WakeRetryMs)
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

// The first busy pause may equal the longest one but not exceed it (#3100).
func TestTheBusyBackoffMinIsNotAboveItsMax(t *testing.T) {
	rows := []struct {
		min, max string
		refused  bool
	}{
		{"100", "100", false},
		{"101", "100", true},
		{"1", "2", false},
	}
	for _, r := range rows {
		t.Run(r.min+"/"+r.max, func(t *testing.T) {
			_, err := loadYAML(t, "locks_client:\n  locks_client_busy_backoff_min_ms: "+r.min+"\n  locks_client_busy_backoff_max_ms: "+r.max+"\n")
			if refused := err != nil; refused != r.refused ||
				(refused && !strings.Contains(err.Error(), "locks_client.locks_client_busy_backoff_min_ms")) {
				t.Errorf("min %s max %s: err %v, want refused %v naming the min key", r.min, r.max, err, r.refused)
			}
		})
	}
}

// The first reconnect pause of the sidecar may equal its longest but not
// exceed it (#3125).
func TestTheReconnectBackoffMinIsNotAboveItsMax(t *testing.T) {
	rows := []struct {
		min, max string
		refused  bool
	}{
		{"5000", "5000", false},
		{"5001", "5000", true},
		{"1", "2", false},
	}
	for _, r := range rows {
		t.Run(r.min+"/"+r.max, func(t *testing.T) {
			_, err := loadYAML(t, "backend_register:\n  reconnect_backoff_min_ms: "+r.min+"\n  reconnect_backoff_max_ms: "+r.max+"\n")
			if refused := err != nil; refused != r.refused ||
				(refused && !strings.Contains(err.Error(), "backend_register.reconnect_backoff_min_ms")) {
				t.Errorf("min %s max %s: err %v, want refused %v naming the min key", r.min, r.max, err, r.refused)
			}
		})
	}
}
