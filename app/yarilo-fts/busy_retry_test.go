package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/ftsservice"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// The three busy-retry keys reach the service options as written (#3064).
func TestTheBusyRetryKeysReachTheService(t *testing.T) {
	path := filepath.Join(t.TempDir(), "yarilo.yaml")
	yaml := "fts:\n  fts_index_busy_retries: 3\n  fts_index_busy_retry_delay_ms: 250\n  fts_index_busy_retry_max_delay: 7\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	o := busyRetryOptions(ftsservice.Options{Workers: 4}, &cfg.FTS)
	for _, c := range []struct {
		name      string
		got, want any
	}{
		{"BusyRetries", o.BusyRetries, 3},
		{"BusyRetryDelay", o.BusyRetryDelay, 250 * time.Millisecond},
		{"BusyRetryMaxDelay", o.BusyRetryMaxDelay, 7 * time.Second},
		{"Workers, set by the caller", o.Workers, 4},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}
