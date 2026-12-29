// yarilo-auth is the standalone authentication service for the yarilo mail server.
// It exposes the yarilo-auth TCP+mTLS protocol on the configured address and
// serves /healthz, /readyz, /metrics on the telemetry port.
package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/yarilomail/yarilo/v2/internal/auth/oauth2"
	"github.com/yarilomail/yarilo/v2/internal/auth/passdbs"
	"github.com/yarilomail/yarilo/v2/internal/auth/policy"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/drain"
	"github.com/yarilomail/yarilo/v2/internal/telemetry"
	"github.com/yarilomail/yarilo/v2/internal/warden"
	"github.com/yarilomail/yarilo/v2/pkg/authtoken"
	"github.com/yarilomail/yarilo/v2/pkg/build"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/logging"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
	"github.com/yarilomail/yarilo/v2/pkg/redisopt"
	"github.com/yarilomail/yarilo/v2/pkg/retry"
)

// version is set via pkg/build; kept for vet compatibility.

func main() {
	logging.Setup("auth")

	cfgPath := os.Getenv("CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/yarilo/yarilo.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		slog.Error("config load failed", "err", err, "path", cfgPath)
		os.Exit(1)
	}
	if err := cfg.CheckRole("yarilo-auth"); err != nil {
		slog.Error("config validation failed", "err", err)
		os.Exit(1)
	}

	slog.Info("yarilo-auth starting",
		"version", build.Version,
		"listen", cfg.AuthService.Listen,
		"telemetry", cfg.Telemetry.Listen,
	)

	lookupTimeout, hold := backendTimeouts(cfg.Auth.Cache)
	protocol.SetUnreachableHold(hold)

	// Each passdb that can serve userdb lookups (SQL, passwd-file) is also
	// exposed as a userdb, so backend-api admin lookups and the
	// master-protocol LIST command run off the same store.
	dbs, userdbs, err := passdbs.Build(cfg.Auth.Passdb, lookupTimeout)
	if err != nil {
		slog.Error("passdb init failed", "err", err)
		os.Exit(1)
	}

	// OAuth2 passdbs join the chain ahead of SQL so an OAUTHBEARER login
	// resolves through the validator before SQL sees the bearer token as
	// a plaintext "password".
	if len(cfg.Auth.OAuth2) > 0 {
		oauth2pdbs, err := oauth2.BuildPassdbs(context.Background(), cfg.Auth.OAuth2)
		if err != nil {
			slog.Error("oauth2 init failed", "err", err)
			os.Exit(1)
		}
		dbs = append(oauth2pdbs, dbs...)
		slog.Info("yarilo-auth oauth2 providers wired", "count", len(oauth2pdbs))
	}

	// The two ports accept different roles, so each has its own config.
	var tlsCfg, masterTLSCfg *tls.Config
	if cfg.InternalTLS.Enabled {
		tlsCfg, err = mtls.ServerConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, mtls.ListenerAuthClient)
		if err == nil {
			masterTLSCfg, err = mtls.ServerConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, mtls.ListenerAuthMaster)
		}
		if err != nil {
			slog.Error("internal_tls config failed", "err", err)
			os.Exit(1)
		}
	} else {
		mtls.WarnRolesUnchecked(mtls.ListenerAuthClient, mtls.ListenerAuthMaster)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Build a userdb chain shared by both the client-protocol server
	// (enriches a successful passdb with userdb_* fields) and the
	// master-protocol server (USER / LIST handlers). One backend, two
	// consumers, no duplicated config.
	var combinedUserdb protocol.Userdb
	switch len(userdbs) {
	case 0:
		// No backends - every userdb-side surface returns NOTFOUND;
		// passdb-only auth still works because the enrichment branch
		// no-ops when userdb is nil.
	case 1:
		combinedUserdb = userdbs[0]
	default:
		combinedUserdb = protocol.UserdbChain(userdbs)
	}

	tokenStore, tokenRedis, tokenClose := buildTokenStore(cfg.Auth.Token, cfg.General.StartupDialRetries,
		time.Duration(cfg.AuthService.StartupRetryDelayMs)*time.Millisecond, time.Duration(cfg.AuthService.DialCheckTimeout)*time.Second)
	defer tokenClose()

	// auth.cache.driver (#2789): memory is this process's cache, redis one
	// cache for every replica in the token store's Redis. cache_size 0 turns
	// either off.
	cacheTTL := time.Duration(cfg.Auth.Cache.TTLSeconds) * time.Second
	cacheNegTTL := time.Duration(cfg.Auth.Cache.NegativeTTLSeconds) * time.Second
	var authCache *protocol.Cache
	switch {
	case cfg.Auth.Cache.CacheSizeBytes() <= 0:
	case cfg.Auth.Cache.Driver == "redis":
		authCache = protocol.NewRedisCache(tokenRedis, cfg.Auth.Cache.KeyPrefix, []byte(cfg.Auth.Cache.DigestKey), cacheTTL, cacheNegTTL,
			time.Duration(cfg.Auth.Cache.RedisOpTimeoutMs)*time.Millisecond)
		slog.Info("auth: cache driver=redis", "key_prefix", cfg.Auth.Cache.KeyPrefix)
	default:
		authCache = protocol.NewCache(cfg.Auth.Cache.CacheSizeBytes(), cacheTTL, cacheNegTTL)
	}
	authCache.SetOutageTTL(time.Duration(cfg.Auth.Cache.OutageTTLSeconds) * time.Second)

	// Telemetry starts after the cache exists so the liveness watchdog can
	// probe it: a wedged cache mutex is exactly the "up but cannot
	// authenticate" state no other probe catches.
	tel := startTelemetry(cfg.Telemetry, authCache)

	srvOpts := []protocol.ServerOption{
		protocol.WithUsernameFormat(cfg.Auth.UsernameFormat),
		protocol.WithTokenStore(tokenStore),
		protocol.WithUserdb(combinedUserdb),
		protocol.WithFailureDelay(time.Duration(cfg.Auth.FailureDelaySeconds) * time.Second),
		protocol.WithInternalFailureDelay(time.Duration(cfg.Auth.InternalFailureDelayMs) * time.Millisecond),
		protocol.WithCache(authCache),
		protocol.WithMaxConcurrentRequests(cfg.AuthService.MaxConcurrentRequests),
		protocol.WithSASLExchangeTTL(time.Duration(cfg.AuthService.SASLExchangeTTL) * time.Second),
	}
	// Under user_key: password a login must bring the password that opens the
	// user's key; SCRAM never does (MAILCRYPT §14.4).
	if cfg.Storage.MailCrypt.PasswordMode() {
		srvOpts = append(srvOpts, protocol.WithoutSCRAM())
	}
	// auth.mechanisms: the one list every surface offers from (#2830).
	srvOpts = append(srvOpts, protocol.WithMechanisms(cfg.Auth.Mechanisms))

	// wardenPool is the penalty's warden pool, shared with resume below.
	var wardenPool *warden.Pool
	// Auth-penalty: dial the warden service and route Lookup/Update
	// through it. Startup connection failure is fatal (operator asked for
	// the feature); per-request warden errors are log-only and fall back
	// to no-tarpit.
	if cfg.Auth.Penalty.Enabled {
		if cfg.WardenService.Listen == "" {
			slog.Error("auth.penalty.enabled requires warden_service.listen")
			os.Exit(1)
		}
		// Build a CLIENT mTLS config for the outbound warden dial, NOT the
		// server config used for our own listener: the server config carries
		// no ServerName and would verify warden's cert against the dial host
		// instead of the shared internal SAN. Mirrors the login pods' dial.
		var penaltyTLS *tls.Config
		if cfg.InternalTLS.Enabled {
			penaltyTLS, err = mtls.ClientConfig(
				cfg.InternalTLS.Cert,
				cfg.InternalTLS.Key,
				cfg.InternalTLS.CA,
				cfg.InternalTLS.ServerName,
				cfg.InternalTLS.SessionCacheSize,
				cfg.InternalTLS.SessionCacheTTL,
			)
			if err != nil {
				slog.Error("warden penalty client tls config failed", "err", err)
				os.Exit(1)
			}
		}
		// A resilient pool, not a single Dial: it redials on a transport
		// error and retries once, so the tarpit survives a warden restart
		// without an auth restart. It also dials lazily, so auth starts even
		// if warden is momentarily down; penalty stays fail-open until it
		// reconnects, so there is no startup CrashLoop.
		penaltyPool := warden.NewPool(cfg.WardenService.ClientAddr(), penaltyTLS, cfg.WardenService.Conns, warden.PoolOptionsFrom(cfg.WardenService))
		defer penaltyPool.Close()
		wardenPool = penaltyPool
		srvOpts = append(srvOpts,
			protocol.WithPenalty(penaltyPool, warden.PenaltyDelays(cfg.Auth.Penalty.Delays)),
		)
		slog.Info("yarilo-auth penalty enabled", "warden", cfg.WardenService.ClientAddr())
	}

	// Resume tickets need the session list to end a ticket with its session.
	if key, why := resumeTicketKey(cfg); key != "" {
		if wardenPool == nil && cfg.WardenService.Listen != "" {
			var wtls *tls.Config
			if cfg.InternalTLS.Enabled {
				wtls, err = mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA,
					cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
				if err != nil {
					slog.Error("warden resume client tls config failed", "err", err)
					os.Exit(1)
				}
			}
			wardenPool = warden.NewPool(cfg.WardenService.ClientAddr(), wtls, cfg.WardenService.Conns, warden.PoolOptionsFrom(cfg.WardenService))
			defer wardenPool.Close()
		}
		if wardenPool != nil {
			svcs := resumeServices(cfg)
			srvOpts = append(srvOpts, protocol.WithResume([]byte(key), wardenPool, svcs...))
			slog.Info("yarilo-auth resume tickets enabled", "warden", cfg.WardenService.ClientAddr(), "services", svcs)
		} else {
			slog.Warn("yarilo-auth issues no resume tickets: warden_service.listen is empty, so no session can be checked as live")
		}
	} else if why == ticketKeyEmpty && cfg.Login.BackendResumeWindow > 0 {
		slog.Warn("yarilo-auth issues no resume tickets: auth_service.resume_ticket_key is empty, so no IMAP, POP3 or ManageSieve session is resumed although login.backend_resume_window is set",
			"backend_resume_window", cfg.Login.BackendResumeWindow)
	} else {
		slog.Info("yarilo-auth issues no resume tickets: " + why)
	}

	// Policy server: HTTP hook into wforce or equivalent. URL="" disables.
	if cfg.Auth.Policy.URL != "" {
		pc, err := policy.New(policyConfig(cfg))
		if err != nil {
			slog.Error("policy client init", "err", err)
			os.Exit(1)
		}
		srvOpts = append(srvOpts,
			protocol.WithPolicy(policy.ProtocolAdapter{C: pc}, protocol.PolicyMode{
				CheckBefore: cfg.Auth.Policy.CheckBefore,
				CheckAfter:  cfg.Auth.Policy.CheckAfter,
				ReportAfter: cfg.Auth.Policy.ReportAfter,
			}),
		)
		slog.Info("yarilo-auth policy enabled",
			"url", cfg.Auth.Policy.URL,
			"reject_on_fail", cfg.Auth.Policy.RejectOnFail,
			"log_only", cfg.Auth.Policy.LogOnly,
		)
	}
	if cfg.Auth.MasterUsers.Enabled {
		masterdbs, _, err := passdbs.Build(cfg.Auth.MasterUsers.Masterdb, lookupTimeout)
		if err != nil {
			slog.Error("masterdb init failed", "err", err)
			os.Exit(1)
		}
		srvOpts = append(srvOpts,
			protocol.WithMasterUsers(true),
			protocol.WithMasterdb(masterdbs),
			protocol.WithMasterUserSeparator(cfg.Auth.MasterUsers.Separator),
		)
		slog.Info("yarilo-auth master users enabled",
			"masterdb_drivers", len(masterdbs),
			"separator", cfg.Auth.MasterUsers.Separator,
		)
	}
	if cfg.Storage.MailPath != "" {
		srvOpts = append(srvOpts, protocol.WithDefaultMailPath(cfg.Storage.MailPath))
	}
	if cfg.Storage.MailInboxPath != "" {
		srvOpts = append(srvOpts, protocol.WithDefaultInboxPath(cfg.Storage.MailInboxPath))
	}
	srv := protocol.NewServer(dbs, srvOpts...)
	errCh := make(chan error, 3)
	var serving sync.WaitGroup
	// Bind before readiness: ListenAndServe would bind inside the
	// goroutine, so the pod would announce ready before the port came up.
	clientLn, err := srv.Listen(cfg.AuthService.Listen, cfg.AuthService.Socket(), tlsCfg)
	if err != nil {
		slog.Error("auth: listen failed", "addr", cfg.AuthService.Listen, "err", err)
		os.Exit(1)
	}
	serving.Add(1)
	go func() {
		defer serving.Done()
		if err := srv.Serve(ctx, clientLn); err != nil {
			errCh <- err
		}
	}()

	// Master protocol - userdb-only lookups + LIST. Skipped when
	// master_listen is unset, keeping single-binary dev / smoke runs free
	// of an extra bind nothing consumes.
	if cfg.AuthService.MasterListen != "" {
		masterOpts := []protocol.MasterServerOption{
			protocol.WithMasterUsernameFormat(cfg.Auth.UsernameFormat),
			protocol.WithMasterCache(authCache),
			protocol.WithMasterPassdbs(dbs),
			protocol.WithMasterTokenStore(tokenStore),
		}
		if cfg.Storage.MailPath != "" {
			masterOpts = append(masterOpts, protocol.WithMasterDefaultMailPath(cfg.Storage.MailPath))
		}
		if cfg.Storage.MailInboxPath != "" {
			masterOpts = append(masterOpts, protocol.WithMasterDefaultInboxPath(cfg.Storage.MailInboxPath))
		}
		peers, perr := masterSessionPeers(cfg.AuthService)
		if perr != nil {
			slog.Error("auth/master: session peers", "err", perr)
			os.Exit(1)
		}
		if peers != nil {
			masterOpts = append(masterOpts, protocol.WithMasterSessionPeers(peers))
			slog.Info("yarilo-auth master SESSION limited to peers", "users", cfg.AuthService.MasterSessionUsers)
		}
		master := protocol.NewMasterServer(combinedUserdb, masterOpts...)
		slog.Info("yarilo-auth master listener", "addr", cfg.AuthService.MasterListen)
		masterLn, merr := master.Listen(cfg.AuthService.MasterListen, cfg.AuthService.MasterSocket(), masterTLSCfg)
		if merr != nil {
			slog.Error("auth/master: listen failed", "addr", cfg.AuthService.MasterListen, "err", merr)
			os.Exit(1)
		}
		serving.Add(1)
		go func() {
			defer serving.Done()
			if err := master.Serve(ctx, masterLn); err != nil {
				errCh <- err
			}
		}()
	}

	// Both ports are bound, so the pod can serve.
	tel.SetReady(true)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	select {
	case sig := <-sigCh:
		slog.Info("received signal, shutting down", "signal", sig.String())
		cancel()
		grace := time.Duration(cfg.AuthService.Shutdown.SessionGracePeriod) * time.Second
		if !drain.Wait(&serving, grace) {
			slog.Warn("auth: connections still open when the grace period ran out", "grace", grace)
		}
	case err := <-errCh:
		if err != nil {
			slog.Error("auth server error", "err", err)
			os.Exit(1)
		}
	}

	slog.Info("yarilo-auth stopped")
}

