// Package backend wires all server components for the backend (or single) mode.
package backend

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/dict/proxy"

	authrelay "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/connlimit"
	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	ftsquery "github.com/yarilomail/yarilo/v2/internal/fts/query"
	imapsvr "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/lmtp"
	mssvr "github.com/yarilomail/yarilo/v2/internal/managesieve"
	pop3svr "github.com/yarilomail/yarilo/v2/internal/pop3"
	"github.com/yarilomail/yarilo/v2/internal/quotawarn"
	"github.com/yarilomail/yarilo/v2/internal/readyfile"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/internal/stopaccept"
	"github.com/yarilomail/yarilo/v2/internal/storage/autoexpunge"
	"github.com/yarilomail/yarilo/v2/internal/storage/folderstamp"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/virtual"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbuild"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/internal/storage/virtualsrc"
	submsvr "github.com/yarilomail/yarilo/v2/internal/submission"
	submproxy "github.com/yarilomail/yarilo/v2/internal/submission/proxy"
	"github.com/yarilomail/yarilo/v2/internal/telemetry"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	authclient "github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	filedict "github.com/yarilomail/yarilo/v2/pkg/dict/file"
	"github.com/yarilomail/yarilo/v2/pkg/filelock"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// Server is the yarilo backend (or single-node) server.
type Server struct {
	cfg         *config.Config
	telem       *telemetry.Server
	imap        *imapsvr.Server // nil if neither IMAP nor IMAPS is active
	pop3        *pop3svr.Server // nil if neither POP3 nor POP3S is active
	submission  *submsvr.Server // nil if no Submission/Submissions is active
	lmtp        *lmtp.Server    // nil if LMTP not configured
	managesieve *mssvr.Server   // nil if ManageSieve not configured
	locker      locks.Locker    // cross-process write coordinator; nil = disabled
	quotaClone  *quota.Clone    // usage mirror; flushed on Close
	// index is the folder index every protocol of this process shares; LMTP
	// keeps a user's open between deliveries (#2766).
	index *file.Backend

	// Per-protocol TLS configs, kept so each Run* binds its listener before
	// reporting readiness. New cannot bind: the co-located pod runs one
	// protocol per container off a single config.
	submissionTLS *tls.Config
}

// Close releases backend resources. Session binaries should defer Close after
// backend.New for clean lock and dict release.
func (s *Server) Close() error {
	// The mirror first: it holds values no session is left to flush, and the
	// locks client may be what its writes travel through.
	s.quotaClone.Close()
	if s.locker != nil {
		return s.locker.Close()
	}
	return nil
}

// startReadyFile publishes this protocol's readiness into the shared pod
// directory: the file's mtime is bumped only while telemetry reports ready,
// so the yarilo-backend-reg sidecar gates the pod heartbeat on it. No-op when
// backend_register.readiness_dir is unset.
func (s *Server) startReadyFile(ctx context.Context, proto string) {
	reg := s.cfg.BackendRegister
	ready := func() bool { return s.telem != nil && s.telem.IsReady() }
	go readyfile.Touch(ctx, reg.ReadinessDir, proto, time.Duration(reg.ReadinessTouchInterval)*time.Second, ready)
}

// internalClientTLS is the client side of internal_tls, for the dict and FTS services.
func internalClientTLS(cfg *config.Config) (*tls.Config, error) {
	if !cfg.InternalTLS.Enabled {
		return nil, nil
	}
	t, err := mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA,
		cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
	if err != nil {
		return nil, fmt.Errorf("backend: internal mtls client: %w", err)
	}
	return t, nil
}

func dictConns(cfg *config.Config) int { return cfg.DictService.DictMaxConns }

// ErrNoDictService names the key a session process needs to reach a configured
// dict: it links no engine, so there is nothing to open in-process (#1733).
var ErrNoDictService = errors.New("dict_service.dict_addr is required: sessions reach their dicts through yarilo-dict")

