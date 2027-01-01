package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/ftsservice"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// The two database lock keys, the reconcile wait and the write idle time reach
// the service options as written (#3095, #3120, #3133).
func TestTheDBLockKeysReachTheService(t *testing.T) {
	path := filepath.Join(t.TempDir(), "yarilo.yaml")
	yaml := "fts:\n  fts_index_db_lock_attempts: 5\n  fts_index_db_lock_retry_delay_ms: 70\n  fts_index_reconcile_after_ms: 1234\n  fts_index_write_idle_ms: 2345\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	o := dbLockOptions(ftsservice.Options{Workers: 4}, &cfg.FTS)
	for _, c := range []struct {
		name      string
		got, want any
	}{
		{"DBLockAttempts", o.DBLockAttempts, 5},
		{"DBLockRetryDelay", o.DBLockRetryDelay, 70 * time.Millisecond},
		{"ReconcileAfter", o.ReconcileAfter, 1234 * time.Millisecond},
		{"WriteIdle", o.WriteIdle, 2345 * time.Millisecond},
		{"Workers, set by the caller", o.Workers, 4},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}
