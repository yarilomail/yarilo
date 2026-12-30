package backend

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// fts_search_poll_interval_ms and fts_search_stall_timeout_ms reach both
// search waits the backend builds: IMAP sessions and the shared search (#3064).
func TestTheSearchWaitsTakeThePollAndTheStall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "yarilo.yaml")
	yaml := "fts:\n  fts_search_poll_interval_ms: 40\n  fts_search_stall_timeout_ms: 900\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	imap := imapFTSOptions(cfg, nil, nil)
	shared := SearchOptions(cfg, nil, nil, "backend-api")
	if shared.Protocol != "backend-api" {
		t.Errorf("shared search protocol %q, want backend-api", shared.Protocol)
	}
	for _, c := range []struct {
		name        string
		poll, stall time.Duration
	}{
		{"IMAP sessions", imap.PollInterval, imap.StallTimeout},
		{"shared search", shared.PollInterval, shared.StallTimeout},
	} {
		if c.poll != 40*time.Millisecond || c.stall != 900*time.Millisecond {
			t.Errorf("%s: poll %v, stall %v, want 40ms and 900ms", c.name, c.poll, c.stall)
		}
	}
}
