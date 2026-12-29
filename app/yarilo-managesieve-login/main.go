// yarilo-managesieve-login is the ManageSieve (RFC 5804) login proxy.
// It accepts client connections on port 4190, speaks the pre-auth ManageSieve
// exchange (CAPABILITY, AUTHENTICATE PLAIN, STARTTLS), and proxies the
// authenticated session to yarilo-managesieve backends.
package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"

	"github.com/yarilomail/yarilo/v2/internal/login"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/internal/telemetry"
	"github.com/yarilomail/yarilo/v2/internal/warden"
	"github.com/yarilomail/yarilo/v2/pkg/build"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/logging"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
)

func main() {
	logging.Setup("managesieve-login")

	cfgPath := os.Getenv("CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/yarilo/yarilo.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		slog.Error("config load failed", "err", err, "path", cfgPath)
		os.Exit(1)
	}

	if err := config.RequireListeners(cfg, "managesieve_login"); err != nil {
		slog.Error("listener config", "err", err)
		os.Exit(1)
	}
	svcs := cfg.Services
	if !svcs.ManageSieveLogin.Active() {
		slog.Error("no ManageSieve listener configured (managesieve must be enabled)")
		os.Exit(1)
	}

	slog.Info("yarilo-managesieve-login starting",
		"version", build.Version,
		"telemetry", cfg.Telemetry.Listen,
		"backend_addr", cfg.ManageSieveLoginService.BackendAddr,
		"director_addr", cfg.ManageSieveLoginService.DirectorAddr,
	)

	// A listener that declares TLS without a certificate must not bind silently.
	if warn, err := config.CheckListenerTLS("services.managesieve_login", cfg.Services.ManageSieveLogin, cfg.General.SSL); err != nil {
		slog.Error("listener TLS check failed", "err", err)
		os.Exit(1)
	} else if warn != "" {
		slog.Warn(warn)
	}

	// Client-facing TLS for STARTTLS on port 4190.
	var extTLS *tls.Config
	if cfg.General.SSL.SSLServerCert != "" && cfg.General.SSL.SSLServerKey != "" {
		extTLS, err = config.BuildTLSConfig(cfg.General.SSL)
		if err != nil {
			slog.Error("TLS config failed", "err", err)
			os.Exit(1)
		}
		extTLS.NextProtos = []string{"managesieve"}
	}

	// Internal mTLS for backend connections.
	var intTLS *tls.Config
	if cfg.InternalTLS.Enabled {
		intTLS, err = mtls.ClientConfig(
			cfg.InternalTLS.Cert,
			cfg.InternalTLS.Key,
			cfg.InternalTLS.CA,
			cfg.InternalTLS.ServerName,
			cfg.InternalTLS.SessionCacheSize,
			cfg.InternalTLS.SessionCacheTTL,
		)
		if err != nil {
			slog.Error("internal TLS config failed", "err", err)
			os.Exit(1)
		}
	}

	haproxyNets := parseCIDRs(cfg.ManageSieveHAProxyNets())
	haproxyTimeout := time.Duration(cfg.ManageSieveLoginService.HAProxyTimeout) * time.Second
	localIP := os.Getenv("POD_IP")
	// #735: managesieve-login never wired DirectorAddr at all (BackendAddr
	// was the only option) - director mode was silently unavailable, not
	// just misdirected to localhost like the other three logins.
	if err := cfg.CheckRole("yarilo-managesieve-login"); err != nil {
		slog.Error("config validation failed", "err", err)
		os.Exit(1)
	}

	tel := startTelemetry(cfg.Telemetry)

	// Port 4190 - STARTTLS (ManageSieve does not have an implicit-TLS variant).
	addr, from := svcs.ManageSieveLogin.ListenAddr(config.PublicHost)
	ln, err := new(net.ListenConfig).Listen(context.Background(), "tcp", addr)
	if err != nil {
		slog.Error("managesieve-login: listen failed", "addr", addr, "err", err)
		os.Exit(1)
	}
	var loginServers []*login.Server
	srv := login.New(login.Options{
		Timing:                login.TimingFrom(cfg.Login),
		GreetingTimeout:       time.Duration(cfg.Login.LoginGreetingTimeout) * time.Second,
		Protocol:              login.ProtocolManageSieve,
		DirectorAddr:          cfg.ManageSieveLoginService.DirectorAddr,
		DirectorTLS:           intTLS,
		DirectorDialTimeout:   time.Duration(cfg.DirectorService.PeerDialTimeout) * time.Second,
		BackendAddr:           cfg.ManageSieveLoginService.BackendAddr,
		BackendPort:           cfg.ManageSieveLoginService.BackendPort,
		Tag:                   cfg.ManageSieveLoginService.DirectorTag,
		LocalIP:               localIP,
		BackendTLS:            intTLS,
		StarttlsTLS:           extTLS,
		AuthAddr:              cfg.AuthService.ClientAddr(),
		AuthTLS:               intTLS,
		AuthClient:            authclient.OptionsFrom(cfg.AuthClient),
		AuthMaxAttempts:       cfg.Auth.MaxAttempts,
		DisablePlainAuth:      svcs.ManageSieveLogin.PlainAuthDisabled(),
		SSLRequired:           svcs.ManageSieveLogin.SSLRequired(),
		XClientNets:           parseCIDRs(cfg.General.XClient.TrustedNets),
		SieveExtensions:       sieveCapability(cfg.Sieve),
		SieveMaxInvalidCmds:   cfg.Protocol.ManageSieve.MaxInvalidCommands,
		WardenAddr:            cfg.WardenService.ClientAddr(),
		WardenTLS:             intTLS,
		WardenFailOpen:        cfg.WardenService.FailOpen,
		WardenConns:           cfg.WardenService.Conns,
		WardenClient:          warden.PoolOptionsFrom(cfg.WardenService),
		DialRetries:           cfg.General.StartupDialRetries,
		LookupHoldMax:         cfg.Login.LookupHoldMax,
		SessionSyncInterval:   time.Duration(cfg.Login.SessionSyncInterval) * time.Second,
		TransientRetries:      cfg.Login.TransientRetries,
		TransientRetryBackoff: time.Duration(cfg.Login.TransientRetryBackoffMs) * time.Millisecond,
		TransientReloginCap:   cfg.Login.TransientReloginCap,
		ProxyTimeout:          time.Duration(cfg.Login.LoginProxyTimeout) * time.Second,
		BackendUserTimeout:    time.Duration(cfg.Login.BackendUserTimeout) * time.Second,
		SessionSurvival:       cfg.Protocol.ManageSieve.SessionSurvival.Enabled,
		BackendResumeWindow:   time.Duration(cfg.Login.BackendResumeWindow) * time.Second,
		BackendLeaveWait:      time.Duration(cfg.Login.BackendLeaveWait) * time.Second,
		ResumeHeldCommands:    cfg.Login.ResumeHeldCommands,
		ResumePace:            time.Duration(cfg.BackendRegister.ReadinessTouchInterval) * time.Second,
		SieveMaxScriptSize:    cfg.Sieve.MaxScriptSize,
		LookupHoldBackoff:     time.Duration(cfg.Login.LookupHoldBackoffMs) * time.Millisecond,
		HAProxy:               cfg.Services.ManageSieveLogin.HAProxy || cfg.ManageSieveLoginService.HAProxy,
		HAProxyTimeout:        haproxyTimeout,
		HAProxyNets:           haproxyNets,
	})
	loginServers = append(loginServers, srv)
	go func(srv *login.Server, ln net.Listener) {
		if err := srv.Serve(ln); err != nil {
			slog.Error("managesieve-login: server error", "err", err)
			os.Exit(1)
		}
	}(srv, ln)
	// Persistent director watch (#736): delivers USER-KICKED so kicks reach
	// this pod's sessions. Cancelled on shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if cfg.ManageSieveLoginService.DirectorAddr != "" {
		go srv.Watch(ctx)
	}
	slog.Info("managesieve-login: listening", "addr", ln.Addr().String(), "from", from, "tls", "starttls")

	// Every configured port is bound and serving now, so the pod can accept
	// clients. Reporting earlier would let Kubernetes route to a port that is not
	// listening yet.
	tel.SetReady(true)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	sig := <-sigCh
	slog.Info("received signal, shutting down", "signal", sig.String())
	// Leave the Service endpoints before draining, so no new client is routed
	// here while in-flight work finishes.
	tel.SetReady(false)
	sgrace := cfg.Login.SessionGracePeriod
	sctx, scancel := context.WithTimeout(context.Background(), time.Duration(sgrace)*time.Second)
	for _, srv := range loginServers {
		_ = srv.Shutdown(sctx)
	}
	scancel()
	cancel()
	slog.Info("yarilo-managesieve-login stopped")
}

func parseCIDRs(ss []string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(ss))
	for _, s := range ss {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			slog.Warn("managesieve-login: invalid CIDR", "cidr", s, "err", err)
			continue
		}
		nets = append(nets, n)
	}
	return nets
}

// startTelemetry serves /healthz, /readyz and /metrics. Lifecycle is on, so
// ready means this pod holds its ports, not merely that the process started.
func startTelemetry(cfg config.TelemetryConfig) *telemetry.Server {
	tel := telemetry.NewWithOptions(telemetry.Options{
		Addr:      telemetry.Addr(cfg.Listen),
		Lifecycle: true,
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
	return tel
}

// sieveCapability is the SIEVE capability the login advertises: what a user's
// script may use, as the backend session lists it (#2290).
func sieveCapability(c config.SieveConfig) string {
	return strings.Join(sieve.EffectiveExtensions(sieve.UserExtensions(c)), " ")
}
