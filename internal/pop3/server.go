// Package pop3 implements a POP3 server (RFC 1939).
// Supports POP3S (port 995), STARTTLS (port 110), HAProxy PROXY protocol,
// and yarilo login-pod preamble for pre-authenticated sessions.
package pop3

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"time"

	proxyproto "github.com/pires/go-proxyproto"

	authrelay "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/connlimit"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/quotawarn"
	"github.com/yarilomail/yarilo/v2/internal/storage/autoexpunge"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// Options configures the POP3 server.
type Options struct {
	Addr      string // POP3S address, e.g. ":995"
	AddrPlain string // STARTTLS address, e.g. ":110"
	TLSConfig *tls.Config
	Mailbox   mailbox.MailboxBackend
	// MailboxByDriver (optional) returns a MailboxBackend for a driver name
	// ("maildir", "sdbox", "mdbox"). Without it dbox users are read through
	// the global Mailbox backend and see 0 messages.
	MailboxByDriver func(driver string) mailbox.MailboxBackend
	Index           mailbox.IndexBackend
	Resolver        *mailbox.Resolver
	// AuthRelay carries every credential to yarilo-auth, which runs the
	// mechanism. Required: a session verifies nothing itself (#1733).
	AuthRelay *authrelay.Client
	// Mechanisms is auth.mechanisms: nil offers what the session can run, a
	// list cuts it, the same in every protocol (#2830).
	Mechanisms         []string
	ProxyProtocol      bool
	HAProxyTimeout     time.Duration
	HAProxyTrustedNets []*net.IPNet
	// AuthAddr is the host:port of yarilo-auth login protocol used by the
	// PreambleListener to verify session tokens forwarded by login pods.
	AuthAddr string
	AuthTLS  *tls.Config
	// AuthClient sets how the yarilo-auth client waits (auth_client settings).
	AuthClient  authrelay.Options
	PreambleTLS *tls.Config // internal mTLS on the data path (#824)
	// PreambleReadTimeout bounds the read of the preamble (login.preamble_read_timeout).
	PreambleReadTimeout time.Duration
	// MasterAddr is the host:port of yarilo-auth master protocol for userdb lookups.
	MasterAddr string
	MasterTLS  *tls.Config
	// MasterClient sets how the master client connects (auth_client settings).
	MasterClient authclient.Settings
	// MasterPool serves the session userdb lookup from a shared connection
	// instead of dialling one per session (#1419).
	MasterPool       *authclient.Pool
	DisablePlainAuth bool // reject USER/PASS without TLS
	// POP3-specific behaviour
	NoFlagUpdates  bool   // pop3_no_flag_updates: skip \Seen on RETR
	ReuseXUIDL     bool   // pop3_reuse_xuidl: use X-UIDL header (migration)
	UIDLFormat     string // pop3_uidl_format: %u=UID %v=UIDValidity %f=filename %g=GUID
	UIDLDuplicates string // pop3_uidl_duplicates: allow | rename
	EnableLast     bool   // pop3_enable_last: LAST command (RFC 1460)
	DeleteType     string // pop3_delete_type: expunge | flag
	DeletedFlag    string // pop3_deleted_flag: IMAP flag for soft-delete
	SaveUIDL       bool   // pop3_save_uidl: persist UIDLs to index for stability across rebuilds
	LockSession    bool   // pop3_lock_session: dotlock file to prevent IMAP+POP3 conflicts
	// ResumeStateMaxSize is pop3_resume_state_max_size: the largest listing
	// snapshot sent to a login pod that resumes sessions.
	ResumeStateMaxSize int
	// IdleTimeout is pop3_idle_timeout: the wait for a command, and the age
	// of a stale session lock.
	IdleTimeout time.Duration
	// MaxBadCommands is pop3_max_bad_commands: bad commands that end a session.
	MaxBadCommands int
	ConnLimit      *connlimit.Limiter // per-user@IP connection limit; nil = unlimited
	// FailureDelay delays auth-failure replies so wire timing carries no
	// info about whether the user exists. Zero disables.
	FailureDelay time.Duration

	// DboxReactiveRebuild gates the login-time heal of an FSCKD INBOX, as it
	// gates the heal on SELECT in IMAP.
	DboxReactiveRebuild bool

	// OAuth2Enabled enables the OAUTHBEARER/XOAUTH2 SASL mechanisms.
	// Set when at least one OAuth provider is configured.
	OAuth2Enabled bool

	// Locker is the cross-process write coordinator. Non-nil runs the
	// QUIT-time expunge batch under one X lock on mbox:<user>:INBOX;
	// nil falls back to per-message locking (correct but not batch-atomic).
	Locker locks.Locker

	// The mutation layer's hooks, as IMAP and LMTP run them: a deletion
	// retracts its FTS document and moves the quota warnings (#2213).
	FTSClient    ftsproto.Client
	FTSAutoindex bool
	FTSMaxRecent int
	QuotaEngine  bool
	QuotaPolicy  quota.Policy
	QuotaWarner  *quotawarn.Runner
	QuotaClone   *quota.Clone
	// Autoexpunge are the personal namespace's expunge rules, run at the end
	// of a session; AutoexpungeBatch is what one commit of them removes.
	Autoexpunge          []autoexpunge.Rule
	AutoexpungeBatch     int
	AutoexpungeStampSkew time.Duration
}

