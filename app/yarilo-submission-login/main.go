// yarilo-submission-login is the SMTP submission login proxy for the yarilo mail server.
// It accepts client connections on port 587 (STARTTLS) and port 465 (implicit TLS),
// handles the SMTP AUTH exchange, queries yarilo-director for the backend pod, and
// proxies the authenticated SMTP session (MAIL FROM / RCPT TO / DATA).
// TLS is terminated here; yarilo-submission backends receive plain TCP.
package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"

	"github.com/yarilomail/yarilo/v2/internal/login"
	"github.com/yarilomail/yarilo/v2/internal/telemetry"
	"github.com/yarilomail/yarilo/v2/internal/warden"
	"github.com/yarilomail/yarilo/v2/pkg/build"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/logging"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
)

// version is set via pkg/build; kept for vet compatibility

func main() {
	logging.Setup("submission-login")

	cfgPath := os.Getenv("CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/yarilo/yarilo.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		slog.Error("config load failed", "err", err, "path", cfgPath)
		os.Exit(1)
	}

	if err := config.RequireListeners(cfg, "submission_login", "submissions_login"); err != nil {
		slog.Error("listener config", "err", err)
		os.Exit(1)
	}
	svcs := cfg.Services
	if !svcs.SubmissionLogin.Active() && !svcs.SubmissionsLogin.Active() {
		slog.Error("no submission listener configured (submission or submissions must be enabled)")
		os.Exit(1)
	}

	slog.Info("yarilo-submission-login starting",
		"version", build.Version,
		"telemetry", cfg.Telemetry.Listen,
		"backend_addr", cfg.SubmissionLoginSvc.BackendAddr,
		"director_addr", cfg.SubmissionLoginSvc.DirectorAddr,
	)

	// A listener that declares TLS without a certificate must not bind silently.
	if warn, err := config.CheckListenerTLS("services.submissions_login", svcs.SubmissionsLogin, cfg.General.SSL); err != nil {
		slog.Error("listener TLS check failed", "err", err)
		os.Exit(1)
	} else if warn != "" {
		slog.Warn(warn)
	}
	if warn, err := config.CheckListenerTLS("services.submission_login", svcs.SubmissionLogin, cfg.General.SSL); err != nil {
		slog.Error("listener TLS check failed", "err", err)
		os.Exit(1)
	} else if warn != "" {
		slog.Warn(warn)
	}

	// External TLS (client-facing cert) for Submissions / STARTTLS.
	var extTLS *tls.Config
	if cfg.General.SSL.SSLServerCert != "" && cfg.General.SSL.SSLServerKey != "" {
		extTLS, err = config.BuildTLSConfig(cfg.General.SSL)
		if err != nil {
			slog.Error("TLS config failed", "err", err)
			os.Exit(1)
		}
		extTLS.NextProtos = []string{"smtp"}
	}

	// Internal mTLS for director + backend connections.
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

	haproxyNets := parseCIDRs(cfg.General.HAProxy.HAProxyTrustedNetworks)
	xclientNets := parseCIDRs(cfg.General.XClient.TrustedNets)
	haproxyTimeout := time.Duration(cfg.General.HAProxy.Timeout) * time.Second
	localIP := os.Getenv("POD_IP")
	// See yarilo-imap-login/main.go for why this must be the component's
	// own director_addr, not cfg.DirectorService.Listen (#735).
	if err := cfg.CheckRole("yarilo-submission-login"); err != nil {
		slog.Error("config validation failed", "err", err)
		os.Exit(1)
	}
	dirAddr := cfg.SubmissionLoginSvc.DirectorAddr

	// ctx drives the per-listener director watch (#736) so USER-KICKED pushes
	// reach this pod's sessions. Cancelled on shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var loginServers []*login.Server

	tel := startTelemetry(cfg.Telemetry)

	// Port 465 - implicit TLS (Submissions).
	if svcs.SubmissionsLogin.Active() {
		addr, from := svcs.SubmissionsLogin.ListenAddr(config.PublicHost)
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
		if err != nil {
			slog.Error("submissions-login: listen failed", "addr", addr, "err", err)
			os.Exit(1)
		}
		srv := login.New(login.Options{
			Timing:                login.TimingFrom(cfg.Login),
			GreetingTimeout:       time.Duration(cfg.Login.LoginGreetingTimeout) * time.Second,
			Protocol:              login.ProtocolSubmissions,
			DirectorAddr:          dirAddr,
			BackendAddr:           cfg.SubmissionLoginSvc.BackendAddr,
			BackendPort:           cfg.SubmissionLoginSvc.BackendPort,
			Tag:                   cfg.SubmissionLoginSvc.DirectorTag,
			DirectorTLS:           intTLS,
			DirectorDialTimeout:   time.Duration(cfg.DirectorService.PeerDialTimeout) * time.Second,
			LocalIP:               localIP,
			BackendTLS:            intTLS,
			ExtTLS:                extTLS,
			AuthAddr:              cfg.AuthService.ClientAddr(),
			AuthTLS:               intTLS,
			AuthClient:            authclient.OptionsFrom(cfg.AuthClient),
			AuthMaxAttempts:       cfg.Auth.MaxAttempts,
			DisablePlainAuth:      svcs.SubmissionsLogin.PlainAuthDisabled(),
			SSLRequired:           svcs.SubmissionsLogin.SSLRequired(),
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
			LookupHoldBackoff:     time.Duration(cfg.Login.LookupHoldBackoffMs) * time.Millisecond,
			HAProxy:               svcs.SubmissionsLogin.HAProxy,
			HAProxyTimeout:        haproxyTimeout,
			HAProxyNets:           haproxyNets,
			XClient:               svcs.SubmissionsLogin.XClient,
			XClientNets:           xclientNets,

			SubmissionMaxMessageBytes: cfg.Protocol.Submission.MaxMsgSize,
			SubmissionMaxRecipients:   cfg.Protocol.Submission.MaxRecipients,
		})
		loginServers = append(loginServers, srv)
		go func(srv *login.Server, ln net.Listener) {
			if err := srv.Serve(ln); err != nil {
				slog.Error("submissions-login: server error", "err", err)
				os.Exit(1)
			}
		}(srv, ln)
		if dirAddr != "" {
			go srv.Watch(ctx)
		}
		slog.Info("submission-login: listening", "addr", ln.Addr().String(), "from", from, "tls", "implicit")
	}

	// Port 587 - STARTTLS.
	if svcs.SubmissionLogin.Active() {
		addr, from := svcs.SubmissionLogin.ListenAddr(config.PublicHost)
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
		if err != nil {
			slog.Error("submission-login: listen failed", "addr", addr, "err", err)
			os.Exit(1)
		}
		srv := login.New(login.Options{
			Timing:                login.TimingFrom(cfg.Login),
			GreetingTimeout:       time.Duration(cfg.Login.LoginGreetingTimeout) * time.Second,
			Protocol:              login.ProtocolSubmission,
			DirectorAddr:          dirAddr,
			BackendAddr:           cfg.SubmissionLoginSvc.BackendAddr,
			BackendPort:           cfg.SubmissionLoginSvc.BackendPort,
			Tag:                   cfg.SubmissionLoginSvc.DirectorTag,
			DirectorTLS:           intTLS,
			DirectorDialTimeout:   time.Duration(cfg.DirectorService.PeerDialTimeout) * time.Second,
			LocalIP:               localIP,
			BackendTLS:            intTLS,
			StarttlsTLS:           extTLS,
			AuthAddr:              cfg.AuthService.ClientAddr(),
			AuthTLS:               intTLS,
			AuthClient:            authclient.OptionsFrom(cfg.AuthClient),
			AuthMaxAttempts:       cfg.Auth.MaxAttempts,
			DisablePlainAuth:      svcs.SubmissionLogin.PlainAuthDisabled(),
			SSLRequired:           svcs.SubmissionLogin.SSLRequired(),
			WardenAddr:            cfg.WardenService.ClientAddr(),
			WardenTLS:             intTLS,
			WardenFailOpen:        cfg.WardenService.FailOpen,
			WardenConns:           cfg.WardenService.Conns,
			WardenClient:          warden.PoolOptionsFrom(cfg.WardenService),
			DialRetries:           cfg.General.StartupDialRetries,
			LookupHoldMax:         cfg.Login.LookupHoldMax,
			SessionSyncInterval:   time.Duration(cfg.Login.SessionSyncInterval) * time.Second,
			LookupHoldBackoff:     time.Duration(cfg.Login.LookupHoldBackoffMs) * time.Millisecond,
			HAProxy:               svcs.SubmissionLogin.HAProxy,
			HAProxyTimeout:        haproxyTimeout,
			HAProxyNets:           haproxyNets,
			XClient:               svcs.SubmissionLogin.XClient,
			XClientNets:           xclientNets,
			TransientRetries:      cfg.Login.TransientRetries,
			TransientRetryBackoff: time.Duration(cfg.Login.TransientRetryBackoffMs) * time.Millisecond,
			TransientReloginCap:   cfg.Login.TransientReloginCap,
			ProxyTimeout:          time.Duration(cfg.Login.LoginProxyTimeout) * time.Second,
			BackendUserTimeout:    time.Duration(cfg.Login.BackendUserTimeout) * time.Second,

			SubmissionMaxMessageBytes: cfg.Protocol.Submission.MaxMsgSize,
			SubmissionMaxRecipients:   cfg.Protocol.Submission.MaxRecipients,
		})
		loginServers = append(loginServers, srv)
		go func(srv *login.Server, ln net.Listener) {
			if err := srv.Serve(ln); err != nil {
				slog.Error("submission-login: server error", "err", err)
				os.Exit(1)
			}
		}(srv, ln)
		if dirAddr != "" {
			go srv.Watch(ctx)
		}
		slog.Info("submission-login: listening", "addr", ln.Addr().String(), "from", from, "tls", "starttls")
	}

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
	slog.Info("yarilo-submission-login stopped")
}

func parseCIDRs(ss []string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(ss))
	for _, s := range ss {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			slog.Warn("submission-login: invalid CIDR", "cidr", s, "err", err)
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
