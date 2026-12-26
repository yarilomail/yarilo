package backend

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	authrelay "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// The session binaries verify no credential themselves, so a backend with no
// auth service configured must refuse to come up rather than serve (#1733).
func TestBackendRefusesToStartWithoutAnAuthService(t *testing.T) {
	cfg := &config.Config{}
	cfg.Storage.MaildirRoot = t.TempDir()

	_, err := New(cfg)
	if !errors.Is(err, authrelay.ErrNoAuthService) {
		t.Fatalf("New with no auth_service_addr gave %v, want ErrNoAuthService", err)
	}
}

// A session links no dict engine, so a configured dict with no service to reach
// it is a config error at startup, not a nil dict at the first lookup (#1733).
func TestBackendRefusesAConfiguredDictWithNoService(t *testing.T) {
	cfg := &config.Config{}
	cfg.Storage.MaildirRoot = t.TempDir()
	cfg.AuthService.Addr = "127.0.0.1:1"
	cfg.Dicts = map[string]config.DictConfig{"metadata": {Driver: "redis"}}

	_, err := New(cfg)
	if !errors.Is(err, ErrNoDictService) {
		t.Fatalf("New with a dict and no dict_addr gave %v, want ErrNoDictService", err)
	}
}

// A backend that starts while auth rolls waits for it within the startup wait
// instead of exiting with the dial error (#3016).
func TestBackendWaitsForAnAuthServiceThatComesUpLate(t *testing.T) {
	auth := authtest.NewOutage(t, nil)
	refused := make(chan struct{})
	prev := slog.Default()
	slog.SetDefault(slog.New(onMessage{"auth: service not reachable yet, waiting", refused}))
	t.Cleanup(func() { slog.SetDefault(prev) })
	go func() {
		<-refused
		auth.Start(nil)
	}()

	cfg := &config.Config{}
	cfg.AuthClient = config.Defaults().AuthClient
	cfg.Storage.MaildirRoot = t.TempDir()
	cfg.AuthService.Addr = auth.Addr
	cfg.AuthService.StartupWaitSeconds = 10

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New with auth coming up late gave %v, want a backend", err)
	}
	_ = s.Close()
}

// onMessage closes hit the first time a record with msg is logged.
type onMessage struct {
	msg string
	hit chan struct{}
}

func (h onMessage) Enabled(context.Context, slog.Level) bool { return true }
func (h onMessage) Handle(_ context.Context, r slog.Record) error {
	if r.Message == h.msg {
		select {
		case <-h.hit:
		default:
			close(h.hit)
		}
	}
	return nil
}
func (h onMessage) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h onMessage) WithGroup(string) slog.Handler      { return h }
