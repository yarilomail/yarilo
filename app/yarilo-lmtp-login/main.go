// yarilo-lmtp-login is the LMTP login proxy for the yarilo mail server.
// It accepts MTA connections (e.g. from Postfix), performs per-recipient
// warden CONNECT and yarilo-auth SESSION token issuance, then fans out one
// backend LMTP connection per recipient - each preceded by a YARILO preamble.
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

	"github.com/yarilomail/yarilo/v2/internal/lmtplogin"
	"github.com/yarilomail/yarilo/v2/internal/telemetry"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/build"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/logging"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

func main() {
	logging.Setup("lmtp-login")

	cfgPath := os.Getenv("CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/yarilo/yarilo.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		slog.Error("config load failed", "err", err, "path", cfgPath)
		os.Exit(1)
	}

	if !cfg.Services.LMTPLogin.Active() {
		slog.Error("no LMTP listener configured (services.lmtp_login must be enabled)")
		os.Exit(1)
	}

	lmtpCfg := cfg.LMTPLoginService
	if lmtpCfg.BackendAddr == "" && lmtpCfg.DirectorAddr == "" {
		slog.Error("lmtp_login_service: set either backend_addr (standalone) or director_addr (director mode)")
		os.Exit(1)
	}

	// #741: backend_addr wins when both are set, unifying with the other
	// four login components' existing precedence (internal/login) - lmtp-login
	// previously inverted this (director_addr won). Warn loudly since flipping
	// the winner is a silent behavior change for any deploy that set both.
	if lmtpCfg.BackendAddr != "" && lmtpCfg.DirectorAddr != "" {
		slog.Warn("lmtp_login_service: both backend_addr and director_addr set; backend_addr wins per unified precedence (#741) - remove backend_addr to keep director routing")
	}
	mode := lmtpCfg.BackendAddr
	if mode == "" && lmtpCfg.DirectorAddr != "" {
		mode = "director:" + lmtpCfg.DirectorAddr
	}
	slog.Info("yarilo-lmtp-login starting",
		"version", build.Version,
		"backend", mode,
		"telemetry", cfg.Telemetry.Listen,
	)

	// The LMTP proxy announces this installation. submission's key overrides
	// submission alone (#1506).
	hostname := cfg.Hostname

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

	// One pool for the process, shared by every delivery: the session token and
	// the director-tag lookup used to open a connection per LMTP session
	// (#1423).
	var authMasterPool *authclient.Pool
	if cfg.AuthService.MasterAddr != "" {
		authMasterPool = authclient.NewPool(cfg.AuthService.MasterAddr, intTLS,
			cfg.AuthClient.PoolSize, cfg.AuthClient.PoolIdleTimeout(), authclient.SettingsFrom(cfg.AuthClient))
		defer authMasterPool.Close() //nolint:errcheck
	}

	opts := options(cfg, hostname, intTLS, authMasterPool)

	addr, from := cfg.Services.LMTPLogin.ListenAddr(config.PublicHost)
	ln, err := new(net.ListenConfig).Listen(context.Background(), "tcp", addr)
	if err != nil {
		slog.Error("lmtp-login: listen failed", "addr", addr, "err", err)
		os.Exit(1)
	}

	srv := lmtplogin.New(opts)
	go func() {
		slog.Error("lmtp-login: server error", "err", srv.Serve(ln))
		os.Exit(1)
	}()
	slog.Info("lmtp-login: listening", "addr", ln.Addr().String(), "from", from)

	tel := startTelemetry(cfg.Telemetry)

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
}

// options maps the loaded config onto the proxy's settings.
func options(cfg *config.Config, hostname string, intTLS *tls.Config, authMasterPool *authclient.Pool) lmtplogin.Options {
	return lmtplogin.Options{
		Hostname:            hostname,
		BackendAddr:         cfg.LMTPLoginService.BackendAddr,
		DirectorAddr:        cfg.LMTPLoginService.DirectorAddr,
		DirectorTLS:         intTLS,
		DirectorDialTimeout: time.Duration(cfg.DirectorService.PeerDialTimeout) * time.Second,
		BackendTLS:          intTLS,
		DirectorTag:         cfg.LMTPLoginService.DirectorTag,
		BackendPort:         cfg.LMTPLoginService.BackendPort,
		LocalIP:             os.Getenv("POD_IP"),
		AuthMasterAddr:      cfg.AuthService.MasterAddr,
		AuthMasterPool:      authMasterPool,
		AuthMasterTLS:       intTLS,
		AuthMasterClient:    authclient.SettingsFrom(cfg.AuthClient),
		WardenAddr:          cfg.WardenService.ClientAddr(),
		WardenTLS:           intTLS,
		WardenDialTimeout:   time.Duration(cfg.WardenService.ClientDialTimeout) * time.Second,
		ConcurrencyLimit:    cfg.Protocol.LMTP.UserConcurrencyLimit,
		// Inbound client-IP forwarding (#742): a Postfix relay in front conveys
		// the original SMTP client's IP via PROXY protocol and/or XCLIENT.
		HAProxy:         cfg.Services.LMTPLogin.HAProxy,
		HAProxyTimeout:  time.Duration(cfg.General.HAProxy.Timeout) * time.Second,
		HAProxyNets:     parseCIDRs(cfg.General.HAProxy.HAProxyTrustedNetworks),
		XClient:         cfg.Services.LMTPLogin.XClient,
		XClientNets:     parseCIDRs(cfg.General.XClient.TrustedNets),
		MaxMessageBytes: quota.ParseSize(cfg.Quota.MailSize),
		MaxRecipients:   cfg.Protocol.LMTP.MaxRecipients,
		ProxyTimeout:    time.Duration(cfg.Protocol.LMTP.Proxy.ProxyTimeout) * time.Second,
	}
}

func parseCIDRs(ss []string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(ss))
	for _, s := range ss {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			slog.Warn("lmtp-login: invalid CIDR", "cidr", s, "err", err)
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
