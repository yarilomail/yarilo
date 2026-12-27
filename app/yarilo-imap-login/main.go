// yarilo-imap-login is the IMAP/IMAPS login proxy for the yarilo mail server.
// It accepts mail-client connections on port 993 (implicit TLS) and port 143
// (STARTTLS), handles the IMAP pre-auth exchange to learn the username, queries
// yarilo-director for the backend pod, and proxies the authenticated session.
// TLS is terminated here; yarilo-imap backends receive plain TCP.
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
	logging.Setup("imap-login")

	cfgPath := os.Getenv("CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/yarilo/yarilo.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		slog.Error("config load failed", "err", err, "path", cfgPath)
		os.Exit(1)
	}

	if err := config.RequireListeners(cfg, "imap_login", "imaps_login"); err != nil {
		slog.Error("listener config", "err", err)
		os.Exit(1)
	}
	svcs := cfg.Services
	if !svcs.IMAPSLogin.Active() && !svcs.IMAPLogin.Active() {
		slog.Error("no IMAP listener configured (imap or imaps must be enabled)")
		os.Exit(1)
	}

	slog.Info("yarilo-imap-login starting",
		"version", build.Version,
		"telemetry", cfg.Telemetry.Listen,
		"backend_addr", cfg.IMAPLoginService.BackendAddr,
		"director_addr", cfg.IMAPLoginService.DirectorAddr,
	)

	// A listener that declares TLS without a certificate must not bind silently.
	if warn, err := config.CheckListenerTLS("services.imaps_login", svcs.IMAPSLogin, cfg.General.SSL); err != nil {
		slog.Error("listener TLS check failed", "err", err)
		os.Exit(1)
	} else if warn != "" {
		slog.Warn(warn)
	}
	if warn, err := config.CheckListenerTLS("services.imap_login", svcs.IMAPLogin, cfg.General.SSL); err != nil {
		slog.Error("listener TLS check failed", "err", err)
		os.Exit(1)
	} else if warn != "" {
		slog.Warn(warn)
	}

	// External TLS (client-facing cert) for IMAPS / STARTTLS.
	var extTLS *tls.Config
	if cfg.General.SSL.SSLServerCert != "" && cfg.General.SSL.SSLServerKey != "" {
		extTLS, err = config.BuildTLSConfig(cfg.General.SSL)
		if err != nil {
			slog.Error("TLS config failed", "err", err)
			os.Exit(1)
		}
		extTLS.NextProtos = []string{"imap"}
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
	haproxyTimeout := time.Duration(cfg.General.HAProxy.Timeout) * time.Second
	xclientNets := parseCIDRs(cfg.General.XClient.TrustedNets)
	localIP := os.Getenv("POD_IP")
	// dirAddr must be the REMOTE yarilo-director service address
	// (imap_login_service.director_addr), never cfg.DirectorService.Listen -
	// that's this process's own in-process director bind address, used
	// only by standalone deployments that embed the director locally; a
	// k8s director deployment has no director running in THIS pod at all,
	// so falling back to it silently dialed localhost where nothing
	// listens (#735).
	if err := cfg.CheckRole("yarilo-imap-login"); err != nil {
		slog.Error("config validation failed", "err", err)
		os.Exit(1)
	}
	dirAddr := cfg.IMAPLoginService.DirectorAddr

	// ctx drives the per-listener director watch (#736): the persistent
	// connection that delivers USER-KICKED pushes so kicks actually reach this
	// login pod's sessions. Cancelled on shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var loginServers []*login.Server

	tel := startTelemetry(cfg.Telemetry)

	// Port 993 - implicit TLS (IMAPS).
	if svcs.IMAPSLogin.Active() {
		addr, from := svcs.IMAPSLogin.ListenAddr(config.PublicHost)
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
		if err != nil {
			slog.Error("imaps-login: listen failed", "addr", addr, "err", err)
			os.Exit(1)
		}
		srv := login.New(login.Options{
			Timing:                login.TimingFrom(cfg.Login),
			GreetingTimeout:       time.Duration(cfg.Login.LoginGreetingTimeout) * time.Second,
			PasswordToBackend:     cfg.Storage.MailCrypt.PasswordMode(),
			Protocol:              login.ProtocolIMAPS,
			DirectorAddr:          dirAddr,
			BackendAddr:           cfg.IMAPLoginService.BackendAddr,
			BackendPort:           cfg.IMAPLoginService.BackendPort,
			Tag:                   cfg.IMAPLoginService.DirectorTag,
			DirectorTLS:           intTLS,
			DirectorDialTimeout:   time.Duration(cfg.DirectorService.PeerDialTimeout) * time.Second,
			LocalIP:               localIP,
			BackendTLS:            intTLS,
			ExtTLS:                extTLS,
			AuthAddr:              cfg.AuthService.ClientAddr(),
			AuthTLS:               intTLS,
			AuthClient:            authclient.OptionsFrom(cfg.AuthClient),
			AuthMaxAttempts:       cfg.Auth.MaxAttempts,
			DisablePlainAuth:      svcs.IMAPSLogin.PlainAuthDisabled(),
			SSLRequired:           svcs.IMAPSLogin.SSLRequired(),
			IMAPIDRetain:          cfg.Protocol.IMAP.IDRetain,
			CompressDeflate:       cfg.Protocol.IMAP.CompressDeflate,
			CompressMemoryGuard:   cfg.Protocol.IMAP.CompressMemoryGuard,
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
			SessionSurvival:       cfg.Protocol.IMAP.SessionSurvival.Enabled,
			BackendResumeWindow:   time.Duration(cfg.Login.BackendResumeWindow) * time.Second,
			BackendLeaveWait:      time.Duration(cfg.Login.BackendLeaveWait) * time.Second,
			ResumeHeldCommands:    cfg.Login.ResumeHeldCommands,
			ResumePace:            time.Duration(cfg.BackendRegister.ReadinessTouchInterval) * time.Second,
			LookupHoldBackoff:     time.Duration(cfg.Login.LookupHoldBackoffMs) * time.Millisecond,
			HAProxy:               svcs.IMAPSLogin.HAProxy,
			HAProxyTimeout:        haproxyTimeout,
			HAProxyNets:           haproxyNets,
			XClient:               svcs.IMAPSLogin.XClient,
			XClientNets:           xclientNets,
		})
		loginServers = append(loginServers, srv)
		go func(srv *login.Server, ln net.Listener) {
			if err := srv.Serve(ln); err != nil {
				slog.Error("imaps-login: server error", "err", err)
				os.Exit(1)
			}
		}(srv, ln)
		if dirAddr != "" {
			go srv.Watch(ctx)
		}
		slog.Info("imap-login: listening", "addr", ln.Addr().String(), "from", from, "tls", "implicit")
	}

	// Port 143 - STARTTLS.
	if svcs.IMAPLogin.Active() {
		addr, from := svcs.IMAPLogin.ListenAddr(config.PublicHost)
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
		if err != nil {
			slog.Error("imap-login: listen failed", "addr", addr, "err", err)
			os.Exit(1)
		}
		srv := login.New(login.Options{
			Timing:                login.TimingFrom(cfg.Login),
			GreetingTimeout:       time.Duration(cfg.Login.LoginGreetingTimeout) * time.Second,
			PasswordToBackend:     cfg.Storage.MailCrypt.PasswordMode(),
			Protocol:              login.ProtocolIMAP,
			DirectorAddr:          dirAddr,
			BackendAddr:           cfg.IMAPLoginService.BackendAddr,
			BackendPort:           cfg.IMAPLoginService.BackendPort,
			Tag:                   cfg.IMAPLoginService.DirectorTag,
			DirectorTLS:           intTLS,
			DirectorDialTimeout:   time.Duration(cfg.DirectorService.PeerDialTimeout) * time.Second,
			LocalIP:               localIP,
			BackendTLS:            intTLS,
			StarttlsTLS:           extTLS,
			AuthAddr:              cfg.AuthService.ClientAddr(),
			AuthTLS:               intTLS,
			AuthClient:            authclient.OptionsFrom(cfg.AuthClient),
			DisablePlainAuth:      svcs.IMAPLogin.PlainAuthDisabled(),
			SSLRequired:           svcs.IMAPLogin.SSLRequired(),
			IMAPIDRetain:          cfg.Protocol.IMAP.IDRetain,
			CompressDeflate:       cfg.Protocol.IMAP.CompressDeflate,
			CompressMemoryGuard:   cfg.Protocol.IMAP.CompressMemoryGuard,
			WardenAddr:            cfg.WardenService.ClientAddr(),
			WardenTLS:             intTLS,
			WardenFailOpen:        cfg.WardenService.FailOpen,
			WardenConns:           cfg.WardenService.Conns,
			WardenClient:          warden.PoolOptionsFrom(cfg.WardenService),
			DialRetries:           cfg.General.StartupDialRetries,
			LookupHoldMax:         cfg.Login.LookupHoldMax,
			SessionSyncInterval:   time.Duration(cfg.Login.SessionSyncInterval) * time.Second,
			LookupHoldBackoff:     time.Duration(cfg.Login.LookupHoldBackoffMs) * time.Millisecond,
			HAProxy:               svcs.IMAPLogin.HAProxy,
			HAProxyTimeout:        haproxyTimeout,
			HAProxyNets:           haproxyNets,
			XClient:               svcs.IMAPLogin.XClient,
			XClientNets:           xclientNets,
			AuthMaxAttempts:       cfg.Auth.MaxAttempts,
			TransientRetries:      cfg.Login.TransientRetries,
			TransientRetryBackoff: time.Duration(cfg.Login.TransientRetryBackoffMs) * time.Millisecond,
			TransientReloginCap:   cfg.Login.TransientReloginCap,
			ProxyTimeout:          time.Duration(cfg.Login.LoginProxyTimeout) * time.Second,
			BackendUserTimeout:    time.Duration(cfg.Login.BackendUserTimeout) * time.Second,
			SessionSurvival:       cfg.Protocol.IMAP.SessionSurvival.Enabled,
			BackendResumeWindow:   time.Duration(cfg.Login.BackendResumeWindow) * time.Second,
			BackendLeaveWait:      time.Duration(cfg.Login.BackendLeaveWait) * time.Second,
			ResumeHeldCommands:    cfg.Login.ResumeHeldCommands,
			ResumePace:            time.Duration(cfg.BackendRegister.ReadinessTouchInterval) * time.Second,
		})
		loginServers = append(loginServers, srv)
		go func(srv *login.Server, ln net.Listener) {
			if err := srv.Serve(ln); err != nil {
				slog.Error("imap-login: server error", "err", err)
				os.Exit(1)
			}
		}(srv, ln)
		if dirAddr != "" {
			go srv.Watch(ctx)
		}
		slog.Info("imap-login: listening", "addr", ln.Addr().String(), "from", from, "tls", "starttls")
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
	// here while in-flight sessions finish.
	tel.SetReady(false)
	sgrace := cfg.Login.SessionGracePeriod
	sctx, scancel := context.WithTimeout(context.Background(), time.Duration(sgrace)*time.Second)
	for _, srv := range loginServers {
		_ = srv.Shutdown(sctx)
	}
	scancel()
	cancel()
	slog.Info("yarilo-imap-login stopped")
}

func parseCIDRs(ss []string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(ss))
	for _, s := range ss {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			slog.Warn("imap-login: invalid CIDR", "cidr", s, "err", err)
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
