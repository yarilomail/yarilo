// yarilo-backend-api is the backend-plane admin HTTP API.
//
// One instance runs per backend tag (or one per standalone
// deployment). Operators reach it via the yarctl CLI's
// `backend` subtree (yarctl backend dict ..., backend folder ...,
// backend user ..., backend index ..., backend subscriptions ...,
// backend specialuse ..., backend metadata ...).
//
// Wire reference: https://doc.yarilomail.org/latest/architecture/backend_api.html
//
// Configuration: backend_api section of yarilo.yaml + storage /
// namespaces / dicts / locks_client / internal_tls sections.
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

	"github.com/yarilomail/yarilo/v2/internal/pop3"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/quota"

	loginauth "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/backend"
	"github.com/yarilomail/yarilo/v2/internal/backendapi"
	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	ftsquery "github.com/yarilomail/yarilo/v2/internal/fts/query"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbuild"
	"github.com/yarilomail/yarilo/v2/internal/telemetry"
	"github.com/yarilomail/yarilo/v2/internal/userdbinfo"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/build"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/drivers/all"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/logging"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
)

// version is set via pkg/build; kept for vet compatibility

func main() {
	logging.Setup("backend-api")

	cfgPath := os.Getenv("CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/yarilo/yarilo.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		slog.Error("config load failed", "err", err, "path", cfgPath)
		os.Exit(1)
	}
	if err := cfg.CheckRole("yarilo-backend-api"); err != nil {
		slog.Error("config validation failed", "err", err)
		os.Exit(1)
	}

	listen := cfg.BackendAPI.Listen
	if listen == "" {
		slog.Error("backend_api.listen is required")
		os.Exit(1)
	}
	slog.Info("yarilo-backend-api starting",
		"version", build.Version,
		"listen", listen,
		"internal_tls", cfg.InternalTLS.Enabled,
		"dicts", len(cfg.Dicts),
		"namespaces", len(cfg.Namespaces),
	)

	var tlsCfg *tls.Config
	if cfg.InternalTLS.Enabled {
		tlsCfg, err = mtls.ServerConfig(
			cfg.InternalTLS.Cert,
			cfg.InternalTLS.Key,
			cfg.InternalTLS.CA,
			mtls.ListenerBackendAPI,
		)
		if err != nil {
			slog.Error("internal_tls server config failed", "err", err)
			os.Exit(1)
		}
	} else {
		mtls.WarnRolesUnchecked(mtls.ListenerBackendAPI)
	}

	dicts := openDicts(cfg.Dicts)
	// user_key: none keeps user keys in the METADATA dict (MAILCRYPT §14.4).
	mailboxbuild.SetMetadataDict(cfg, dicts["metadata"])
	defer func() {
		for name, d := range dicts {
			if err := d.Close(); err != nil {
				slog.Warn("backend-api: dict close failed", "name", name, "err", err)
			}
		}
	}()

	locker, err := buildLocksClient(cfg)
	if err != nil {
		slog.Error("backend-api: locks client", "err", err)
		os.Exit(1)
	}
	mailboxbuild.SetKeyLocker(locker)
	defer func() {
		if locker != nil {
			_ = locker.Close()
		}
	}()

	resolver := &mailbox.Resolver{
		Root:         cfg.Storage.MaildirRoot,
		HomeTemplate: cfg.Storage.MailHome,
		// The admin API resolves the same folders the session servers do, so
		// it has to escape the same way or it addresses different paths.
		DefaultStorageEscapeChar: cfg.Storage.MailboxListStorageEscapeChar,
		DefaultSkipNFCNormalize:  !cfg.Storage.MailboxListNormalizeNamesToNFC,
	}
	if resolver.Root == "" {
		resolver.Root = "/var/mail/vhosts"
	}
	if resolver.HomeTemplate == "" {
		resolver.HomeTemplate = "%d/%n"
	}

	mb := mailboxbuild.ByDriver(cfg.Storage.MailDriver, cfg.Storage, locker)
	idx := buildIndex(cfg.Storage, locker)

	var wardenTLS *tls.Config
	if cfg.InternalTLS.Enabled && cfg.WardenService.ClientAddr() != "" {
		wardenTLS, err = mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
		if err != nil {
			slog.Error("backend-api: warden mtls client config failed", "err", err)
			os.Exit(1)
		}
	}

	// Dial yarilo-auth's master-protocol listener when configured.
	// Empty AuthMasterAddr keeps the legacy single-binary / smoke
	// flow alive - handleUserInfo skips userdb enrichment and
	// /api/backend/user/iterate returns 503.
	var authcl *authclient.Client
	if cfg.BackendAPI.AuthMasterAddr != "" {
		var authTLS *tls.Config
		if cfg.InternalTLS.Enabled {
			authTLS, err = mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
			if err != nil {
				slog.Error("backend-api: auth mtls client config failed", "err", err)
				os.Exit(1)
			}
		}
		authcl, err = authclient.DialWaiting(context.Background(), cfg.BackendAPI.AuthMasterAddr, authTLS, cfg.AuthService.StartupWait(), authclient.SettingsFrom(cfg.AuthClient))
		if err != nil {
			slog.Error("backend-api: authclient dial",
				"addr", cfg.BackendAPI.AuthMasterAddr, "err", err)
			os.Exit(1)
		}
		defer func() { _ = authcl.Close() }()
		slog.Info("backend-api: authclient connected", "addr", cfg.BackendAPI.AuthMasterAddr)
	}

	// The auth service's client listener, for the password tests: they run
	// the way a login does. Dialled on first use, so an auth pod of an older
	// release, which refuses backend-api there, does not hold backend-api down
	// during a rollout. Without the master listener those routes answer 503.
	var loginAuth backendapi.LoginAuth
	if addr := cfg.AuthService.ClientAddr(); addr != "" && cfg.BackendAPI.AuthMasterAddr != "" {
		var loginTLS *tls.Config
		if cfg.InternalTLS.Enabled {
			loginTLS, err = mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
			if err != nil {
				slog.Error("backend-api: auth client-listener mtls config failed", "err", err)
				os.Exit(1)
			}
		}
		lazy := backendapi.NewLazyLoginAuth(func() (*loginauth.Client, error) {
			return loginauth.Dial(addr, loginTLS, loginauth.OptionsFrom(cfg.AuthClient))
		})
		defer func() { _ = lazy.Close() }()
		loginAuth = lazy
	}

	var ftsClient ftsproto.Client
	var ftsChain *language.MultiChain
	if cfg.FTS.Enabled && cfg.FTS.Mode == "remote" && cfg.FTS.Addr != "" {
		var ftsTLS *tls.Config
		if cfg.InternalTLS.Enabled {
			ftsTLS, err = mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
			if err != nil {
				slog.Error("backend-api: fts mtls client config failed", "err", err)
				os.Exit(1)
			}
		}
		ftsClient = ftsproto.NewPool(cfg.FTS.Addr, ftsTLS, cfg.FTS.MaxConns, 10*time.Second)
		defer ftsClient.Close() //nolint:errcheck
		if ftsChain, err = ftsquery.NewChain(cfg.FTS); err != nil {
			slog.Error("backend-api: fts language chain", "err", err)
			os.Exit(1)
		}
	}
	// The same assembler as the session servers: a virtual namespace here draws
	// on the same personal mail and search as there (#1805).
	nsOverrides, err := backend.BuildNamespaceMailboxes(cfg.Namespaces, cfg.Storage.MailDriver, cfg.Storage, locker, backend.VirtualDeps{
		Mailbox: mb, Index: idx, Search: backend.SearchOptions(cfg, ftsClient, ftsChain), MetadataDict: dicts["metadata"],
		ACL: cfg.ACL, SharedDict: dicts[cfg.ACL.SharedDict], OwnerLookup: ownerLookup(authcl, resolver),
		Base: backend.DeploymentBase(resolver),
	})
	if err != nil {
		slog.Error("backend-api: namespace mailbox wiring", "err", err)
		os.Exit(1)
	}

	// A request about a user runs on the pod the director keeps them on; the
	// registration's director and pool say where, and none means standalone.
	var peerTLS *tls.Config
	if cfg.InternalTLS.Enabled {
		peerTLS, err = mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
		if err != nil {
			slog.Error("backend-api: peer tls", "err", err)
			os.Exit(1)
		}
	}
	_, peerPort, _ := net.SplitHostPort(listen)
	router := backendapi.NewDirectorRouter(cfg.BackendRegister.DirectorAddr, cfg.BackendRegister.Tag, peerTLS,
		time.Duration(cfg.DirectorService.PeerDialTimeout)*time.Second)

	apiToken, apiNets, err := cfg.BackendAPI.Gate()
	if err != nil {
		slog.Error("backend-api refuses to start", "err", err)
		os.Exit(1)
	}
	saveCfg, welcomeTexts, closeSave, err := writeWiring(cfg, ftsClient)
	if err != nil {
		slog.Error("backend-api: quota services or welcome text", "err", err)
		os.Exit(1)
	}
	defer closeSave()
	sieveStore, err := backend.BuildScriptStore(cfg, locker)
	if err != nil {
		slog.Error("backend-api: sieve script store", "err", err)
		os.Exit(1)
	}
	srv := backendapi.New(backendapi.Options{
		Addr:               listen,
		TLSConfig:          tlsCfg,
		Token:              apiToken,
		AllowedNets:        apiNets,
		Dicts:              dicts,
		Mailbox:            mb,
		Index:              idx,
		Resolver:           resolver,
		NamespaceMailboxes: nsOverrides,
		Namespaces:         cfg.Namespaces,
		Locker:             locker,
		Sieve:              sieve.RulesFrom(cfg.Sieve, sieveStore),
		SpecialUseDefaults: cfg.Protocol.IMAP.SpecialUseDefaults,
		MetadataDict:       dicts["metadata"],
		QuotaDict:          dicts["quota"],
		SharedDict:         dicts[cfg.ACL.SharedDict],
		QuotaCloneDicts:    cfg.Quota.CloneDicts,
		WardenAddr:         cfg.WardenService.ClientAddr(),
		WardenTLS:          wardenTLS,
		WardenDialTimeout:  time.Duration(cfg.WardenService.ClientDialTimeout) * time.Second,
		PodIP:              os.Getenv("POD_IP"),
		Router:             router,
		PeerTLS:            peerTLS,
		PeerPort:           peerPort,
		AuthClient:         authcl,
		LoginAuth:          loginAuth,
		MailboxByDriver: func(driver string) mailbox.MailboxBackend {
			return mailboxbuild.ByDriver(driver, cfg.Storage, locker)
		},
		FTSClient: ftsClient,
		FTSChain:  ftsChain,
		Search:    backend.SearchOptions(cfg, ftsClient, ftsChain),
		POP3UIDL: pop3.UIDLSettings{
			Format: cfg.Protocol.POP3.UIDLFormat, ReuseXUIDL: cfg.Protocol.POP3.ReuseXUIDL,
			Duplicates: cfg.Protocol.POP3.UIDLDuplicates, Save: cfg.Protocol.POP3.SaveUIDL,
		},
		Crypt:   mailboxbuild.CryptLayer(cfg.Storage),
		Save:    saveCfg,
		Welcome: welcomeTexts,
		// The namespaces' rules ride in Namespaces; this is their commit size.
		AutoexpungeBatch:     cfg.Storage.AutoexpungeBatch,
		AutoexpungeStampSkew: time.Duration(cfg.Storage.AutoexpungeRenameStampSkew) * time.Second,
	})

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// The admin API's own counters live in this process: what an admin command
	// moved is unreadable from another container's registry (#1999).
	runTelemetry(cfg.Telemetry)

	// The readers of a folder's first key under user_key: password
	// (MAILCRYPT §14.7).
	if err := mailboxbuild.SetShareReaders(cfg.ACL, srv.CryptRoot); err != nil {
		slog.Error("acl.global", "err", err)
		os.Exit(1)
	}
	if err := srv.Serve(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("backend-api: serve failed", "err", err)
		os.Exit(1)
	}
	slog.Info("yarilo-backend-api stopped")
}