// startTelemetry serves /healthz, /readyz and /metrics; when enabled, the
// liveness watchdog probes the auth cache.
func startTelemetry(cfg config.TelemetryConfig, cache *protocol.Cache) *telemetry.Server {
	opts := telemetry.Options{
		Addr:      telemetry.Addr(cfg.Listen),
		Lifecycle: true,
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
			Check:            authLivenessCheck(cache, gate),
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

// authLivenessCheck exercises the in-process auth cache mutex to prove
// the auth path is not deadlocked. It reads cache stats (a
// side-effect-free take of c.mu) and never touches the passdb/userdb
// backend, so a shared-database outage cannot trip every auth pod at
// once. A wedged mutex blocks the read; the watchdog sees the timeout as
// a failure.
func authLivenessCheck(cache *protocol.Cache, gate *telemetry.Gate) telemetry.LivenessCheck {
	return func(ctx context.Context) error {
		if gate != nil {
			if err := gate.Check(ctx); err != nil {
				return err
			}
		}
		if cache != nil {
			cache.Stats()
		}
		return nil
	}
}

// buildTokenStore creates the appropriate TokenStore based on config and returns
// it along with a cleanup function. The caller must invoke cleanup on exit.
// retryDelay paces the Redis ping at start and checkTimeout bounds each
// (auth_service.startup_retry_delay_ms, dial_check_timeout).
func buildTokenStore(cfg config.AuthTokenConfig, dialRetries int, retryDelay, checkTimeout time.Duration) (protocol.TokenStore, redis.UniversalClient, func()) {
	ttl := time.Duration(cfg.TTLSeconds) * time.Second
	if cfg.Backend == "redis" {
		// Address present and parsable: CheckRole("yarilo-auth") at start.
		opt, err := redisopt.Parse(cfg.RedisAddr, cfg.RedisPassword)
		if err != nil {
			slog.Error("auth.token.redis_addr invalid", "err", err)
			os.Exit(1)
		}
		rdb := redisopt.Client(opt, cfg.Sentinel())
		if err := retry.Do(context.Background(), dialRetries, retryDelay, func() error {
			ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
			defer cancel()
			return rdb.Ping(ctx).Err()
		}); err != nil {
			slog.Error("auth: redis ping failed", "addr", cfg.RedisAddr, "err", err)
			os.Exit(1)
		}
		slog.Info("auth: token store backend=redis", "addr", cfg.RedisAddr)
		return authtoken.NewRedis(rdb, ttl, authtoken.WithKeyPrefix(cfg.KeyPrefix)), rdb, func() { rdb.Close() }
	}
	slog.Info("auth: token store backend=memory")
	s := authtoken.New(ttl)
	return s, nil, s.Close
}

// policyConfig is the policy client's configuration from yarilo.yaml.
// backendTimeouts returns the per-login backend query timeout and the hold of
// a backend that gave no answer.
func backendTimeouts(c config.AuthCacheConfig) (lookup, hold time.Duration) {
	return time.Duration(c.BackendLookupTimeout) * time.Second, time.Duration(c.BackendUnreachableHold) * time.Second
}

func policyConfig(cfg *config.Config) policy.Config {
	p := cfg.Auth.Policy
	return policy.Config{
		URL:               p.URL,
		APIHeader:         p.APIHeader,
		HashMech:          p.HashMech,
		HashNonce:         p.HashNonce,
		HashTruncateBits:  p.HashTruncateBits,
		Timeout:           time.Duration(p.TimeoutMs) * time.Millisecond,
		RejectOnFail:      p.RejectOnFail,
		LogOnly:           p.LogOnly,
		RequestAttributes: p.RequestAttributes,
	}
}

const (
	ticketKeyEmpty    = "auth_service.resume_ticket_key is empty"
	ticketSurvivalOff = "protocol.imap.session_survival.enabled, protocol.pop3.session_survival.enabled and protocol.managesieve.session_survival.enabled are false"
)

// resumeServices are the login services whose sessions get a resume ticket:
// those whose session survival is on.
func resumeServices(cfg *config.Config) []string {
	var svcs []string
	if cfg.Protocol.IMAP.SessionSurvival.Enabled {
		svcs = append(svcs, "imap")
	}
	if cfg.Protocol.POP3.SessionSurvival.Enabled {
		svcs = append(svcs, "pop3")
	}
	if cfg.Protocol.ManageSieve.SessionSurvival.Enabled {
		svcs = append(svcs, "managesieve")
	}
	return svcs
}

// resumeTicketKey is the key resume tickets are signed with, or "" and why
// none are issued.
func resumeTicketKey(cfg *config.Config) (key, why string) {
	switch key = cfg.AuthService.ResumeTicketKey; {
	case len(resumeServices(cfg)) == 0:
		return "", ticketSurvivalOff
	case key == "" || strings.Contains(key, "${"):
		return "", ticketKeyEmpty
	}
	return key, ""
}
