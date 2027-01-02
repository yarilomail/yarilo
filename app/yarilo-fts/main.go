// yarilo-fts is the full-text-search service: the sole owner of the FTS
// indexes - indexing queue + worker and the LOOKUP endpoint - speaking the
// pkg/ftsproto wire protocol. Engine selection is explicit via fts.fts_engine;
// the flatcurve engine is present only in binaries built with -tags flatcurve
// (the fts image). See https://doc.yarilomail.org/latest/features/fts.html.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/internal/backend"
	"github.com/yarilomail/yarilo/v2/internal/fts/buildmail"
	"github.com/yarilomail/yarilo/v2/internal/fts/decoder"
	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	"github.com/yarilomail/yarilo/v2/internal/ftsservice"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/telemetry"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/logging"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
)

func main() {
	logging.Setup("fts")

	cfgPath := os.Getenv("CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/yarilo/yarilo.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		slog.Error("config load failed", "err", err, "path", cfgPath)
		os.Exit(1)
	}
	fc := cfg.FTS
	if !fc.Enabled {
		slog.Error("fts.enabled is false - nothing to serve")
		os.Exit(1)
	}

	engine, err := ftsservice.BuildEngine(fc, cfg.Storage.OnNFS)
	// Without -tags flatcurve every branch of BuildEngine fails, by design: the
	// untagged binary carries no engine and says so at startup.
	if err != nil { //nolint:staticcheck // SA4023: always true in the untagged build
		slog.Error("engine init failed", "err", err)
		os.Exit(1)
	}

	attDecoder, err := decoder.New(fc)
	if err != nil {
		slog.Error("attachment decoder init failed", "err", err)
		os.Exit(1)
	}

	if err := cfg.CheckRole("yarilo-fts"); err != nil {
		slog.Error("config validation failed", "err", err)
		os.Exit(1)
	}

	locker := buildLocker(cfg)
	resolver := backend.BuildResolver(cfg)
	// The userdb lookup on the SEARCH/index hot path dials yarilo-auth's master.
	// Under internal_tls that listener requires mTLS; a nil-TLS dial wedges the
	// handshake and hangs every FTS-backed SEARCH (#864), so dial with the
	// internal mTLS client config.
	var authTLS *tls.Config
	if cfg.InternalTLS.Enabled {
		authTLS, err = mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA,
			cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
		if err != nil {
			slog.Error("fts auth-master mtls config failed", "err", err)
			os.Exit(1)
		}
	}
	// One pool per process, shared by every resolution: the dial costs about
	// seven times the lookup it carries (#1402).
	authPool := authclient.NewPool(fc.AuthMasterAddr, authTLS,
		cfg.AuthClient.PoolSize, cfg.AuthClient.PoolIdleTimeout(), authclient.SettingsFrom(cfg.AuthClient))
	defer authPool.Close() //nolint:errcheck

	chain, err := language.NewMultiChain(languagesOr(fc.Languages, "en"), fc.LanguageFilters, fc.LanguageFiltersOverride,
		fc.LanguageTokenMaxLen, fc.LanguageAddressMaxLen, fc.DetectionMinRunes)
	if err != nil {
		slog.Error("language chain init failed", "err", err)
		os.Exit(1)
	}

	// Its reconciles walk folders like a session's, under the same budget.
	backend.SetWalkBudget(cfg.Storage)
	svc, err := ftsservice.New(dbLockOptions(busyRetryOptions(ftsservice.Options{
		Engine:             engine,
		AutoindexExclude:   cfg.FTS.AutoindexExclude,
		IndexRoot:          cfg.FTS.IndexRoot,
		SpecialUseDefaults: cfg.Protocol.IMAP.SpecialUseDefaults,
		Separator:          personalSeparator(cfg),
		Mailbox:            backend.BuildMailbox(cfg.Storage, locker),
		MailboxByDriver: func(driver string) mailbox.MailboxBackend {
			return backend.BuildMailboxByDriver(driver, cfg.Storage, locker)
		},
		// WithNoCreate for the same reason as quota-status (#993): index writes
		// here are already guarded one layer up by ftsservice's LockMailbox, and
		// adding a backend locker would stack two locks on one resource. What
		// that guard does not cover is OpenFolder creating an index for a folder
		// that has none - an indexer has nothing to index there anyway.
		Workers:           fc.IndexWorkers,
		HandleIdleTimeout: time.Duration(cfg.FTS.HandleIdleTimeoutSecs) * time.Second,
		PrefetchDepth:     fc.PrefetchDepth,
		PrefetchMaxBytes:  fc.PrefetchMaxBytes,
		Index:             file.New(file.WithNoCreate()),
		ResolveUser:       userResolver(fc.AuthMasterAddr, resolver, authPool),
		Chain:             chain,
		Build: buildmail.Options{
			HeaderIncludes:       fc.HeaderIncludes,
			HeaderExcludes:       fc.HeaderExcludes,
			MaxSize:              fc.MessageMaxSize,
			Decoder:              attDecoder,
			DedupBodyParts:       fc.DedupBodyParts,
			DetectionSampleBytes: fc.DetectionSampleBytes,
		},
		CommitLimit:    fc.CommitLimit,
		LockMailbox:    lockMailbox(locker),
		TryLockMailbox: tryLockMailbox(locker),
	}, &fc), &fc))
	if err != nil {
		slog.Error("service init failed", "err", err)
		os.Exit(1)
	}

	listen := fc.Listen
	if listen == "" {
		slog.Error("fts.fts_listen is required")
		os.Exit(1)
	}
	ln, err := new(net.ListenConfig).Listen(context.Background(), "tcp", listen)
	if err != nil {
		slog.Error("listen failed", "addr", listen, "err", err)
		os.Exit(1)
	}
	ln, err = internalListener(cfg, ln)
	if err != nil {
		slog.Error("internal_tls config failed", "err", err)
		os.Exit(1)
	}

	// Telemetry: /healthz, /readyz, /metrics on the dedicated port (#677).
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	tel := telemetry.NewWithOptions(telemetry.Options{
		Addr:      telemetry.Addr(cfg.Telemetry.Listen),
		Lifecycle: true,
		Pprof: telemetry.PprofOptions{
			Enabled:       cfg.Telemetry.PprofEnabled,
			BlockRate:     cfg.Telemetry.PprofBlockProfileRate,
			MutexFraction: cfg.Telemetry.PprofMutexProfileFraction,
		},
	})
	if err := tel.Start(ctx); err != nil {
		slog.Error("telemetry: listen failed", "err", err)
		os.Exit(1)
	}

	slog.Info("yarilo-fts listening", "addr", listen, "telemetry", cfg.Telemetry.Listen,
		"engine", engine.Name(), "mode", fc.Mode)

	go func() {
		if err := ftsproto.Serve(ln, svc); err != nil {
			slog.Error("serve failed", "err", err)
		}
	}()
	// Ready once the listener is up and the service is serving.
	tel.SetReady(true)

	<-ctx.Done()
	tel.SetReady(false)
	slog.Info("shutting down")
	ln.Close() //nolint:errcheck
	if err := svc.Close(); err != nil {
		slog.Error("close failed", "err", err)
	}
}