// New creates and wires all components according to cfg.
func New(cfg *config.Config) (*Server, error) {
	// ---- storage ----
	if cfg.Storage.MaildirRoot == "" {
		cfg.Storage.MaildirRoot = "/var/mail/vhosts"
	}
	if cfg.Storage.MailHome == "" {
		cfg.Storage.MailHome = "%d/%u"
	}
	resolver := &mailbox.Resolver{
		Root:                     cfg.Storage.MaildirRoot,
		HomeTemplate:             cfg.Storage.MailHome,
		DefaultVolatileDir:       cfg.Storage.MailVolatilePath,
		DefaultIndexDir:          cfg.Storage.MailIndexPath,
		DefaultControlDir:        cfg.Storage.MailControlPath,
		DefaultAltDir:            cfg.Storage.MailAltPath,
		DefaultMailPath:          cfg.Storage.MailPath,
		DefaultSeparator:         personalSeparator(cfg.Namespaces),
		DefaultStorageEscapeChar: cfg.Storage.MailboxListStorageEscapeChar,
		DefaultSkipNFCNormalize:  !cfg.Storage.MailboxListNormalizeNamesToNFC,
	}
	locker, err := buildLocksClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("backend: locks_client: %w", err)
	}
	mailboxbuild.SetKeyLocker(locker)
	mbox := buildMailbox(cfg.Storage, locker)

	// ---- dicts ----
	metadataDict, err := buildDict(cfg, "metadata")
	if err != nil {
		return nil, fmt.Errorf("backend: dicts.metadata: %w", err)
	}
	// user_key: none keeps user keys in it (MAILCRYPT §14.4).
	mailboxbuild.SetMetadataDict(cfg, metadataDict)
	// Owner-discovery registry (#1168); empty name resolves to nil = disabled.
	sharedDict, err := buildDict(cfg, cfg.ACL.SharedDict)
	if err != nil {
		return nil, fmt.Errorf("backend: dicts.%s (acl_shared_dict): %w", cfg.ACL.SharedDict, err)
	}
	// quota data goes to dicts only via the quota_clone mirror; enforcement
	// reads the index
	idx := file.New(IndexOptions(cfg.Storage, locker)...)
	SetWalkBudget(cfg.Storage)

	quotaWarner, quotaClone, err := QuotaServices(cfg)
	if err != nil {
		return nil, err
	}

	ftsClient, ftsChain, err := BuildFTS(cfg)
	if err != nil {
		return nil, err
	}
	// ---- connection limiters, one per protocol as warden counts them (#2457) ----
	imapConnLimiter := connlimit.New(cfg.MaxUserIPConnections("imap"))
	pop3ConnLimiter := connlimit.New(cfg.MaxUserIPConnections("pop3"))

	// ---- HAProxy shared nets ----
	haproxyNets := parseCIDRs(cfg.General.HAProxy.HAProxyTrustedNetworks)
	haproxyTimeout := time.Duration(cfg.General.HAProxy.Timeout) * time.Second
	// One fold cache for the process, shared by every protocol that touches
	// threading: the delivery that writes it and the reads that answer from
	// it. A second cache would fold the same account twice and, worse, let a
	// reader answer from a state the writer had already moved past.
	//
	// Nil when threading is off, which leaves every account behaving exactly
	// as it does today: one message, one conversation.
	var threadCache *threads.Cache
	var threadRecorder *threads.Recorder
	if cfg.Threading.Enabled {
		threadCache = threads.NewCache(cfg.Threading.CacheIdle(),
			threads.WithTailSize(cfg.Threading.ThreadingTailSize), threads.WithMaxThread(cfg.Threading.ThreadingMaxThread))
		threadRecorder = threads.NewRecorder(threadCache)
	}

	authAddr := cfg.AuthService.ClientAddr()
	masterAddr := cfg.AuthService.MasterAddr
	var authTLS *tls.Config
	if cfg.InternalTLS.Enabled {
		t, err := mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
		if err != nil {
			return nil, fmt.Errorf("backend: auth_service mtls: %w", err)
		}
		authTLS = t
	}

	// The readers of a folder's first key under user_key: password, for
	// every writer of this process, deliveries included (MAILCRYPT §14.7).
	if err := mailboxbuild.SetShareReaders(cfg.ACL, mailboxbuild.RootsVia(ownerUserdbLookup(masterAddr, authTLS, authclient.SettingsFrom(cfg.AuthClient), resolver), mbox)); err != nil {
		return nil, fmt.Errorf("backend: acl.global: %w", err)
	}

	// Per-namespace backends; a virtual one draws on the mail, index, search
	// and owner lookup built above, so it is assembled after them.
	nsMailboxes, err := BuildNamespaceMailboxes(cfg.Namespaces, cfg.Storage.MailDriver, cfg.Storage, locker, VirtualDeps{
		Mailbox: mbox, Index: idx, Search: SearchOptions(cfg, ftsClient, ftsChain, "virtual"), MetadataDict: metadataDict,
		ACL: cfg.ACL, SharedDict: sharedDict, OwnerLookup: ownerUserdbLookup(masterAddr, authTLS, authclient.SettingsFrom(cfg.AuthClient), resolver),
		Base: DeploymentBase(resolver),
	})
	if err != nil {
		return nil, fmt.Errorf("backend: namespace mailboxes: %w", err)
	}

	// One relay per process, as the mechanism list travels in its handshake (#1733);
	// the startup wait keeps a container starting while auth rolls from exiting (#3016).
	if authAddr == "" {
		return nil, fmt.Errorf("backend: %w", authrelay.ErrNoAuthService)
	}
	authRelay, err := authrelay.DialWaiting(context.Background(), authAddr, authTLS, cfg.AuthService.StartupWait(), authrelay.OptionsFrom(cfg.AuthClient))
	if err != nil {
		return nil, fmt.Errorf("backend: auth relay: %w", err)
	}

	// One master-protocol pool for the whole process, shared by every
	// protocol's session handshake. Each handshake resolves the user's storage
	// identity, and it used to dial for it: 2.6ms of connection for 0.3ms of
	// lookup, on every session (#1419).
	var masterPool *authclient.Pool
	if masterAddr != "" {
		masterPool = authclient.NewPool(masterAddr, authTLS,
			cfg.AuthClient.PoolSize, cfg.AuthClient.PoolIdleTimeout(), authclient.SettingsFrom(cfg.AuthClient))
	}
	// data path from login to backend, one config per port: each accepts only its own login proxy.
	preambleListeners := []mtls.Listener{mtls.ListenerIMAPBackend, mtls.ListenerPOP3Backend,
		mtls.ListenerSubmitBackend, mtls.ListenerLMTPBackend, mtls.ListenerSieveBackend}
	preambleTLS := map[mtls.Listener]*tls.Config{}
	if !cfg.InternalTLS.Enabled {
		mtls.WarnRolesUnchecked(preambleListeners...)
	}
	for _, l := range preambleListeners {
		if !cfg.InternalTLS.Enabled {
			break
		}
		t, err := mtls.ServerConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, l)
		if err != nil {
			return nil, fmt.Errorf("backend: internal_tls server: %w", err)
		}
		preambleTLS[l] = t
	}

	// ---- sieve ----
	svcs := cfg.Services
	var sieveEngine *sieve.Engine
	sieveDict, err := buildDict(cfg, cfg.Sieve.ScriptsDictName)
	if err != nil {
		return nil, fmt.Errorf("backend: sieve dict: %w", err)
	}
	// Dict for the Sieve duplicate test (RFC 7352). driver=redis makes the
	// dedup window cross-pod; absent/memory keeps it per-process.
	dupDict, err := buildDict(cfg, "sieve_duplicate")
	if err != nil {
		return nil, fmt.Errorf("backend: sieve duplicate dict: %w", err)
	}
	if sieveRuns(cfg) {
		sieveEngine = sieve.New(cfg.Sieve, locker, sieveDict, dupDict)
	}

	// ---- IMAP ----
	// A backend has one plain listener per protocol; client TLS ends at the
	// login proxy (#2415).
	var submissionTLS *tls.Config
	var imapServer *imapsvr.Server
	if svcs.IMAP.Active() {
		primary := svcs.IMAP
		p := cfg.Protocol.IMAP
		storageCfg := cfg.Storage
		aclGlobal, err := acl.NewGlobal(cfg.ACL.Global)
		if err != nil {
			return nil, fmt.Errorf("backend: acl global: %w", err)
		}
		imapWorkarounds, unknownWorkarounds := imapsvr.ParseIMAPWorkarounds(p.ClientWorkarounds)
		if len(unknownWorkarounds) > 0 {
			// Accepted and inert is the shape an operator cannot see: the
			// behaviour they were working around simply continues, with the
			// setting that was meant to fix it sitting in the file.
			slog.Warn("imap: unknown client workarounds ignored",
				"values", unknownWorkarounds, "known", imapsvr.KnownWorkarounds())
		}
		metadataNets, err := imapMetadataNetworks(cfg)
		if err != nil {
			return nil, err
		}
		imapServer = imapsvr.New(imapsvr.Options{
			AddrPlain: listenAddr(svcs.IMAP),
			Mailbox:   mbox,
			MailboxByDriver: func(driver string) mailbox.MailboxBackend {
				return buildMailboxByDriver(driver, storageCfg, locker)
			},
			Index:                  idx,
			Resolver:               resolver,
			UserdbLookup:           ownerUserdbLookup(masterAddr, authTLS, authclient.SettingsFrom(cfg.AuthClient), resolver),
			Threads:                threadCache,
			AuthRelay:              authRelay,
			Mechanisms:             cfg.Auth.Mechanisms,
			ProxyProtocol:          primary.HAProxy,
			HAProxyTimeout:         haproxyTimeout,
			HAProxyTrustedNets:     haproxyNets,
			AuthAddr:               authAddr,
			AuthTLS:                authTLS,
			AuthClient:             authrelay.OptionsFrom(cfg.AuthClient),
			PreambleTLS:            preambleTLS[mtls.ListenerIMAPBackend],
			PreambleReadTimeout:    time.Duration(cfg.Login.PreambleReadTimeout) * time.Second,
			MasterAddr:             masterAddr,
			MasterPool:             masterPool,
			MasterTLS:              authTLS,
			MasterClient:           authclient.SettingsFrom(cfg.AuthClient),
			IdleNotifyInterval:     time.Duration(p.IdleNotifyInterval) * time.Second,
			ResumeStateMaxSize:     p.ResumeStateMaxSize,
			SharedACLLookupTimeout: time.Duration(p.SharedACLLookupTimeout) * time.Second,
			MaxLineLength:          p.MaxLineLength,
			ConnLimit:              imapConnLimiter,
			// warden push of the SELECTed mailbox, used by `yarctl who`
			WardenAddr:            cfg.WardenService.ClientAddr(),
			WardenEventQueue:      cfg.WardenService.EventQueueSize,
			WardenTLS:             authTLS,
			IDSend:                p.IDSend,
			LoginGreeting:         p.LoginGreeting,
			LogoutFormat:          p.LogoutFormat,
			ClientWorkarounds:     imapWorkarounds,
			Locker:                locker,
			SpecialUseDefaults:    p.SpecialUseDefaults,
			MetadataDict:          metadataDict,
			MetadataOffForClients: !cfg.Protocol.IMAP.IMAPMetadata,
			MetadataNetworks:      metadataNets,
			SharedDict:            sharedDict,
			SieveEngine:           sieveEngine,
			IMAPQuota:             cfg.Protocol.IMAP.IMAPQuota,
			CompressDeflate:       cfg.Protocol.IMAP.CompressDeflate,
			DboxReactiveRebuild:   cfg.Storage.DboxReactiveRebuild,
			QuotaEngine:           cfg.Quota.Enabled,
			QuotaName:             cfg.Quota.Name,
			QuotaExceededMessage:  cfg.Quota.ExceededMessage,
			QuotaMailSize:         quota.ParseSize(cfg.Quota.MailSize),
			QuotaPolicy:           cfg.Quota.QuotaPolicy(),
			QuotaWarner:           quotaWarner,
			QuotaClone:            quotaClone,
			AutoexpungeBatch:      cfg.Storage.AutoexpungeBatch,
			AutoexpungeStampSkew:  time.Duration(cfg.Storage.AutoexpungeRenameStampSkew) * time.Second,
			FTS:                   imapFTSOptions(cfg, ftsClient, ftsChain),
			ACLEnabled:            cfg.ACL.Enabled,
			ACLDefaultsFromInbox:  cfg.ACL.DefaultsFromInbox,
			ACLCacheTTL:           time.Duration(cfg.ACL.CacheTTL) * time.Second,
			ACLGlobal:             aclGlobal,
			ACLGlobalsOnly:        cfg.ACL.GlobalsOnly,
			Namespaces:            buildNamespaces(cfg.Namespaces),
			NamespaceMailboxes:    nsMailboxes,
			FailureDelay:          time.Duration(cfg.Auth.FailureDelaySeconds) * time.Second,
		})
	}

	// ---- POP3 ----
	var pop3Server *pop3svr.Server
	if svcs.POP3.Active() {
		primary := svcs.POP3
		p := cfg.Protocol.POP3
		pop3Server = pop3svr.New(pop3svr.Options{
			AddrPlain: listenAddr(svcs.POP3),
			Mailbox:   mbox,
			MailboxByDriver: func(driver string) mailbox.MailboxBackend {
				return buildMailboxByDriver(driver, cfg.Storage, locker)
			},
			Index:               idx,
			Resolver:            resolver,
			AuthRelay:           authRelay,
			Mechanisms:          cfg.Auth.Mechanisms,
			ProxyProtocol:       primary.HAProxy,
			HAProxyTimeout:      haproxyTimeout,
			HAProxyTrustedNets:  haproxyNets,
			AuthAddr:            authAddr,
			AuthTLS:             authTLS,
			AuthClient:          authrelay.OptionsFrom(cfg.AuthClient),
			PreambleTLS:         preambleTLS[mtls.ListenerPOP3Backend],
			PreambleReadTimeout: time.Duration(cfg.Login.PreambleReadTimeout) * time.Second,
			MasterAddr:          masterAddr,
			MasterPool:          masterPool,
			MasterTLS:           authTLS,
			MasterClient:        authclient.SettingsFrom(cfg.AuthClient),
			NoFlagUpdates:       p.NoFlagUpdates,
			ReuseXUIDL:          p.ReuseXUIDL,
			UIDLFormat:          p.UIDLFormat,
			UIDLDuplicates:      p.UIDLDuplicates,
			EnableLast:          p.EnableLast,
			DeleteType:          p.DeleteType,
			DeletedFlag:         p.DeletedFlag,
			SaveUIDL:            p.SaveUIDL,
			LockSession:         p.LockSession,
			ResumeStateMaxSize:  p.ResumeStateMaxSize,
			IdleTimeout:         time.Duration(p.IdleTimeout) * time.Second,
			MaxBadCommands:      p.MaxBadCommands,
			ConnLimit:           pop3ConnLimiter,
			Locker:              locker,
			FailureDelay:        time.Duration(cfg.Auth.FailureDelaySeconds) * time.Second,

			DboxReactiveRebuild: cfg.Storage.DboxReactiveRebuild,

			FTSClient:    ftsClient,
			FTSAutoindex: cfg.FTS.Autoindex,
			FTSMaxRecent: cfg.FTS.AutoindexMaxRecentMsgs,
			QuotaEngine:  cfg.Quota.Enabled,
			QuotaPolicy:  cfg.Quota.QuotaPolicy(),
			QuotaWarner:  quotaWarner,
			QuotaClone:   quotaClone,
			// The personal namespace's rules: a POP3 session sees its INBOX
			// and nothing else, and its end runs them all.
			Autoexpunge:          autoexpunge.Rules(cfg.PersonalAutoMailboxes()),
			AutoexpungeBatch:     cfg.Storage.AutoexpungeBatch,
			AutoexpungeStampSkew: time.Duration(cfg.Storage.AutoexpungeRenameStampSkew) * time.Second,
		})
	}

	// ---- SMTP submission ----
	var smtpServer *submsvr.Server
	if svcs.Submission.Active() {
		primary := svcs.Submission

		var submissionProxy *submproxy.Submission
		if cfg.Protocol.Submission.Relay.Host != "" {
			submissionProxy = submproxy.New(cfg.Protocol.Submission.Relay, cfg.SubmissionHostname())
		}

		if primary.SSLMode != "no" && primary.SSLMode != "" {
			t, err := buildTLS(cfg, primary, alpnSMTP)
			if err != nil {
				return nil, fmt.Errorf("backend: submission TLS: %w", err)
			}
			submissionTLS = t
		}

		smtpServer = submsvr.New(submsvr.Options{
			HAProxy:             primary.HAProxy,
			HAProxyTimeout:      haproxyTimeout,
			HAProxyNets:         haproxyNets,
			AuthAddr:            authAddr,
			AuthTLS:             authTLS,
			AuthClient:          authrelay.OptionsFrom(cfg.AuthClient),
			PreambleTLS:         preambleTLS[mtls.ListenerSubmitBackend],
			PreambleReadTimeout: time.Duration(cfg.Login.PreambleReadTimeout) * time.Second,
			TLSConfig:           submissionTLS,
			Config:              cfg.Protocol.Submission,
			AuthRelay:           authRelay,
			Mechanisms:          cfg.Auth.Mechanisms,
			Proxy:               submissionProxy,
			FailureDelay:        time.Duration(cfg.Auth.FailureDelaySeconds) * time.Second,
		})
	}

	// ---- LMTP ----
	var lmtpServer *lmtp.Server
	if svcs.LMTP.Active() {
		var lmtpTLS *tls.Config
		if svcs.LMTP.SSLMode == "starttls" {
			t, err := buildTLS(cfg, svcs.LMTP)
			if err != nil {
				return nil, fmt.Errorf("backend: LMTP STARTTLS: %w", err)
			}
			lmtpTLS = t
		}
		lmtpStorageCfg := cfg.Storage
		lmtpACLGlobal, err := acl.NewGlobal(cfg.ACL.Global)
		if err != nil {
			return nil, fmt.Errorf("backend: lmtp acl global: %w", err)
		}
		lmtpOpts := lmtp.Options{
			// The installation's name, not submission's. It reached the LHLO
			// banner, the Received header and the synthesised Message-ID
			// through protocol.submission.hostname, which is a submission
			// setting and is empty on a deployment that does not use it
			// (#1506).
			Hostname:             cfg.Hostname,
			Config:               cfg.Protocol.LMTP,
			Mailbox:              mbox,
			Index:                idx,
			Resolver:             resolver,
			TLSConfig:            lmtpTLS,
			Locker:               locker,
			QuotaEngine:          cfg.Quota.Enabled,
			QuotaExceededMessage: cfg.Quota.ExceededMessage,
			QuotaMailSize:        quota.ParseSize(cfg.Quota.MailSize),
			QuotaPolicy:          cfg.Quota.QuotaPolicy(),
			QuotaWarner:          quotaWarner,
			QuotaClone:           quotaClone,
			AutoexpungeBatch:     cfg.Storage.AutoexpungeBatch,
			AutoexpungeStampSkew: time.Duration(cfg.Storage.AutoexpungeRenameStampSkew) * time.Second,
			Threads:              threadRecorder,
			FTSClient:            ftsClient,
			FTSAutoindex:         cfg.FTS.Autoindex,
			FTSMaxRecent:         cfg.FTS.AutoindexMaxRecentMsgs,
			MetadataDict:         metadataDict,
			AuthAddr:             authAddr,
			AuthTLS:              authTLS,
			AuthClient:           authrelay.OptionsFrom(cfg.AuthClient),
			PreambleTLS:          preambleTLS[mtls.ListenerLMTPBackend],
			PreambleReadTimeout:  time.Duration(cfg.Login.PreambleReadTimeout) * time.Second,
			SieveEngine:          sieveEngine,
			Namespaces:           cfg.Namespaces,
			NamespaceMailboxes:   nsMailboxes,
			ACLEnabled:           cfg.ACL.Enabled,
			ACLGlobal:            lmtpACLGlobal,
			ACLGlobalsOnly:       cfg.ACL.GlobalsOnly,
			ACLDefaultsFromInbox: cfg.ACL.DefaultsFromInbox,
			ACLCacheTTL:          time.Duration(cfg.ACL.CacheTTL) * time.Second,
			MailboxByDriver: func(driver string) mailbox.MailboxBackend {
				return buildMailboxByDriver(driver, lmtpStorageCfg, locker)
			},
		}
		if addr := cfg.AuthService.MasterAddr; addr != "" {
			lmtpResolver := lmtpOpts.Resolver
			if lmtpResolver == nil {
				lmtpResolver = &mailbox.Resolver{}
			}
			// dial the auth-master lazily over internal mTLS; see lazyUserdbLookup
			// A delivery names itself: a userdb rule on lmtp refuses it (#2227).
			lmtpOpts.UserdbLookup = lazyUserdbLookup(addr, "lmtp",
				func() (*authclient.Client, error) {
					return authclient.Dial(addr, authTLS, authclient.SettingsFrom(cfg.AuthClient))
				},
				lmtpResolver)
			// A recipient admitted by its token brings its userdb record
			// from the same exchange with yarilo-auth (#2724).
			lmtpOpts.ResolveUserdb = func(username string, ui *protocol.UserInfo) *mailbox.UserInfo {
				return ResolveUserInfo(lmtpResolver, username, ui)
			}
		}
		lmtpServer = lmtp.New(lmtpOpts)
	}

	// ---- ManageSieve ----
	var msServer *mssvr.Server
	if svcs.ManageSieve.Active() {
		msServer = mssvr.New(mssvr.Options{
			Locker:              locker,
			DefaultName:         cfg.Sieve.DefaultName,
			Resolver:            resolver,
			Config:              cfg.Protocol.ManageSieve,
			MaxScriptSize:       cfg.Sieve.MaxScriptSize,
			MaxScripts:          cfg.Sieve.MaxScripts,
			MaxStorage:          cfg.Sieve.MaxStorage,
			AuthAddr:            authAddr,
			AuthTLS:             authTLS,
			AuthClient:          authrelay.OptionsFrom(cfg.AuthClient),
			PreambleTLS:         preambleTLS[mtls.ListenerSieveBackend],
			PreambleReadTimeout: time.Duration(cfg.Login.PreambleReadTimeout) * time.Second,
			MasterAddr:          masterAddr,
			MasterPool:          masterPool,
			MasterTLS:           authTLS,
			MasterClient:        authclient.SettingsFrom(cfg.AuthClient),
			SieveExtensions:     sieve.UserExtensions(cfg.Sieve),
			MaxRedirects:        cfg.Sieve.MaxRedirects,
			ScriptsDriver:       cfg.Sieve.ScriptsDriver,
			ScriptsDict:         sieveDict,
		})
	}

	// ---- telemetry ----
	telemAddr := telemetry.Addr(cfg.Telemetry.Listen)
	if telemAddr == "" {
		telemAddr = ":8080"
	}
	telemOpts := telemetry.Options{
		Addr:      telemAddr,
		Lifecycle: true,
		Pprof: telemetry.PprofOptions{
			Enabled:       cfg.Telemetry.PprofEnabled,
			BlockRate:     cfg.Telemetry.PprofBlockProfileRate,
			MutexFraction: cfg.Telemetry.PprofMutexProfileFraction,
		},
	}
	// Liveness watchdog: stats the mail store base (catches hung NFS via the
	// watchdog timeout) and enters a local gate (fault injection). Off by default.
	if wd := cfg.Telemetry.LivenessWatchdog; wd.Enabled {
		storePath := storeHealthPath(cfg.Storage)
		var gate *telemetry.Gate
		if wd.FaultInjectionEnabled {
			gate = telemetry.NewGate()
			telemOpts.Fault = gate
		}
		telemOpts.Watchdog = telemetry.WatchdogOptions{
			Check:            storeLivenessCheck(storePath, gate),
			Interval:         time.Duration(wd.IntervalSeconds) * time.Second,
			Timeout:          time.Duration(wd.TimeoutSeconds) * time.Second,
			FailureThreshold: wd.FailureThreshold,
		}
	}
	telem := telemetry.NewWithOptions(telemOpts)

	return &Server{
		cfg:         cfg,
		index:       idx,
		telem:       telem,
		imap:        imapServer,
		pop3:        pop3Server,
		submission:  smtpServer,
		lmtp:        lmtpServer,
		managesieve: msServer,
		locker:      locker,
		quotaClone:  quotaClone,

		submissionTLS: submissionTLS,
	}, nil
}