func openDicts(specs map[string]config.DictConfig) map[string]dict.Dict {
	out := map[string]dict.Dict{}
	for name, dc := range specs {
		if dc.Driver == "" {
			slog.Warn("backend-api: skipping dict with empty driver", "name", name)
			continue
		}
		d, err := dict.Open(dict.Config{Driver: dc.Driver, Settings: dc.Settings})
		if err != nil {
			slog.Error("backend-api: open dict failed", "name", name, "driver", dc.Driver, "err", err)
			os.Exit(1)
		}
		out[name] = d
		slog.Info("backend-api: opened dict", "name", name, "driver", dc.Driver)
	}
	return out
}

func buildLocksClient(cfg *config.Config) (locks.Locker, error) {
	lc := cfg.LocksClient
	// The deadline has to cover the startup wait as well as one dial: a 10s
	// context would cancel the wait at 10s and report a timeout instead of the
	// service still being absent.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second+lc.StartupWait())
	defer cancel()
	switch lc.Mode {
	case "":
		return nil, nil
	case "embedded":
		if lc.Socket == "" {
			return nil, fmt.Errorf("locks_client.socket required for embedded mode")
		}
		return locks.NewClientWaiting(ctx, locks.DialUnix(lc.Socket), lc.StartupWait())
	case "remote":
		if len(lc.Endpoints) == 0 {
			return nil, fmt.Errorf("locks_client.endpoints must have at least one entry for remote mode")
		}
		if cfg.InternalTLS.Enabled {
			tlsCfg, err := mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
			if err != nil {
				return nil, fmt.Errorf("locks_client mtls: %w", err)
			}
			return locks.NewClientWaiting(ctx, locks.DialTLS(lc.Endpoints[0], tlsCfg), lc.StartupWait())
		}
		return locks.NewClientWaiting(ctx, locks.DialTCP(lc.Endpoints[0]), lc.StartupWait())
	default:
		return nil, fmt.Errorf("locks_client: unknown mode %q", lc.Mode)
	}
}