// userResolver prefers the yarilo-auth master userdb (per-user storage
// identity: home, mail location, INDEX= overrides); without an address it
// falls back to the resolver's template defaults.
func userResolver(masterAddr string, resolver *mailbox.Resolver, pool *authclient.Pool) func(string) (*mailbox.UserInfo, error) {
	if masterAddr == "" {
		return func(u string) (*mailbox.UserInfo, error) {
			return resolver.UserInfo(u, "")
		}
	}
	return func(u string) (*mailbox.UserInfo, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ui, err := pool.Userdb(ctx, u)
		if err != nil {
			return nil, fmt.Errorf("fts: userdb %s: %w", u, err)
		}
		if ui == nil {
			return nil, fmt.Errorf("fts: userdb: user not found: %s", u)
		}
		return backend.ResolveUserInfo(resolver, u, ui), nil
	}
}

// A pass queues fts.fts_index_lock_wait, then reports busy for the retry
// (retry.go); the hold is renewed, not sized, as the walk grows per folder.

// lockMailbox wraps every index write in the cross-process mailbox lock
// (project rule). nil locker (locks disabled in config) runs direct.
func lockMailbox(locker locks.Locker) func(user, folder string, fn func() error) error {
	if locker == nil {
		return nil
	}
	return func(user, folder string, fn func() error) error {
		// The full-text index, not the mailbox: these are different resources
		// with different writers, and yarilo-fts is the only writer of this
		// one. Taking the mailbox key made every pass queue behind session
		// mail-index writes it does not interact with (#1004).
		key := locks.FTSKey(user, folder)
		ctx := locks.WithSite(context.Background(), "fts-index")
		t0 := time.Now()
		// Queued and renewed: one hold covers a whole-user walk, and giving
		// up on the first try failed a rescan behind a job (#1986).
		err := locks.WithLockWaiting(ctx, locker, key, locks.Owner(user, locks.NewID()),
			locktimes.Get().FTSIndexTTL, locktimes.Renew(locktimes.Get().FTSIndexTTL), locktimes.Get().FTSIndexWait, func(context.Context) error {
				ftsservice.ObserveLockWait(time.Since(t0))
				return fn()
			})
		if err != nil {
			// Either shape of "the wait limit ran out": the client reports the
			// deadline, or cuts the connection first. retry.go keys on ErrBusy.
			var be *locks.BusyError
			if errors.As(err, &be) {
				return fmt.Errorf("fts: lock %s: %w: %w", key, locks.ErrBusy, be)
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, locks.ErrBusy) {
				return fmt.Errorf("fts: lock %s: %w after %s: %s", key, locks.ErrBusy, locktimes.Get().FTSIndexWait, locks.Holder{})
			}
			return err
		}
		return nil
	}
}