// storeHealthPath derives the directory to stat as the mail store liveness
// signal: the leading non-templated prefix of the first configured location,
// e.g. "/mnt/mail/%d/%n" -> "/mnt/mail". Empty disables the stat leg.
func storeHealthPath(sc config.StorageConfig) string {
	for _, loc := range []string{sc.MailPath, sc.MaildirRoot, sc.MailHome} {
		if loc == "" {
			continue
		}
		if i := strings.IndexByte(loc, '%'); i >= 0 {
			loc = loc[:i]
		}
		loc = strings.TrimRight(loc, "/")
		if loc == "" {
			loc = "/"
		}
		return loc
	}
	return ""
}

// storeLivenessCheck enters the local gate and stats the mail store base.
// No explicit stat deadline: the watchdog timeout bounds the whole check.
func storeLivenessCheck(storePath string, gate *telemetry.Gate) telemetry.LivenessCheck {
	return func(ctx context.Context) error {
		if gate != nil {
			if err := gate.Check(ctx); err != nil {
				return err
			}
		}
		if storePath != "" {
			if _, err := os.Stat(storePath); err != nil {
				return fmt.Errorf("backend: mail store stat %q: %w", storePath, err)
			}
		}
		return nil
	}
}

// bindTCP binds svc's listener and returns it, so callers can hold every port
// before reporting readiness; binding after SetReady leaves a window where a
// client gets connection refused. An empty address binds sessionHost.
func bindTCP(proto string, svc *config.ServiceConfig) (net.Listener, error) {
	addr, from := svc.ListenAddr(sessionHost)
	ln, err := new(net.ListenConfig).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%s: bind %s: %w", proto, addr, err)
	}
	slog.Info("listener bound", "proto", proto, "addr", ln.Addr().String(), "from", from)
	return ln, nil
}