// runTelemetry serves /healthz, /readyz and /metrics beside the admin API.
func runTelemetry(cfg config.TelemetryConfig) *telemetry.Server {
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
	return tel
}

// buildIndex takes the index options every other binary takes: the admin API
// writes the same folders, under the same locks, durability and thresholds.
func buildIndex(sc config.StorageConfig, locker locks.Locker) *file.Backend {
	backend.SetWalkBudget(sc)
	return file.New(backend.IndexOptions(sc, locker)...)
}

// ownerLookup resolves an owner's storage identity through the userdb, as an
// admin request for that owner does; nil without an auth client.
func ownerLookup(authcl *authclient.Client, resolver *mailbox.Resolver) func(context.Context, string) (*mailbox.UserInfo, error) {
	if authcl == nil {
		return nil
	}
	return func(ctx context.Context, owner string) (*mailbox.UserInfo, error) {
		pui, err := authcl.Userdb(ctx, owner)
		if err != nil || pui == nil {
			return nil, fmt.Errorf("backend-api: owner %q not found: %w", owner, err)
		}
		ui, err := resolver.UserInfo(owner, pui.Home)
		if err != nil {
			return nil, err
		}
		userdbinfo.Apply(ui, pui, owner)
		return ui, nil
	}
}

// writeWiring is saveConfig's wiring and the welcome texts, whose default is
// checked here at start; every call reads the files.
func writeWiring(cfg *config.Config, ftsClient ftsproto.Client) (mailops.Config, *welcome.Texts, func(), error) {
	texts, err := welcome.New(cfg.Welcome.MessageFile)
	if err != nil {
		return mailops.Config{}, nil, func() {}, err
	}
	save, closeSave, err := saveConfig(cfg, ftsClient)
	return save, texts, closeSave, err
}

