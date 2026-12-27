// yarilo-submission is the SMTP submission proxy: it authenticates the client
// on 587/465 and relays to the upstream MTA, opening no mailbox.
package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	authrelay "github.com/yarilomail/yarilo/v2/internal/auth/client"

	"github.com/yarilomail/yarilo/v2/internal/readyfile"
	"github.com/yarilomail/yarilo/v2/internal/stopaccept"
	submsvr "github.com/yarilomail/yarilo/v2/internal/submission"
	submproxy "github.com/yarilomail/yarilo/v2/internal/submission/proxy"
	"github.com/yarilomail/yarilo/v2/internal/telemetry"
	"github.com/yarilomail/yarilo/v2/pkg/build"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/logging"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
)

// version is set via pkg/build; kept for vet compatibility

func main() {
	logging.Setup("submission")

	cfgPath := os.Getenv("CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/yarilo/yarilo.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		slog.Error("config load failed", "err", err, "path", cfgPath)
		os.Exit(1)
	}

	slog.Info("yarilo-submission starting",
		"version", build.Version,
		"telemetry", telemetry.Addr(cfg.Telemetry.Listen), // resolved (honours TELEMETRY_LISTEN)
	)

	// One listener per session binary; the login proxy holds the client
	// certificate this process must not read (#1863).
	if err := config.KeepOnlySessionListener(cfg, config.RoleSubmission); err != nil {
		slog.Error("listener config", "err", err)
		os.Exit(1)
	}
	svc := cfg.Services.Submission
	if !svc.Active() {
		slog.Error("services.submission is not enabled")
		os.Exit(1)
	}

	// ---- relay proxy ----
	var relay *submproxy.Submission
	if cfg.Protocol.Submission.Relay.Host != "" {
		relay = submproxy.New(cfg.Protocol.Submission.Relay, cfg.SubmissionHostname())
	}

	haproxyNets := parseCIDRs(cfg.General.HAProxy.HAProxyTrustedNetworks)
	haproxyTimeout := time.Duration(cfg.General.HAProxy.Timeout) * time.Second

	authAddr := cfg.AuthService.ClientAddr()
	authTLS, err := authClientTLS(cfg)
	if err != nil {
		slog.Error("auth_service mtls config failed", "err", err)
		os.Exit(1)
	}
	authRelay, err := dialAuthService(authAddr, authTLS, authrelay.OptionsFrom(cfg.AuthClient))
	if err != nil {
		slog.Error("submission: cannot start", "addr", authAddr, "err", err)
		os.Exit(1)
	}

	srv, err := newServer(cfg, submsvr.Options{
		HAProxy:          svc.HAProxy,
		HAProxyTimeout:   haproxyTimeout,
		HAProxyNets:      haproxyNets,
		AuthAddr:         authAddr,
		AuthRelay:        authRelay,
		Mechanisms:       cfg.Auth.Mechanisms,
		AuthTLS:          authTLS,
		AuthClient:       authrelay.OptionsFrom(cfg.AuthClient),
		DisablePlainAuth: svc.PlainAuthDisabled(),
		Config:           cfg.Protocol.Submission,
		Proxy:            relay,
		FailureDelay:     time.Duration(cfg.Auth.FailureDelaySeconds) * time.Second,
		OAuth2Enabled:    len(cfg.Auth.OAuth2) > 0,
	})
	if err != nil {
		slog.Error("submission: internal_tls server config failed", "err", err)
		os.Exit(1)
	}

	runTelemetry(cfg.Telemetry)

	// The sidecar gates the pod's director heartbeat on this file (#788); a
	// relay proxy is ready once its listeners are bound.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var ready atomic.Bool
	reg := cfg.BackendRegister
	go readyfile.Touch(ctx, reg.ReadinessDir, "submission",
		time.Duration(reg.ReadinessTouchInterval)*time.Second, ready.Load)

	addr, from := svc.ListenAddr(config.BackendHost)
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
	if err != nil {
		slog.Error("submission: listen failed", "addr", addr, "err", err)
		os.Exit(1)
	}
	stopaccept.Serve(ctx, "submission:", ln, func(l net.Listener) error { return srv.Serve(l, nil) })
	slog.Info("submission: listening", "addr", ln.Addr().String(), "from", from)

	ready.Store(true) // listeners bound → the readiness toucher may start signalling

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	sig := <-sigCh
	slog.Info("received signal, shutting down", "signal", sig.String())
	cancel() // stop touching the readiness file so the sidecar drops this pod
	slog.Info("yarilo-submission stopped")
}

// dialAuthService is the one path a direct client on 587 authenticates through:
// without an address there is nothing to fall back to, so this refuses (#1733).
func dialAuthService(addr string, tlsCfg *tls.Config, opts authrelay.Options) (*authrelay.Client, error) {
	if addr == "" {
		return nil, authrelay.ErrNoAuthService
	}
	return authrelay.Dial(addr, tlsCfg, opts)
}

// newServer adds the internal mTLS the login pod dials this backend with; the
// session binaries get theirs from backend.New, which submission does not use.
func newServer(cfg *config.Config, opts submsvr.Options) (*submsvr.Server, error) {
	if cfg.InternalTLS.Enabled {
		t, err := mtls.ServerConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, mtls.ListenerSubmitBackend)
		if err != nil {
			return nil, err
		}
		opts.PreambleTLS = t
	} else {
		mtls.WarnRolesUnchecked(mtls.ListenerSubmitBackend)
	}
	opts.PreambleReadTimeout = time.Duration(cfg.Login.PreambleReadTimeout) * time.Second
	return submsvr.New(opts), nil
}

// authClientTLS builds the mTLS config for the auth service, if configured.
func authClientTLS(cfg *config.Config) (*tls.Config, error) {
	if !cfg.InternalTLS.Enabled {
		return nil, nil
	}
	return mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA,
		cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
}

func parseCIDRs(ss []string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(ss))
	for _, s := range ss {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			slog.Warn("submission: invalid CIDR", "cidr", s, "err", err)
			continue
		}
		nets = append(nets, n)
	}
	return nets
}

func runTelemetry(cfg config.TelemetryConfig) {
	// No Checks yet: /readyz answered an unconditional 200 before this was
	// shared, and giving it a real condition is a behaviour change.
	tel := telemetry.NewWithOptions(telemetry.Options{
		Addr: telemetry.Addr(cfg.Listen),
		Pprof: telemetry.PprofOptions{
			Enabled:       cfg.PprofEnabled,
			BlockRate:     cfg.PprofBlockProfileRate,
			MutexFraction: cfg.PprofMutexProfileFraction,
		},
	})
	if err := tel.Start(context.Background()); err != nil {
		slog.Error("telemetry: listen failed", "err", err)
		os.Exit(1)
	}
}