// RunIMAP starts the IMAP/IMAPS listeners and telemetry, then blocks until ctx is cancelled.
func (s *Server) RunIMAP(ctx context.Context) error {
	autoexpunge.StopOn(ctx)
	if err := s.telem.Start(ctx); err != nil {
		return err
	}

	svcs := s.cfg.Services
	if s.imap == nil {
		slog.Warn("imap: no listeners configured")
		// nothing to serve; report ready so the pod isn't stuck out of rotation
		s.telem.SetReady(true)
		<-ctx.Done()
		return nil
	}

	// Bind every configured port first; a failure is fatal, otherwise the pod
	// would report ready with a port unbound.
	ln, err := bindTCP("imap", svcs.IMAP)
	if err != nil {
		return err
	}

	// every port is accepting now
	s.telem.SetReady(true)

	stopaccept.Serve(ctx, "imap: plain", ln, s.imap.Serve)
	s.startReadyFile(ctx, "imap")
	<-ctx.Done()
	return nil
}

// RunPOP3 starts the POP3/POP3S listeners and telemetry, then blocks until ctx is cancelled.
func (s *Server) RunPOP3(ctx context.Context) error {
	autoexpunge.StopOn(ctx)
	if err := s.telem.Start(ctx); err != nil {
		return err
	}
	svcs := s.cfg.Services
	if s.pop3 == nil {
		slog.Warn("pop3: no listeners configured")
		s.telem.SetReady(true)
		<-ctx.Done()
		return nil
	}

	// bind before reporting ready
	ln, err := bindTCP("pop3", svcs.POP3)
	if err != nil {
		return err
	}

	s.telem.SetReady(true)

	stopaccept.Serve(ctx, "pop3: plain", ln, s.pop3.Serve)
	s.startReadyFile(ctx, "pop3")
	<-ctx.Done()
	return nil
}