// tryLockMailbox is lockMailbox without the queue: an EXPUNGE takes the user's
// index if it is free now and otherwise answers at once (#3092).
func tryLockMailbox(locker locks.Locker) func(user, folder string, fn func() error) error {
	if locker == nil {
		return nil
	}
	return func(user, folder string, fn func() error) error {
		key := locks.FTSKey(user, folder)
		ctx := locks.WithSite(context.Background(), "fts-expunge")
		err := locks.WithLock(ctx, locker, key, locks.Owner(user, locks.NewID()),
			locktimes.Get().FTSIndexTTL, locktimes.Renew(locktimes.Get().FTSIndexTTL), func(context.Context) error { return fn() })
		if errors.Is(err, locks.ErrBusy) {
			return fmt.Errorf("fts: lock %s: %w", key, err)
		}
		return err
	}
}

// busyRetryOptions sets the retry of a pass that finds its folder busy from
// fts_index_busy_retries, _retry_delay_ms and _retry_max_delay (#3064).
func busyRetryOptions(o ftsservice.Options, fc *config.FTSConfig) ftsservice.Options {
	o.BusyRetries = fc.IndexBusyRetries
	o.BusyRetryDelay = time.Duration(fc.IndexBusyRetryDelayMs) * time.Millisecond
	o.BusyRetryMaxDelay = time.Duration(fc.IndexBusyRetryMaxDelay) * time.Second
	return o
}

// dbLockOptions sets the tries of an index write the search database refuses
// as locked from fts_index_db_lock_attempts and _retry_delay_ms (#3095), and
// the reconcile wait from fts_index_reconcile_after_ms (#3120), and when an
// idle write lock is given up from fts_index_write_idle_ms (#3133).
func dbLockOptions(o ftsservice.Options, fc *config.FTSConfig) ftsservice.Options {
	o.DBLockAttempts = fc.IndexDBLockAttempts
	o.DBLockRetryDelay = time.Duration(fc.IndexDBLockRetryDelayMs) * time.Millisecond
	o.ReconcileAfter = time.Duration(fc.IndexReconcileAfterMs) * time.Millisecond
	o.WriteIdle = time.Duration(fc.IndexWriteIdleMs) * time.Millisecond
	return o
}

func buildLocker(cfg *config.Config) locks.Locker {
	lc := cfg.LocksClient
	ctx, cancel := context.WithTimeout(context.Background(), lc.StartupDeadline())
	defer cancel()
	var (
		l   locks.Locker
		err error
	)
	switch lc.Mode {
	case "embedded":
		l, err = locks.NewClientWaiting(ctx, locks.DialUnix(lc.Socket), lc.StartupWait())
	case "remote":
		if len(lc.Endpoints) == 0 {
			slog.Error("locks_client.endpoints required for remote mode")
			os.Exit(1)
		}
		if cfg.InternalTLS.Enabled {
			tlsCfg, terr := mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
			if terr != nil {
				slog.Error("locks mtls failed", "err", terr)
				os.Exit(1)
			}
			l, err = locks.NewClientWaiting(ctx, locks.DialTLS(lc.Endpoints[0], tlsCfg), lc.StartupWait())
		} else {
			l, err = locks.NewClientWaiting(ctx, locks.DialTCP(lc.Endpoints[0]), lc.StartupWait())
		}
	default:
		slog.Warn("locks not configured - fts index writes run unguarded")
		return nil
	}
	if err != nil {
		slog.Error("locks client failed", "err", err)
		os.Exit(1)
	}
	return l
}

// languagesOr returns xs unchanged when non-empty, or a single-element
// fallback slice - MultiChain always needs at least one language.
func languagesOr(xs []string, def string) []string {
	if len(xs) > 0 {
		return xs
	}
	return []string{def}
}

// personalSeparator is the hierarchy delimiter exclusion patterns are written
// in: the personal namespace's, which is the one folder names arriving at the
// autoindex hook belong to. Empty or absent means "/".
func personalSeparator(cfg *config.Config) string {
	for _, ns := range cfg.Namespaces {
		if ns.Prefix == "" && ns.Separator != "" {
			return ns.Separator
		}
	}
	return "/"
}

// internalListener puts the FTS port behind internal mTLS when it is on.
func internalListener(cfg *config.Config, ln net.Listener) (net.Listener, error) {
	if !cfg.InternalTLS.Enabled {
		mtls.WarnRolesUnchecked(mtls.ListenerFTS)
		return ln, nil
	}
	t, err := mtls.ServerConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, mtls.ListenerFTS)
	if err != nil {
		return nil, err
	}
	return tls.NewListener(ln, t), nil
}
