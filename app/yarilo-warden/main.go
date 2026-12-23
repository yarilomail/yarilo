// yarilo-warden is the connection-accounting service for the yarilo mail server.
// It enforces mail_max_userip_connections across all login pods by tracking
// active per-user@IP connections over the yarilo-warden TCP+mTLS protocol.
package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/drain"
	"github.com/yarilomail/yarilo/v2/internal/telemetry"
	"github.com/yarilomail/yarilo/v2/internal/warden"
	"github.com/yarilomail/yarilo/v2/pkg/build"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/logging"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
	"github.com/yarilomail/yarilo/v2/pkg/redisopt"
)

// version is set via pkg/build; kept for vet compatibility

func main() {
	logging.Setup("warden")

	cfgPath := os.Getenv("CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/yarilo/yarilo.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		slog.Error("config load failed", "err", err, "path", cfgPath)
		os.Exit(1)
	}

	limits := connLimits(cfg)
	slog.Info("yarilo-warden starting",
		"version", build.Version,
		"listen", cfg.WardenService.Listen,
		"telemetry", cfg.Telemetry.Listen,
		"max_userip_connections", limits.Default,
		"max_userip_connections_by_protocol", limits.Protocols,
		"internal_tls", cfg.InternalTLS.Enabled,
	)

	var tlsCfg *tls.Config
	if cfg.InternalTLS.Enabled {
		tlsCfg, err = mtls.ServerConfig(
			cfg.InternalTLS.Cert,
			cfg.InternalTLS.Key,
			cfg.InternalTLS.CA,
			mtls.ListenerWarden,
		)
		if err != nil {
			slog.Error("internal_tls config failed", "err", err)
			os.Exit(1)
		}
	} else {
		mtls.WarnRolesUnchecked(mtls.ListenerWarden)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Shared-state backend (#908): memory (default) or Redis. Redis lets penalty
	// state survive a restart and be shared across replicas; readiness gates on it
	// like locks. In this phase only penalties are Redis-backed.
	tuning := warden.TuningFrom(cfg.WardenService)
	stateOpts := []warden.ServerOption{warden.WithTuning(tuning)}
	var stateChecks []telemetry.Check
	var closeState func()
	if cfg.WardenService.StateBackend == "redis" {
		opt, perr := redisopt.Parse(cfg.WardenService.RedisAddr, cfg.WardenService.RedisPassword)
		if perr != nil {
			slog.Error("warden: invalid redis_addr", "addr", cfg.WardenService.RedisAddr, "err", perr)
			os.Exit(1)
		}
		rdb := redisopt.Client(opt, cfg.WardenService.Sentinel())
		prefix, chanPrefix := redisPrefixes(cfg.WardenService)
		backend := warden.NewRedisBackend(rdb, prefix, chanPrefix, tuning, limits)
		stateOpts = append(stateOpts, warden.WithStateBackend(backend))
		closeState = func() { _ = backend.Close() }
		stateChecks = append(stateChecks, telemetry.FuncCheck("state-redis", func() bool {
			pctx, pcancel := context.WithTimeout(context.Background(), time.Duration(cfg.WardenService.RedisProbeTimeout)*time.Second)
			defer pcancel()
			return rdb.Ping(pctx).Err() == nil
		}))
		slog.Info("warden: state backend=redis", "addr", cfg.WardenService.RedisAddr, "key_prefix", prefix, "channel_prefix", chanPrefix)
	} else {
		// memory state is per-pod: sessions/penalty counters and the kick bus live
		// in this process only. Running more than one replica would fragment them -
		// each pod would see a different subset of sessions, enforce the limit
		// independently, and miss kicks published to a sibling - so replicas MUST
		// stay 1. The Helm chart fails closed on replicas>1 with memory; this warn
		// is the runtime half, self-explaining without grepping the issue.
		slog.Warn("warden: state backend=memory - replicas MUST stay 1; >1 fragments sessions/penalty/kick. Set state_backend=redis to scale out")
	}
	if closeState != nil {
		defer closeState()
	}

	srv := warden.NewServer(limits.Default, append(stateOpts, warden.WithConnLimits(limits))...)

	// Telemetry starts after the server exists so the liveness watchdog can probe
	// its session-tracking mutex (#904).
	tel := startTelemetry(cfg.Telemetry, srv, stateChecks)
	errCh := make(chan error, 1)
	var serving sync.WaitGroup
	// Bind before readiness: ListenAndServe would bind inside the goroutine, so the
	// pod would announce itself ready without knowing the port came up.
	ln, err := srv.Listen(cfg.WardenService.Listen, cfg.WardenService.Socket(), tlsCfg)
	if err != nil {
		slog.Error("warden: listen failed", "addr", cfg.WardenService.Listen, "err", err)
		os.Exit(1)
	}
	serving.Add(1)
	go func() {
		defer serving.Done()
		if err := srv.Serve(ctx, ln); err != nil {
			errCh <- err
		}
		close(errCh)
	}()

	// The port is bound, so the pod can serve.
	tel.SetReady(true)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	select {
	case sig := <-sigCh:
		slog.Info("received signal, shutting down", "signal", sig.String())
		cancel()
		grace := time.Duration(cfg.WardenService.Shutdown.SessionGracePeriod) * time.Second
		if !drain.Wait(&serving, grace) {
			slog.Warn("warden: connections still open when the grace period ran out", "grace", grace)
		}
	case err := <-errCh:
		if err != nil {
			slog.Error("warden server error", "err", err)
			os.Exit(1)
		}
	}

	slog.Info("yarilo-warden stopped")
}

// startTelemetry serves /healthz, /readyz and /metrics; when enabled, the
// liveness watchdog probes the session-tracking mutex (#904).
func startTelemetry(cfg config.TelemetryConfig, srv *warden.Server, checks []telemetry.Check) *telemetry.Server {
	opts := telemetry.Options{
		Addr:      telemetry.Addr(cfg.Listen),
		Lifecycle: true,
		Checks:    checks,
		Pprof: telemetry.PprofOptions{
			Enabled:       cfg.PprofEnabled,
			BlockRate:     cfg.PprofBlockProfileRate,
			MutexFraction: cfg.PprofMutexProfileFraction,
		},
	}
	if wd := cfg.LivenessWatchdog; wd.Enabled {
		var gate *telemetry.Gate
		if wd.FaultInjectionEnabled {
			gate = telemetry.NewGate()
			opts.Fault = gate
		}
		opts.Watchdog = telemetry.WatchdogOptions{
			Check:            wardenLivenessCheck(srv, gate),
			Interval:         time.Duration(wd.IntervalSeconds) * time.Second,
			Timeout:          time.Duration(wd.TimeoutSeconds) * time.Second,
			FailureThreshold: wd.FailureThreshold,
		}
	}
	tel := telemetry.NewWithOptions(opts)
	if err := tel.Start(context.Background()); err != nil {
		slog.Error("telemetry: listen failed", "err", err)
		os.Exit(1)
	}
	return tel
}

// wardenLivenessCheck exercises the session-tracking mutex to prove the warden hot
// path is not deadlocked (#904). Reading the session count takes the same s.mu
// every CONNECT/DISCONNECT/LOOKUP holds; a handler wedged under that lock blocks
// the read, which the watchdog observes as a failure via its own timeout. All
// state is in-process, so this touches nothing shared.
func wardenLivenessCheck(srv *warden.Server, gate *telemetry.Gate) telemetry.LivenessCheck {
	return func(ctx context.Context) error {
		if gate != nil {
			if err := gate.Check(ctx); err != nil {
				return err
			}
		}
		if srv != nil {
			srv.SessionCount()
		}
		return nil
	}
}

// connLimits reads each protocol's limit from the config here, in the one
// process that enforces it: the login proxies send only the protocol, so the
// limit has no second copy to disagree with (#2457).
func connLimits(cfg *config.Config) warden.ConnLimits {
	l := warden.ConnLimits{Default: cfg.General.Limits.MaxUserIPConnections, Protocols: map[string]int{}}
	for _, p := range config.UserIPProtocols {
		l.Protocols[p] = cfg.MaxUserIPConnections(p)
	}
	return l
}

// redisPrefixes are the Redis key and channel prefixes, with the defaults for
// a config built without config.Defaults.
func redisPrefixes(w config.WardenServiceConfig) (key, channel string) {
	key, channel = w.KeyPrefix, w.ChannelPrefix
	if key == "" {
		key = "yarilo:warden:"
	}
	if channel == "" {
		channel = "yarilo:warden:events:"
	}
	return key, channel
}