// RunLMTP starts the LMTP listener and telemetry, then blocks until ctx is cancelled.
func (s *Server) RunLMTP(ctx context.Context) error {
	autoexpunge.StopOn(ctx)
	if err := s.telem.Start(ctx); err != nil {
		return err
	}
	// A delivery is the only holder of its recipient's index: kept, the next
	// one finds the folders open instead of reading each from disk (#2766).
	keep := IndexKeep(s.cfg.Storage)
	s.index.SetKeepIdle(keep)
	defer s.index.CloseIdle()
	// The folder list the delivery's quota check counts is kept as long from
	// its walk as an index stays idle, while the account's stamp holds (#2773).
	folderstamp.SetKeep(folderstamp.Keep{Age: keep.Timeout, Users: keep.Users})
	svcs := s.cfg.Services
	if s.lmtp == nil || !svcs.LMTP.Active() {
		slog.Warn("lmtp: no listener configured")
		s.telem.SetReady(true)
		<-ctx.Done()
		return nil
	}

	// bind before reporting ready; a TLS error is fatal at startup
	ln, err := bindTCP("lmtp", svcs.LMTP)
	if err != nil {
		return err
	}
	if svcs.LMTP.SSLMode == "ssl" {
		tlsCfg, terr := buildTLS(s.cfg, svcs.LMTP)
		if terr != nil {
			ln.Close()
			return fmt.Errorf("lmtp: TLS: %w", terr)
		}
		if tlsCfg != nil {
			ln = tls.NewListener(ln, tlsCfg)
		}
	}

	s.telem.SetReady(true)

	stopaccept.Serve(ctx, "lmtp", ln, s.lmtp.Serve)
	s.startReadyFile(ctx, "lmtp")
	<-ctx.Done()
	return nil
}

// RunManageSieve starts the ManageSieve backend listener and telemetry,
// then blocks until ctx is cancelled.
func (s *Server) RunManageSieve(ctx context.Context) error {
	if err := s.telem.Start(ctx); err != nil {
		return err
	}
	svcs := s.cfg.Services
	if s.managesieve == nil || !svcs.ManageSieve.Active() {
		slog.Warn("managesieve: no listener configured")
		s.telem.SetReady(true)
		<-ctx.Done()
		return nil
	}

	// bind before reporting ready
	ln, err := bindTCP("managesieve", svcs.ManageSieve)
	if err != nil {
		return err
	}

	s.telem.SetReady(true)

	stopaccept.Serve(ctx, "managesieve", ln, func(l net.Listener) error { return s.managesieve.ServeManageSieve(ctx, l) })
	s.startReadyFile(ctx, "managesieve")
	<-ctx.Done()
	return nil
}

// Run starts all configured servers and blocks until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	autoexpunge.StopOn(ctx)
	if err := s.telem.Start(ctx); err != nil {
		return err
	}

	svcs := s.cfg.Services

	// Bind every configured port before reporting readiness: in standalone,
	// "ready" means every protocol is accepting.
	type listener struct {
		name  string
		ln    net.Listener
		serve func(net.Listener) error
	}
	var listeners []listener
	// a bind failure aborts startup, so close already-bound listeners
	closeAll := func() {
		for _, l := range listeners {
			l.ln.Close()
		}
	}

	if s.imap != nil {
		ln, err := bindTCP("imap", svcs.IMAP)
		if err != nil {
			closeAll()
			return err
		}
		listeners = append(listeners, listener{"imap", ln, s.imap.Serve})
	}

	if s.pop3 != nil {
		ln, err := bindTCP("pop3", svcs.POP3)
		if err != nil {
			closeAll()
			return err
		}
		listeners = append(listeners, listener{"pop3", ln, s.pop3.Serve})
	}

	// Submission STARTTLS: TLS config is handed to Serve, not wrapped around
	// the listener, since the upgrade happens mid-session.
	if s.submission != nil && svcs.Submission.Active() {
		ln, err := bindTCP("submission", svcs.Submission)
		if err != nil {
			closeAll()
			return err
		}
		var tlsCfg *tls.Config
		if svcs.Submission.SSLMode == "ssl" {
			t, terr := buildTLS(s.cfg, svcs.Submission, alpnSMTP)
			if terr != nil {
				ln.Close()
				closeAll()
				return fmt.Errorf("submission: TLS: %w", terr)
			}
			tlsCfg = t
		}
		listeners = append(listeners, listener{"submission", ln, func(l net.Listener) error {
			return s.submission.Serve(l, tlsCfg)
		}})
	}

	if s.lmtp != nil && svcs.LMTP.Active() {
		ln, err := bindTCP("lmtp", svcs.LMTP)
		if err != nil {
			closeAll()
			return err
		}
		if svcs.LMTP.SSLMode == "ssl" {
			tlsCfg, terr := buildTLS(s.cfg, svcs.LMTP)
			if terr != nil {
				ln.Close()
				closeAll()
				return fmt.Errorf("lmtp: TLS: %w", terr)
			}
			if tlsCfg != nil {
				ln = tls.NewListener(ln, tlsCfg)
			}
		}
		listeners = append(listeners, listener{"lmtp", ln, s.lmtp.Serve})
	}

	// every port is accepting now
	s.telem.SetReady(true)

	for _, l := range listeners {
		l := l
		go func() {
			if err := l.serve(l.ln); err != nil {
				slog.Error("server error", "proto", l.name, "err", err)
				os.Exit(1)
			}
		}()
	}

	<-ctx.Done()
	return nil
}

// ---- helpers ----------------------------------------------------------------

// sessionHost is what a session listener here binds when its address is
// empty. The single binary is no exception: it too takes logins only through
// a login proxy's preamble, so every listener is a backend's (#2416).
const sessionHost = config.BackendHost

// listenAddr fills the protocol servers' own Addr options, which only their
// ListenAndServe reads; the backend binds through bindTCP and bindTLS.
func listenAddr(svc *config.ServiceConfig) string {
	addr, _ := svc.ListenAddr(sessionHost)
	return addr
}

// buildTLS resolves TLS config for a service (merges general.ssl + per-service override)
// and sets ALPN protocols matching the protocol (IANA RFC 7301 names).
// Clients sending ALPN must match one of the listed protocols; clients without
// ALPN are accepted.
func buildTLS(cfg *config.Config, svc *config.ServiceConfig, alpn ...string) (*tls.Config, error) {
	ssl := cfg.ResolveSSL(svc)
	if ssl.SSLServerCert == "" {
		return nil, nil
	}
	tlsCfg, err := config.BuildTLSConfig(ssl)
	if err != nil {
		return nil, err
	}
	if len(alpn) > 0 {
		tlsCfg.NextProtos = alpn
	}
	return tlsCfg, nil
}

// ALPN protocol identifiers (IANA RFC 7301 registry).
const (
	alpnIMAP = "imap"
	alpnPOP3 = "pop3"
	alpnSMTP = "smtp"
)

func parseCIDRs(cidrs []string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, s := range cidrs {
		_, ipnet, err := net.ParseCIDR(s)
		if err != nil {
			slog.Warn("backend: invalid CIDR, skipping", "cidr", s, "err", err)
			continue
		}
		nets = append(nets, ipnet)
	}
	return nets
}

