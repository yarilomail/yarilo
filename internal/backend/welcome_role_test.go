package backend

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/file"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
)

// The welcome text is read where a login or a delivery opens a mailbox, and
// nowhere else: a ManageSieve process, which the chart gives no text, starts
// with welcome_message_file pointing at nothing, and an IMAP, POP3 or LMTP
// process with the same path refuses to start.
func TestOnlyAMailSessionReadsTheWelcomeText(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "welcome", "%d.eml")
	for _, tc := range []struct {
		role    string
		set     func(*config.Config)
		refused bool
	}{
		{"managesieve", func(c *config.Config) { c.Services.ManageSieve = &config.ServiceConfig{Enabled: true} }, false},
		{"imap", func(c *config.Config) { c.Services.IMAP = &config.ServiceConfig{Enabled: true} }, true},
		{"pop3", func(c *config.Config) { c.Services.POP3 = &config.ServiceConfig{Enabled: true} }, true},
		{"lmtp", func(c *config.Config) { c.Services.LMTP = &config.ServiceConfig{Enabled: true} }, true},
	} {
		t.Run(tc.role, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.AuthClient = config.Defaults().AuthClient
			cfg.LocksClient = config.Defaults().LocksClient
			cfg.LocksClient.Mode, cfg.LocksClient.Socket = "embedded", lockstest.ServerSocket(t)
			cfg.Storage.MaildirRoot = t.TempDir()
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			go protocol.NewServer(nil).Serve(ctx, ln)  //nolint:errcheck
			t.Cleanup(func() { cancel(); ln.Close() }) //nolint:errcheck
			cfg.AuthService.Addr = ln.Addr().String()
			cfg.Dicts = map[string]config.DictConfig{
				"metadata": {Driver: "file", Settings: map[string]any{"path": "%h/yarilo-metadata.json"}},
			}
			cfg.DictService.DictAddr = "127.0.0.1:1" // a file dict opens here, never dialled
			cfg.Welcome = config.WelcomeConfig{MessageFile: missing, LockTTL: 30, LockWait: 35}
			tc.set(cfg)

			s, err := New(cfg)
			if s != nil {
				t.Cleanup(func() { _ = s.Close() })
			}
			switch {
			case tc.refused && (err == nil || !strings.Contains(err.Error(), "welcome")):
				t.Fatalf("%s started past a welcome text that is not there: %v", tc.role, err)
			case !tc.refused && err != nil:
				t.Fatalf("%s refused to start over the welcome text it never sends: %v", tc.role, err)
			}
		})
	}
}