// saveConfig is message/save's wiring, as a delivery has it: the quota
// services and the thread recorder the backend builds, and the FTS hook. The
// returned func flushes the quota clone.
func saveConfig(cfg *config.Config, ftsClient ftsproto.Client) (mailops.Config, func(), error) {
	warner, clone, err := backend.QuotaServices(cfg)
	if err != nil {
		return mailops.Config{}, func() {}, err
	}
	var recorder *threads.Recorder
	if cfg.Threading.Enabled {
		recorder = threads.NewRecorder(threads.NewCache(cfg.Threading.CacheIdle(),
			threads.WithTailSize(cfg.Threading.ThreadingTailSize), threads.WithMaxThread(cfg.Threading.ThreadingMaxThread)))
	}
	return mailops.Config{
		FTS:          ftsClient,
		FTSAutoindex: cfg.FTS.Autoindex,
		FTSMaxRecent: cfg.FTS.AutoindexMaxRecentMsgs,
		Quota: mailops.QuotaConfig{
			Engine:   cfg.Quota.Enabled,
			Policy:   cfg.Quota.QuotaPolicy(),
			MailSize: quota.ParseSize(cfg.Quota.MailSize),
			Warner:   warner,
			Clone:    clone,
		},
		Threads: recorder,
	}, clone.Close, nil
}