// lazyUserdbLookup builds the LMTP UserdbLookup resolving a recipient's userdb
// via yarilo-auth. The client is dialled lazily on first lookup and re-dialled
// on error; an eager dial at New would block readiness when yarilo-auth is
// slow or when a plain dial hits an mTLS listener (#821).
func lazyUserdbLookup(addr, service string, dial func() (*authclient.Client, error), resolver *mailbox.Resolver) func(context.Context, string) (*mailbox.UserInfo, error) {
	var acMu sync.Mutex
	var ac *authclient.Client
	return func(ctx context.Context, username string) (*mailbox.UserInfo, error) {
		acMu.Lock()
		if ac == nil {
			c, dialErr := dial()
			if dialErr != nil {
				acMu.Unlock()
				return nil, fmt.Errorf("lmtp: userdb auth dial %s: %w", addr, dialErr)
			}
			ac = c
		}
		cur := ac
		acMu.Unlock()

		ui, err := cur.UserdbFor(ctx, username, service)
		if err != nil {
			acMu.Lock()
			if ac == cur {
				_ = ac.Close()
				fresh, dialErr := dial()
				if dialErr != nil {
					ac = nil // next lookup re-dials
					acMu.Unlock()
					slog.Warn("lmtp: userdb auth reconnect failed", "addr", addr, "err", dialErr)
					return nil, err
				}
				ac = fresh
				slog.Info("lmtp: userdb auth reconnected", "addr", addr)
			}
			cur = ac
			acMu.Unlock()
			ui, err = cur.UserdbFor(ctx, username, service)
			if err != nil {
				return nil, err
			}
		}
		return ResolveUserInfo(resolver, username, ui), nil
	}
}

// ownerUserdbLookup builds the IMAP UserdbLookup for owner-templated namespaces,
// the same lazy auth-master lookup LMTP uses. Returns nil when no master is
// configured, which leaves owner resolution failing closed rather than half-wired.
func ownerUserdbLookup(masterAddr string, authTLS *tls.Config, settings authclient.Settings, resolver *mailbox.Resolver) func(context.Context, string) (*mailbox.UserInfo, error) {
	if masterAddr == "" {
		return nil
	}
	if resolver == nil {
		resolver = &mailbox.Resolver{}
	}
	// An owner lookup is neither a login nor a delivery: no protocol.
	return lazyUserdbLookup(masterAddr, "",
		func() (*authclient.Client, error) { return authclient.Dial(masterAddr, authTLS, settings) },
		resolver)
}

func ResolveUserInfo(resolver *mailbox.Resolver, username string, ui *protocol.UserInfo) *mailbox.UserInfo {
	if ui == nil {
		return nil
	}
	mbi, err := resolver.UserInfo(username, ui.Home)
	if err != nil {
		return nil
	}
	mbi.Groups = ui.Groups
	mbi.ACLUser = ui.ACLUser
	mbi.ACLGroups = ui.ACLGroups
	mbi.QuotaRules = ui.QuotaRules
	mbi.QuotaOverFlag = ui.QuotaOverFlag
	mbi.IdentityAliases = ui.IdentityAliases
	locErr, drvErr := mailbox.ApplyUserdb(mbi, mailbox.UserdbOverrides{
		VolatileDir:  ui.VolatileDir,
		IndexDir:     ui.IndexDir,
		ControlDir:   ui.ControlDir,
		AltDir:       ui.AltDir,
		MailPath:     ui.MailPath,
		InboxPath:    ui.InboxPath,
		MailLocation: ui.MailLocation,
		Driver:       ui.MailboxFormat,
	})
	if locErr != nil {
		slog.Warn("backend: mail_location parse failed; using global mailbox backend",
			"user", username, "mail_location", ui.MailLocation, "err", locErr)
	}
	if drvErr != nil {
		slog.Warn("backend: userdb named a storage driver we do not have; using the one from mail_location",
			"user", username, "mail_driver", ui.MailboxFormat, "err", drvErr)
	}
	return mbi
}

// BuildMailbox constructs the mailbox backend for a storage config. Exported so
// standalone binaries (quota-status) build the same backend as the session pods.
// A nil locker is fine for read-only consumers.
func BuildMailbox(cfg config.StorageConfig, locker locks.Locker) mailbox.MailboxBackend {
	return buildMailbox(cfg, locker)
}

// staleTimeoutOf: 0 never takes a dotlock over (#1831).
func staleTimeoutOf(cfg config.StorageConfig) time.Duration {
	return time.Duration(max(cfg.LockStaleTimeout, 0)) * time.Second
}

// indexLockMethod reads the configured transport. Config refuses an unknown
// name at load, so this cannot be reached with one.
func indexLockMethod(cfg config.StorageConfig) filelock.Method {
	filelock.SetStaleTimeout(staleTimeoutOf(cfg))
	m, _ := filelock.Parse(cfg.LockMethod)
	return m
}

// indexFsync reads the configured durability for index writes. Config refuses
// an unknown name at load, so this cannot be reached with one (#1847).
func indexFsync(cfg config.StorageConfig) mailbox.FsyncMode {
	m, _ := mailbox.ParseFsyncMode(cfg.MailFsync)
	return m
}

// IndexOptions builds the file-index options from a storage config, so every
// binary that opens an index rotates its logs by the same triple. Exported for
// the standalone binaries that construct their own index (yarilo-jmap).
func IndexOptions(cfg config.StorageConfig, locker locks.Locker) []file.Option {
	// The same encoding the mailbox backends get. The two trees spell a folder
	// the same way or neither finds the other's (#1586).
	opts := []file.Option{file.WithLocker(locker), file.WithListUTF8(cfg.MailboxListUTF8),
		file.WithLockMethod(indexLockMethod(cfg)), file.WithFsync(indexFsync(cfg)),
		file.WithCachePurgeDeletePercentage(cfg.MailCachePurgeDeletePercentage),
		file.WithCachePurgeContinuedPercentage(cfg.MailCachePurgeContinuedPercentage)}
	if strings.TrimSpace(cfg.MailCachePurgeMinSizeRaw) != "" {
		opts = append(opts, file.WithCachePurgeMinSize(cfg.MailCachePurgeMinSize))
	}
	opts = append(opts, file.WithIndexIdleCacheSize(cfg.MailIndexIdleCacheSize))
	opts = append(opts, file.WithLogCompaction(
		cfg.MailIndexLogRotateMinSize,
		cfg.MailIndexLogRotateMaxSize,
		time.Duration(cfg.MailIndexLogRotateMinAge)*time.Second,
	))
	opts = append(opts, file.WithLog2MaxAge(time.Duration(cfg.MailIndexLog2MaxAge)*time.Second))
	return opts
}

// IndexKeep is how long and within what bounds a process that opts in keeps
// a user's folder index open after its last handle (#2766).
func IndexKeep(cfg config.StorageConfig) file.KeepIdle {
	return file.KeepIdle{
		Timeout: time.Duration(cfg.MailIndexKeepIdle) * time.Second,
		Users:   cfg.MailIndexKeepUsers,
		Folders: cfg.MailIndexKeepFolders,
	}
}

// BuildMailboxByDriver constructs the mailbox backend for a named driver
// (mdbox / sdbox / maildir) with the same options the session pods use.
// Exported for standalone binaries (yarilo-fts).
func BuildMailboxByDriver(driver string, cfg config.StorageConfig, locker locks.Locker) mailbox.MailboxBackend {
	return buildMailboxByDriver(driver, cfg, locker)
}

// BuildResolver builds the storage path resolver from config, applying the same
// defaults as the session pods.
func BuildResolver(cfg *config.Config) *mailbox.Resolver {
	sc := cfg.Storage
	if sc.MaildirRoot == "" {
		sc.MaildirRoot = "/var/mail/vhosts"
	}
	if sc.MailHome == "" {
		sc.MailHome = "%d/%u"
	}
	return &mailbox.Resolver{
		Root:                     sc.MaildirRoot,
		HomeTemplate:             sc.MailHome,
		DefaultVolatileDir:       sc.MailVolatilePath,
		DefaultIndexDir:          sc.MailIndexPath,
		DefaultControlDir:        sc.MailControlPath,
		DefaultAltDir:            sc.MailAltPath,
		DefaultMailPath:          sc.MailPath,
		DefaultSeparator:         personalSeparator(cfg.Namespaces),
		DefaultStorageEscapeChar: cfg.Storage.MailboxListStorageEscapeChar,
		DefaultSkipNFCNormalize:  !cfg.Storage.MailboxListNormalizeNamesToNFC,
	}
}

func buildMailbox(cfg config.StorageConfig, locker locks.Locker) mailbox.MailboxBackend {
	return buildMailboxByDriver(cfg.MailDriver, cfg, locker)
}

// buildMailboxByDriver wraps mailboxbuild.ByDriver so every binary builds
// mdbox (and its tuning) identically.
func buildMailboxByDriver(driver string, sc config.StorageConfig, locker locks.Locker) mailbox.MailboxBackend {
	return mailboxbuild.ByDriver(driver, sc, locker)
}