// Server is the yarilo POP3 server.
type Server struct {
	opts Options
}

// New creates a POP3 server.
func New(opts Options) *Server {
	// Memoise the per-driver backend once, so a per-session backend selection
	// shares one write semaphore instead of building a fresh one each login
	// (#1149).
	opts.MailboxByDriver = mailbox.MemoizeByDriver(opts.MailboxByDriver)
	return &Server{opts: opts}
}

// ListenAndServeTLS starts the POP3S (TLS) listener.
func (s *Server) ListenAndServeTLS() error {
	if s.opts.TLSConfig == nil {
		return fmt.Errorf("pop3: TLS config required for POP3S")
	}
	ln, err := tls.Listen("tcp", s.opts.Addr, s.opts.TLSConfig)
	if err != nil {
		return err
	}
	slog.Info("pop3: listening (TLS)", "addr", s.opts.Addr)
	return s.Serve(ln)
}

// ListenAndServe starts the plain STARTTLS listener.
func (s *Server) ListenAndServe() error {
	ln, err := new(net.ListenConfig).Listen(context.Background(), "tcp", s.opts.AddrPlain)
	if err != nil {
		return err
	}
	slog.Info("pop3: listening (STARTTLS)", "addr", s.opts.AddrPlain)
	return s.Serve(ln)
}

// Serve accepts connections on the given listener.
func (s *Server) Serve(ln net.Listener) error {
	// The wrappers are Serve's: their auth client goes when it returns (#3084).
	ln = s.wrapListeners(ln)
	defer ln.Close() //nolint:errcheck
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.newSession(conn).serve()
	}
}

func (s *Server) wrapListeners(ln net.Listener) net.Listener {
	if s.opts.ProxyProtocol {
		timeout := s.opts.HAProxyTimeout
		ln = &proxyproto.Listener{
			Listener:          ln,
			ReadHeaderTimeout: timeout,
			ConnPolicy:        proxyPolicy(s.opts.HAProxyTrustedNets),
		}
	}
	if s.opts.AuthAddr != "" {
		ln = &loginproto.PreambleListener{
			Listener:        ln,
			AuthAddr:        s.opts.AuthAddr,
			AuthTLS:         s.opts.AuthTLS,
			AuthClient:      s.opts.AuthClient,
			MasterAddr:      s.opts.MasterAddr,
			MasterTLS:       s.opts.MasterTLS,
			MasterClient:    s.opts.MasterClient,
			MasterPool:      s.opts.MasterPool,
			ExpectedService: "pop3",
			TLSConfig:       s.opts.PreambleTLS,
			ReadTimeout:     s.opts.PreambleReadTimeout,
		}
	}
	return ln
}

func proxyPolicy(nets []*net.IPNet) proxyproto.ConnPolicyFunc {
	return func(o proxyproto.ConnPolicyOptions) (proxyproto.Policy, error) {
		upstream := o.Upstream
		if len(nets) == 0 {
			return proxyproto.IGNORE, nil
		}
		tcp, ok := upstream.(*net.TCPAddr)
		if !ok {
			return proxyproto.IGNORE, nil
		}
		for _, n := range nets {
			if n.Contains(tcp.IP) {
				return proxyproto.USE, nil
			}
		}
		return proxyproto.IGNORE, nil
	}
}