// VirtualDeps is what a virtual namespace draws on, built once per binary: the
// user's personal mail, the search evaluator and the annotations rules test.
type VirtualDeps struct {
	Mailbox      mailbox.MailboxBackend
	Index        mailbox.IndexBackend
	Search       search.Options
	MetadataDict dict.Dict
	// ACL decides which shared and public folders a virtual mailbox reads.
	ACL config.ACLConfig
	// SharedDict, OwnerLookup and Base open an owner-templated namespace's
	// stores as a session does: the owners who granted, their userdb identity,
	// the deployment's storage-name form.
	SharedDict  dict.Dict
	OwnerLookup func(context.Context, string) (*mailbox.UserInfo, error)
	Base        *mailbox.UserInfo
}

// imapFTSOptions is the IMAP session's share of the fts section.
func imapFTSOptions(cfg *config.Config, ftsClient ftsproto.Client, ftsChain *language.MultiChain) imapsvr.FTSOptions {
	return imapsvr.FTSOptions{
		Client:          ftsClient,
		Chain:           ftsChain,
		AddMissing:      cfg.FTS.SearchAddMissing,
		ReadFallback:    cfg.FTS.SearchReadFallback,
		Timeout:         time.Duration(cfg.FTS.SearchTimeoutSecs) * time.Second,
		FirstIndexGrace: time.Duration(cfg.FTS.SearchFirstIndexGraceSecs) * time.Second,
		PollInterval:    time.Duration(cfg.FTS.SearchPollIntervalMs) * time.Millisecond,
		StallTimeout:    time.Duration(cfg.FTS.SearchStallTimeoutMs) * time.Millisecond,
		Strict:          cfg.FTS.SearchStrict,
		Autoindex:       cfg.FTS.Autoindex,
		MaxRecent:       cfg.FTS.AutoindexMaxRecentMsgs,
		SearchEnabled:   cfg.FTS.Search,
	}
}

// SearchOptions is the search share of the FTS configuration; protocol names
// the caller in the search metrics.
func SearchOptions(cfg *config.Config, client ftsproto.Client, chain *language.MultiChain, protocol string) search.Options {
	return search.Options{
		Client: client, Chain: chain, AddMissing: cfg.FTS.SearchAddMissing, ReadFallback: cfg.FTS.SearchReadFallback,
		Timeout:         time.Duration(cfg.FTS.SearchTimeoutSecs) * time.Second,
		FirstIndexGrace: time.Duration(cfg.FTS.SearchFirstIndexGraceSecs) * time.Second,
		PollInterval:    time.Duration(cfg.FTS.SearchPollIntervalMs) * time.Millisecond,
		StallTimeout:    time.Duration(cfg.FTS.SearchStallTimeoutMs) * time.Millisecond,
		Strict:          cfg.FTS.SearchStrict, Enabled: cfg.FTS.Search,
		Protocol: protocol,
	}
}

// BuildNamespaceMailboxes is every binary's per-prefix backend map: none for the
// global driver, and a virtual one given the personal mail it draws from (#1805).
func BuildNamespaceMailboxes(namespaces []config.NamespaceConfig, globalDriver string, sc config.StorageConfig, locker locks.Locker, vd VirtualDeps) (map[string]mailbox.MailboxBackend, error) {
	if len(namespaces) == 0 {
		return nil, nil
	}
	globalDriver = strings.ToLower(globalDriver)
	if globalDriver == "" {
		globalDriver = "maildir"
	}
	byDriver := make(map[string]mailbox.MailboxBackend) // shared per driver string
	overrides := map[string]mailbox.MailboxBackend{}
	for _, ns := range namespaces {
		if ns.Location == "" {
			continue // inherits the global default
		}
		loc, ok, err := mailbox.ParseLocation(ns.Location, nil)
		if err != nil {
			return nil, fmt.Errorf("namespace %q: %w", ns.Prefix, err)
		}
		if !ok {
			continue
		}
		drv := strings.ToLower(loc.Driver)
		if drv == globalDriver {
			continue
		}
		b, exists := byDriver[drv]
		if !exists {
			if drv == "virtual" {
				b = virtual.New(virtual.Options{
					Personal: personalBoxes(vd, sc, locker), Search: vd.Search,
					MetadataDict: vd.MetadataDict, Locker: locker,
					Shared:   sharedSources(namespaces, vd, sc, locker, overrides),
					Declared: virtualsrc.Declared(namespaces),
				})
			} else {
				b = buildMailboxByDriver(drv, sc, locker)
			}
			byDriver[drv] = b
			slog.Info("backend: per-namespace mailbox backend built", "driver", drv, "ns", ns.Prefix)
		}
		overrides[ns.Prefix] = b
	}
	if len(overrides) == 0 {
		return nil, nil
	}
	return overrides, nil
}

// personalBoxes opens a user's personal mail as a session does, read only: a
// virtual pass reads it and settles nothing there.
func personalBoxes(vd VirtualDeps, sc config.StorageConfig, locker locks.Locker) func(*mailbox.UserInfo) mailbox.Box {
	if vd.Mailbox == nil || vd.Index == nil {
		return nil
	}
	return func(ui *mailbox.UserInfo) mailbox.Box {
		mb := mailbox.SelectPersonalBackend(vd.Mailbox, func(d string) mailbox.MailboxBackend {
			return buildMailboxByDriver(d, sc, locker)
		}, ui.Driver)
		return mailboxbase.Open(mb.OpenUser(ui), vd.Index.OpenUser(ui), mailboxbase.ReadOnly())
	}
}

// personalSeparator returns the personal namespace's hierarchy separator
// (default "." - maildir++), used to stamp UserInfo for paths without
// per-namespace IMAP context (LMTP, backend-api).
func personalSeparator(cfg []config.NamespaceConfig) string {
	for _, ns := range cfg {
		if strings.EqualFold(strings.TrimSpace(ns.Type), "personal") && ns.Separator != "" {
			return ns.Separator
		}
	}
	return "."
}

// nsListMode resolves the operator's list setting.
func nsListMode(ns config.NamespaceConfig) imapsvr.ListMode {
	mode, ok := mailbox.NamespaceListMode(ns.Prefix, ns.List)
	if !ok {
		// Unreachable: pkg/config rejects unknown values at startup.
		mode, _ = mailbox.NamespaceListMode(ns.Prefix, "")
	}
	return imapsvr.ListMode(mode)
}

func buildNamespaces(cfg []config.NamespaceConfig) []imapsvr.NamespaceSpec {
	if len(cfg) == 0 {
		return nil
	}
	out := make([]imapsvr.NamespaceSpec, 0, len(cfg))
	for i, ns := range cfg {
		t := strings.ToLower(strings.TrimSpace(ns.Type))
		var nsType imapsvr.NamespaceType
		switch t {
		case "personal":
			nsType = imapsvr.NamespacePersonal
		case "other", "other_users":
			nsType = imapsvr.NamespaceOther
		case "shared":
			nsType = imapsvr.NamespaceShared
		default:
			slog.Warn("backend: skipping namespace with unknown type",
				"index", i, "type", ns.Type, "prefix", ns.Prefix)
			continue
		}
		sep := '.'
		if rs := []rune(ns.Separator); len(rs) == 1 {
			sep = rs[0]
		} else if ns.Separator != "" {
			slog.Warn("backend: namespace separator must be a single character, defaulting to .",
				"index", i, "separator", ns.Separator)
		}
		out = append(out, imapsvr.NamespaceSpec{
			Type:          nsType,
			Prefix:        ns.Prefix,
			Separator:     sep,
			List:          nsListMode(ns),
			Location:      ns.Location,
			Inbox:         ns.Inbox,
			IgnoreACL:     ns.IgnoreACL,
			Hidden:        ns.Hidden,
			Subscriptions: ns.Subscriptions,
			Mailboxes:     ns.AutoMailboxes(),
		})
	}
	return out
}

// buildDict opens the named dict from cfg.Dicts, returning nil when the
// entry is absent. The caller decides whether nil is acceptable -
// IMAP METADATA tolerates a nil dict (the feature degrades to "Metadata
// storage not configured"); other consumers may require a non-nil
// result and error out at startup.
// BuildDict opens the dict cfg names, nil when it names none; for the
// processes that open their own (yarilo-jmap).
func BuildDict(cfg *config.Config, name string) (dict.Dict, error) { return buildDict(cfg, name) }

func buildDict(cfg *config.Config, name string) (dict.Dict, error) {
	dc, ok := cfg.Dicts[name]
	if !ok {
		return nil, nil
	}
	// The file driver opens here: it links no engine, and a per-user file in
	// the user's own home is two network hops cheaper than asking a service
	// to open it for us (#1733).
	if dc.Driver == filedict.DriverName {
		return dict.Open(dict.Config{Driver: dc.Driver, Settings: dc.Settings})
	}
	if cfg.DictService.DictAddr == "" {
		return nil, ErrNoDictService
	}
	tlsCfg, err := internalClientTLS(cfg)
	if err != nil {
		return nil, err
	}
	return proxy.NewWithLimit(cfg.DictService.DictAddr, name, tlsCfg, dictConns(cfg)), nil
}

// buildLocksClient constructs a yarilo-locks client per cfg.LocksClient.
// Returns (nil, nil) when locks are disabled (Mode == ""). The returned
// Locker must be closed by Server.Close.
func buildLocksClient(cfg *config.Config) (locks.Locker, error) {
	lc := cfg.LocksClient
	if err := lc.Check(false); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), lc.StartupDeadline())
	defer cancel()
	switch lc.Mode {
	case "":
		return nil, nil
	case "embedded":
		if lc.Socket == "" {
			return nil, fmt.Errorf("locks_client.socket is required for embedded mode")
		}
		c, err := locks.NewClientWaiting(ctx, locks.DialUnix(lc.Socket), lc.StartupWait(),
			locks.WithWaitPoolSize(lc.WaitPoolSize))
		return c, err
	case "remote":
		if len(lc.Endpoints) == 0 {
			return nil, fmt.Errorf("locks_client.endpoints must list at least one host:port for remote mode")
		}
		if cfg.InternalTLS.Enabled {
			tlsCfg, err := mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA, cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
			if err != nil {
				return nil, fmt.Errorf("locks_client mtls: %w", err)
			}
			c, cerr := locks.NewClientWaiting(ctx, locks.DialTLS(lc.Endpoints[0], tlsCfg), lc.StartupWait(),
				locks.WithWaitPoolSize(lc.WaitPoolSize))
			return c, cerr
		}
		// Single-endpoint connect for now; failover across Endpoints is a
		// follow-up (custom Dialer iterating the list until first success).
		c, cerr := locks.NewClientWaiting(ctx, locks.DialTCP(lc.Endpoints[0]), lc.StartupWait(),
			locks.WithWaitPoolSize(lc.WaitPoolSize))
		return c, cerr
	default:
		return nil, fmt.Errorf("locks_client: unknown mode %q (want remote | embedded | \"\")", lc.Mode)
	}
}

// BuildFTS wires the session-side FTS client (https://doc.yarilomail.org/latest/features/fts.html §11). Sessions
// only ever talk to the yarilo-fts service over the wire - remote mode; the
// embedded mode is for the service's own tests/CLI.
func BuildFTS(cfg *config.Config) (ftsproto.Client, *language.MultiChain, error) {
	fc := cfg.FTS
	if !fc.Enabled {
		return nil, nil, nil
	}
	if fc.Mode != "remote" {
		return nil, nil, nil
	}
	if fc.Addr == "" {
		return nil, nil, fmt.Errorf("fts.fts_addr is required in remote mode")
	}
	if err := language.ValidateTokenizerConfig(fc.LanguageTokenizerAlgorithm, fc.LanguageTokenizerWB5A, fc.LanguageTokenizerExplicitPrefix); err != nil {
		return nil, nil, fmt.Errorf("fts tokenizer config: %w", err)
	}
	// The session side must build the IDENTICAL chain set the yarilo-fts
	// service indexes with (same languages, same per-language filters,
	// same token/address limits) - otherwise query expansion (#726 item 4:
	// per-language filter overrides) would diverge from what was actually
	// indexed.
	chain, err := ftsquery.NewChain(fc)
	if err != nil {
		return nil, nil, fmt.Errorf("fts language chain: %w", err)
	}
	// A pool, not a single connection: one connection serialises request and
	// response, so a search that fans out over several folders would queue on
	// it however many goroutines the caller starts. Connections open on demand,
	// so a pool of four costs nothing until four calls overlap.
	tlsCfg, err := internalClientTLS(cfg)
	if err != nil {
		return nil, nil, err
	}
	return ftsproto.NewPool(fc.Addr, tlsCfg, fc.MaxConns, fc.DialTimeout()), chain, nil
}

// QuotaServices builds the quota_warning runner and the quota_clone mirror
// every server that changes mail shares.
func QuotaServices(cfg *config.Config) (*quotawarn.Runner, *quota.Clone, error) {
	warner := quotawarn.New(cfg.Quota.WarningBinDir, cfg.Quota.WarningExecTimeout)
	var cloneDicts []dict.Dict
	for _, name := range cfg.Quota.CloneDicts {
		d, err := buildDict(cfg, name)
		if err != nil {
			return nil, nil, fmt.Errorf("backend: quota_clone dict %q: %w", name, err)
		}
		if d == nil {
			slog.Warn("quota_clone_dicts references an undefined dict", "name", name)
			continue
		}
		cloneDicts = append(cloneDicts, d)
	}
	// Zero falls back to the reference's ten seconds inside NewClone.
	return warner, quota.NewClone(cloneDicts, time.Duration(cfg.Quota.CloneFlushDelay)*time.Second), nil
}

// BuildScriptStore is the per-user Sieve script store, the one ManageSieve
// sessions open; JMAP takes it so both protocols share scripts and state.
func BuildScriptStore(cfg *config.Config, locker locks.Locker) (*sieve.IndexedStore, error) {
	d, err := buildDict(cfg, cfg.Sieve.ScriptsDictName)
	if err != nil {
		return nil, fmt.Errorf("backend: sieve dict: %w", err)
	}
	return sieve.NewScriptStore(cfg.Sieve.ScriptsDriver, cfg.Sieve.DefaultName, locker, d), nil
}

// DeploymentBase is the deployment's storage-name form, as an owner's store is
// opened with it (#1078, #1092).
func DeploymentBase(r *mailbox.Resolver) *mailbox.UserInfo {
	if r == nil {
		return nil
	}
	full, err := r.UserInfo("", "")
	if err != nil {
		return nil
	}
	return &mailbox.UserInfo{StorageEscapeChar: full.StorageEscapeChar, SkipNFCNormalize: full.SkipNFCNormalize}
}

// SetWalkBudget bounds what the whole-folder walks of this process hold
// together, from storage.mail_sync_walk_memory (#2661).
func SetWalkBudget(sc config.StorageConfig) { mailboxbase.SetWalkBudget(sc.MailSyncWalkMemory) }

// sieveRuns says whether this process executes Sieve: delivery (LMTP) and
// IMAPSIEVE (IMAP) do, POP3 and ManageSieve never run a script. A process that
// does not would only read the global scripts the chart mounts where they run,
// and report each as missing.
func sieveRuns(cfg *config.Config) bool {
	return cfg.Sieve.Enabled && (cfg.Services.IMAP.Active() || cfg.Services.LMTP.Active())
}

// imapMetadataNetworks is protocol.imap.imap_metadata_networks as the IMAP
// server takes it. Checked at config load; an error here is a config the
// loader never saw.
func imapMetadataNetworks(cfg *config.Config) ([]netip.Prefix, error) {
	nets, err := config.ParseNetworks(cfg.Protocol.IMAP.IMAPMetadataNetworks)
	if err != nil {
		return nil, fmt.Errorf("backend: protocol.imap.imap_metadata_networks: %w", err)
	}
	return nets, nil
}
