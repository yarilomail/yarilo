// Package imap wires go-imap/v2 to yarilo's mailbox and index backends.
package imap

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-message/textproto"
	"github.com/emersion/go-sasl"
	proxyproto "github.com/pires/go-proxyproto"

	authrelay "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/oauth2"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/connlimit"
	"github.com/yarilomail/yarilo/v2/internal/imaptext"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/mailboxcreate"
	"github.com/yarilomail/yarilo/v2/internal/msgcache"
	"github.com/yarilomail/yarilo/v2/internal/preview"
	"github.com/yarilomail/yarilo/v2/internal/quotawarn"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/internal/userstate/specialuse"
	"github.com/yarilomail/yarilo/v2/internal/userstate/subs"
	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// Server is the yarilo IMAP server.
type Server struct {
	srv          *imapserver.Server
	opts         Options
	wardenClient *imapWardenClient
	// caps is what the server offers, against which a resumed session's
	// extensions are checked.
	caps imaplib.CapSet
}

// Options configures the IMAP server.
type Options struct {
	Addr               string
	AddrPlain          string
	TLSConfig          *tls.Config
	Mailbox            mailbox.MailboxBackend
	Index              mailbox.IndexBackend
	Resolver           *mailbox.Resolver
	ProxyProtocol      bool
	HAProxyTimeout     time.Duration
	HAProxyTrustedNets []*net.IPNet
	// AuthAddr is the yarilo-auth login-protocol address used to verify
	// session tokens forwarded by login pods. When set, connections must
	// carry a valid YARILO preamble.
	AuthAddr string
	AuthTLS  *tls.Config
	// AuthClient sets how the yarilo-auth client waits (auth_client settings).
	AuthClient authrelay.Options
	// PreambleTLS terminates internal mTLS on the data path from login to backend.
	PreambleTLS *tls.Config
	// PreambleReadTimeout bounds the read of the preamble (login.preamble_read_timeout).
	PreambleReadTimeout time.Duration
	// MasterAddr is the yarilo-auth master-protocol address used for userdb
	// lookups after token verification.
	MasterAddr string
	MasterTLS  *tls.Config
	// MasterClient sets how the master client connects (auth_client settings).
	MasterClient authclient.Settings
	// MasterPool serves the session userdb lookup from a shared connection
	// instead of dialling one per session (#1419).
	MasterPool         *authclient.Pool
	DisablePlainAuth   bool
	IdleNotifyInterval time.Duration
	// ResumeStateMaxSize bounds a session snapshot, sent or taken
	// (protocol.imap.imap_resume_state_max_size).
	ResumeStateMaxSize int
	// SharedACLLookupTimeout bounds the scan of the owners who shared a folder
	// (protocol.imap.shared_acl_lookup_timeout).
	SharedACLLookupTimeout time.Duration
	MaxLineLength          int
	ConnLimit              *connlimit.Limiter
	IDSend                 string
	LoginGreeting          string
	LogoutFormat           string
	ClientWorkarounds      imapWorkarounds

	// FailureDelay is the timing-leak mitigation hold applied
	// before returning an auth-failure error to the client.
	// Zero disables.
	FailureDelay time.Duration

	// AuthRelay carries every credential to yarilo-auth, which runs the
	// mechanism. Required: a session verifies nothing itself (#1733).
	AuthRelay *authrelay.Client
	// Mechanisms is auth.mechanisms: nil offers what the session can run,
	// a list cuts it, the same in every protocol (#2830).
	Mechanisms []string
	// OAuth2Enabled advertises OAUTHBEARER/XOAUTH2. Set when at least one
	// OAuth provider is configured; otherwise the mechs are never
	// advertised against a deployment that cannot validate tokens.
	OAuth2Enabled bool

	// Locker is the cross-process write coordinator. When non-nil, each
	// successful write emits an EVENT on the mailbox key so IDLE sessions
	// on other pods wake up immediately. Nil keeps timer-based IDLE.
	Locker locks.Locker

	// SpecialUseDefaults maps folder names to \Sent/\Drafts/etc. for LIST
	// when the per-user special_use file does not override.
	SpecialUseDefaults map[string]string

	// MetadataDict backs RFC 5464 METADATA. When nil the caps are still
	// advertised (the lib needs them to parse the commands) but every op
	// returns "metadata storage disabled".
	MetadataDict dict.Dict
	// MetadataOffForClients hides METADATA from every client
	// (protocol.imap.imap_metadata false): CAPABILITY leaves it out and
	// GETMETADATA and SETMETADATA reach /private/specialuse only. The dict
	// stays for the server's own uses.
	MetadataOffForClients bool
	// MetadataNetworks, when not empty, offers METADATA only to clients whose
	// address is in one of them (protocol.imap.imap_metadata_networks).
	MetadataNetworks []netip.Prefix

	// SieveEngine runs imapsieve scripts (RFC 6785) on APPEND, COPY/MOVE and
	// flag changes. Nil disables imapsieve.
	SieveEngine *sieve.Engine

	// QuotaEngine enables quota enforcement on saves; APPEND/COPY/MOVE are
	// rejected with OVERQUOTA over the limit. Independent of the IMAP QUOTA
	// extension below.
	QuotaEngine bool
	// QuotaName is the quota-root name in GETQUOTA responses (default "User quota").
	QuotaName string
	// QuotaExceededMessage is the text of the OVERQUOTA rejection.
	QuotaExceededMessage string
	// QuotaMailSize rejects a single message larger than this many bytes
	// (0 = unlimited), independent of the usage limit.
	QuotaMailSize int64
	// QuotaPolicy carries site-wide quota tunables. Grace is not applied on
	// the interactive IMAP path.
	QuotaPolicy quota.Policy
	// QuotaWarner runs quota_warning actions. Nil = warnings only log.
	QuotaWarner *quotawarn.Runner
	// FTS wires full-text search (https://doc.yarilomail.org/latest/features/fts.html §11). Zero value disables it.
	FTS FTSOptions
	// QuotaClone mirrors usage to external dicts. Nil = disabled.
	QuotaClone *quota.Clone
	// AutoexpungeBatch is how many messages a folder's expunge rule removes
	// in one commit, at the end of a session.
	AutoexpungeBatch int
	// AutoexpungeStampSkew is how far ahead a rename time may lie and count.
	AutoexpungeStampSkew time.Duration

	// IMAPQuota toggles the IMAP QUOTA extension (RFC 9208): capability plus
	// GETQUOTA/GETQUOTAROOT. Query only, no enforcement. When false the
	// capability is not advertised and GETQUOTA returns NO.
	IMAPQuota bool

	// CompressDeflate offers COMPRESS=DEFLATE (RFC 4978) on sessions a login
	// pod proxies over the multiplexed stream: the login pod compresses, this
	// server parses the command.
	CompressDeflate bool

	// ACLEnabled exposes RFC 4314 server-side ACL. Storage is the
	// per-mailbox yarilo-acl file in each folder's index directory. When
	// false the SessionACL methods return NO; the capability is still
	// advertised since go-imap detects it via interface assertion.
	ACLEnabled bool

	// ACLDefaultsFromInbox makes root-level default ACLs resolve from INBOX
	// for private/shared namespaces.
	ACLDefaultsFromInbox bool

	// ACLGlobal is the operator-configured global ACL merged into every
	// mailbox's effective rights (global takes precedence); nil when none.
	ACLGlobal *acl.Global

	// ACLGlobalsOnly evaluates only the global ACL, ignoring the per-mailbox
	// yarilo-acl files.
	ACLGlobalsOnly bool

	// SharedDict is the owner-discovery registry (#1168): who granted what to
	// whom in owner-templated namespaces, in the reference's shared-boxes key
	// space. Nil disables discovery -- LIST user/* then enumerates nobody.
	SharedDict dict.Dict
	// ACLCacheTTL is how long a parsed per-mailbox ACL is trusted before its
	// file's mtime+size are re-validated. Zero disables caching.
	ACLCacheTTL time.Duration

	// Threads answers FETCH THREADID from the account's threading sidecar.
	// Nil leaves it NIL, which is what an account behaves like before the
	// migration step reaches it (#1425).
	Threads *threads.Cache

	// UserdbLookup resolves an arbitrary (non-authenticating) user's storage
	// identity via the yarilo-auth master -- the same lookup LMTP uses for a
	// recipient. Owner-templated shared namespaces (B1) need it to open the
	// owner's store: the owner is not the session user, and the owner's driver
	// comes only from their userdb mail_location (https://doc.yarilomail.org/latest/storage/owner_shared_ns.html 3.3).
	// nil disables owner-templated resolution.
	UserdbLookup func(ctx context.Context, username string) (*mailbox.UserInfo, error)

	// Namespaces drives the IMAP NAMESPACE response (RFC 2342 / RFC 9051
	// §6.3.10). When nil/empty a single personal namespace with separator
	// "/" is assumed.
	Namespaces []NamespaceSpec

	// NamespaceMailboxes carries per-namespace MailboxBackend overrides
	// keyed by namespace prefix, letting operators mix storage drivers
	// across namespaces. Personal namespaces use the global backend unless
	// the per-user MailLoc carries a different driver.
	NamespaceMailboxes map[string]mailbox.MailboxBackend

	// MailboxByDriver returns a MailboxBackend for a driver name ("mdbox",
	// "maildir", …). Used when a user's mail_location driver differs from
	// the global default.
	MailboxByDriver func(driver string) mailbox.MailboxBackend

	// WardenAddr is the yarilo-warden server address. When set and the
	// preamble carried a warden session id, each SELECT/EXAMINE/UNSELECT
	// pushes the selected folder to warden for `who`.
	WardenAddr string
	// WardenEventQueue caps the SELECT events waiting for the warden writer;
	// zero takes the built-in default. Full drops the oldest.
	WardenEventQueue int

	// WardenTLS optionally wraps the warden dialer with mTLS.
	WardenTLS *tls.Config

	// DboxReactiveRebuild enables the sdbox/mdbox reactive auto-rebuild:
	// a read hitting a missing/corrupt message flags the folder, and the
	// next SELECT rebuilds its index from storage. Default true.
	DboxReactiveRebuild bool
}

// NamespaceSpec is the per-namespace data needed to render NAMESPACE
// responses and route mailbox operations. Kept separate from
// config.NamespaceConfig so callers do not depend on pkg/config.
//
// Location is the storage URL ("maildir:/path"). Empty means the namespace
// is wire-declared but not backed by storage; SELECT on it returns NO.
type NamespaceSpec struct {
	Type      NamespaceType
	Prefix    string
	Separator rune
	List      ListMode
	Location  string
	// Inbox marks the namespace that owns INBOX: it is the primary, and its
	// location says only which driver, as the personal store always has.
	Inbox bool
	// IgnoreACL bypasses ACL enforcement for this namespace (rights not
	// checked, no lookup-right LIST hiding) even when ACL is enabled.
	IgnoreACL bool
	// Hidden keeps the namespace out of the NAMESPACE reply and nothing else.
	// What LIST shows is List's job, and the two are not the same setting.
	Hidden bool
	// Subscriptions is the operator's setting, nil when unset; the answer is
	// resolved by mailbox.NamespaceKeepsSubscriptions (see keepsSubscriptions),
	// so a spec built without it takes the default for its kind.
	Subscriptions *bool
	// Mailboxes are made for the user on LIST, SELECT or STATUS (#2005).
	Mailboxes map[string]mailbox.AutoMailbox
}

// SessionID hands the cross-service correlation id to the imapserver layer:
// its diagnostics otherwise name the login proxy's address with port 0, which
// identifies no connection (#1164). Detected there by interface assertion.
func (s *session) SessionID() string { return s.sid }

// keepsSubscriptions reports whether this namespace holds its own subscription
// file, or delegates to the subscriber's own namespace.
func (spec NamespaceSpec) keepsSubscriptions() bool {
	return mailbox.NamespaceKeepsSubscriptions(string(spec.Type), spec.Prefix, spec.Subscriptions)
}

// ListMode is the namespace's LIST exposure. "yes" lists the namespace node
// and its children; "children" lists only the children -- the node itself is
// not a mailbox, which is what an owner-templated prefix needs: user/%u names
// nothing until an owner is filled in, so it must not appear as a row.
// "no" keeps the namespace addressable without advertising it.
type ListMode string

const (
	ListYes      ListMode = "yes"
	ListChildren ListMode = "children"
	ListNo       ListMode = "no"
)

// listed reports whether the namespace contributes rows to LIST at all. What
// NAMESPACE advertises is Hidden's job, not this one.
func (m ListMode) listed() bool { return m == ListYes || m == ListChildren }

// listsSelf reports whether the namespace's own node is a LIST row.
func (m ListMode) listsSelf() bool { return m == ListYes }

// NamespaceType is the NAMESPACE response slot: Personal / Other / Shared.
type NamespaceType string

const (
	NamespacePersonal NamespaceType = "personal"
	NamespaceOther    NamespaceType = "other"
	NamespaceShared   NamespaceType = "shared"
)

// New creates an IMAP server.
func New(opts Options) *Server {
	// A declared owner-templated namespace that cannot resolve an owner is the
	// #1132 config error one layer up: without UserdbLookup wired, every
	// SELECT user/... would fail at runtime with an internals message. Fail at
	// startup instead, with the reason named -- the pod crashes loudly rather
	// than serving a namespace it can never open (https://doc.yarilomail.org/latest/storage/owner_shared_ns.html 3.3).
	for i, ns := range opts.Namespaces {
		if mailbox.PrefixIsOwnerTemplated(ns.Prefix) && opts.UserdbLookup == nil {
			panic(fmt.Sprintf("imap: namespace %q is owner-templated but no userdb lookup is wired; "+
				"owner-templated namespaces need a configured auth master to resolve the owner", ns.Prefix))
		}
		// An unset list mode takes the kind default here, once, so every
		// consumer reads a resolved value (children for owner-templated,
		// yes otherwise -- one rule with config, pkg/mailbox holds it).
		if ns.List == "" {
			mode, _ := mailbox.NamespaceListMode(ns.Prefix, "")
			opts.Namespaces[i].List = ListMode(mode)
		}
	}

	// Memoise the per-driver backend once, so selecting it per handle (personal,
	// each fixed namespace, and every owner handle) shares one write semaphore
	// instead of building a fresh one -- max_concurrent_writes must bound the
	// process, not the connection (#1144, #1149).
	opts.MailboxByDriver = mailbox.MemoizeByDriver(opts.MailboxByDriver)

	s := &Server{
		opts:         opts,
		wardenClient: newImapWardenClient(opts.WardenAddr, opts.WardenTLS, opts.WardenEventQueue),
	}

	caps := imaplib.CapSet{
		imaplib.CapIMAP4rev1:   {},
		imaplib.CapIMAP4rev2:   {},
		imaplib.CapIdle:        {},
		imaplib.CapMove:        {},
		imaplib.CapCondStore:   {},
		imaplib.CapUIDPlus:     {},
		imaplib.CapNamespace:   {},
		imaplib.CapUnselect:    {},
		imaplib.CapLiteralPlus: {},
		// IMAP4rev2 (RFC 9051) requires these. ENABLE and SASL-IR are
		// wire-level and handled by go-imap/v2; ESEARCH, SEARCHRES and
		// STATUS=SIZE are implemented in Search/Status below.
		imaplib.CapESearch:          {},
		imaplib.CapSearchRes:        {},
		imaplib.CapEnable:           {},
		imaplib.CapSASLIR:           {},
		imaplib.CapStatusSize:       {},
		imaplib.CapListExtended:     {},
		imaplib.CapListStatus:       {},
		imaplib.CapSpecialUse:       {},
		imaplib.CapCreateSpecialUse: {},
		imaplib.CapObjectID:         {}, // RFC 8474 - MAILBOXID / EMAILID / THREADID
		imaplib.CapNotify:           {}, // RFC 5465 - event notifications
		imaplib.CapPreview:          {}, // RFC 8970 - FETCH PREVIEW, the text JMAP gives
		imaplib.CapBinary:           {},
		imaplib.CapQResync:          {},
		// RFC 5256. Both algorithms are computed per command from headers,
		// independently of the threading sidecar -- see session.Thread.
		imaplib.CapSort: {}, // RFC 5256 -- SORT=DISPLAY (RFC 5957) is not implemented
		imaplib.ThreadCap(imaplib.ThreadReferences):     {},
		imaplib.ThreadCap(imaplib.ThreadOrderedSubject): {},
	}
	if opts.MetadataDict != nil {
		caps[imaplib.CapMetadata] = struct{}{}
	}
	if opts.ACLEnabled {
		caps[imaplib.CapACL] = struct{}{}
	}
	if opts.IMAPQuota {
		caps[imaplib.CapQuota] = struct{}{}
	}
	// Offered per session, on a multiplexed stream only (CompressAvailable).
	if opts.CompressDeflate {
		caps[imaplib.CapCompressDeflate] = struct{}{}
	}
	// Announced only when there is something to answer with: ID is served by
	// the parser now, and an empty imap_id_send answers NIL.
	if len(parseIDSend(opts.IDSend)) > 0 {
		caps[imaplib.CapID] = struct{}{}
	}

	s.caps = caps
	s.srv = imapserver.New(&imapserver.Options{
		NewSession:   s.newSession,
		Caps:         caps,
		TLSConfig:    opts.TLSConfig,
		InsecureAuth: !opts.DisablePlainAuth,
		Logger:       &slogLogger{},
	})
	return s
}

func (s *Server) ListenAndServeTLS() error {
	if s.opts.TLSConfig == nil {
		return fmt.Errorf("imap: TLS config required for IMAPS")
	}
	ln, err := tls.Listen("tcp", s.opts.Addr, s.opts.TLSConfig)
	if err != nil {
		return err
	}
	slog.Info("imap: listening (TLS)", "addr", s.opts.Addr)
	return s.srv.Serve(s.wrapProxy(ln))
}

func (s *Server) Serve(ln net.Listener) error {
	// The wrappers are Serve's: their auth client goes when it returns (#3084).
	ln = s.wrapProxy(ln)
	defer ln.Close() //nolint:errcheck
	return s.srv.Serve(ln)
}

func (s *Server) ListenAndServe() error {
	ln, err := new(net.ListenConfig).Listen(context.Background(), "tcp", s.opts.AddrPlain)
	if err != nil {
		return err
	}
	slog.Info("imap: listening (STARTTLS)", "addr", s.opts.AddrPlain)
	return s.srv.Serve(s.wrapProxy(ln))
}

func (s *Server) wrapProxy(ln net.Listener) net.Listener {
	if s.opts.ProxyProtocol {
		timeout := s.opts.HAProxyTimeout
		ln = &proxyproto.Listener{
			Listener:          ln,
			ReadHeaderTimeout: timeout,
			ConnPolicy:        proxyPolicy(s.opts.HAProxyTrustedNets),
		}
	}
	// PreambleListener terminates internal mTLS, so it must wrap the raw
	// stream; plaintext wrappers (maxLineLen, greeting, ID) sit above it on
	// the decrypted IMAP stream. maxLineLen line-scans and would mangle a
	// TLS ClientHello. proxyproto stays innermost: the PROXY header is
	// pre-TLS.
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
			ExpectedService: "imap",
			TLSConfig:       s.opts.PreambleTLS,
			ReadTimeout:     s.opts.PreambleReadTimeout,
		}
	}
	if s.opts.MaxLineLength > 0 {
		ln = &maxLineLenListener{Listener: ln, limit: s.opts.MaxLineLength}
	}
	if s.opts.LoginGreeting != "" {
		ln = &greetingListener{Listener: ln, greeting: s.opts.LoginGreeting}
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

// testSessionID stands in for the login proxy's preamble; empty in production.
var testSessionID string

func (s *Server) newSession(c *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
	sess := &session{srv: s, imapConn: c, enabledCaps: c.EnabledCaps}
	sess.metadataOn = s.metadataForClient(remoteIP(c.NetConn()))
	if pc := unwrapPreambleConn(c.NetConn()); pc != nil {
		sess.sid = pc.SessionID
		if sess.sid == "" {
			// The proxy did not carry one. A connection without an id is still
			// a holder, and an anonymous holder is what cost three rounds of
			// diagnosis (#1670).
			sess.sid = locks.NewID()
		}
		if err := sess.completeLogin(&protocol.AuthResponse{
			Result:        protocol.AuthOK,
			Username:      pc.Username,
			Home:          pc.Home,
			MailLoc:       pc.MailLoc,
			Groups:        pc.Groups,
			QuotaRules:    pc.QuotaRules,
			QuotaOverFlag: pc.QuotaOverFlag,
			VolatileDir:   pc.VolatileDir,
			MailboxFormat: pc.MailboxFormat,
			IndexDir:      pc.IndexDir,
			ControlDir:    pc.ControlDir,
			AltDir:        pc.AltDir,
			MailPath:      pc.MailPath,
			InboxPath:     pc.InboxPath,
		}); err != nil {
			return nil, nil, err
		}
		pw := pc.TakePassword()
		sess.unlockUserKey(pw)
		gd := &imapserver.GreetingData{PreAuth: true}
		if pc.Muxed() {
			sess.mux = pc
			c.OnTaggedResponse(sess.taggedResponseWritten)
			rs, err := sess.startSnapshots(pc, len(pw) > 0)
			if err != nil {
				return nil, nil, err
			}
			gd.Resume = rs
		}
		return &timedSession{s: sess}, gd, nil
	}
	return &timedSession{s: sess}, &imapserver.GreetingData{PreAuth: false}, nil
}

// unwrapPreambleConn walks the net.Conn wrapper chain looking for a
// *loginproto.PreambleConn via Unwrap().
func unwrapPreambleConn(c net.Conn) *loginproto.PreambleConn {
	type unwrapper interface{ Unwrap() net.Conn }
	for c != nil {
		if pc, ok := c.(*loginproto.PreambleConn); ok {
			return pc
		}
		uw, ok := c.(unwrapper)
		if !ok {
			return nil
		}
		c = uw.Unwrap()
	}
	return nil
}

// ---- session ---------------------------------------------------------------

type session struct {
	srv      *Server
	imapConn *imapserver.Conn
	userInfo *mailbox.UserInfo
	sid      string // cross-service correlation ID from login-proxy
	// mux is the multiplexed stream to the login pod, nil on a plain one.
	mux *loginproto.PreambleConn
	// snap is the snapshot bookkeeping for a login pod that resumes sessions.
	snap snapState
	// compressHanded: a COMPRESS was handed to the login pod, which from then
	// on needs to know where each tagged reply ends.
	compressHanded atomic.Bool
	// inboxGUID* caches the INBOX identity for server-wide annotations.
	inboxGUIDVal [16]byte
	inboxGUIDOK  bool
	// backingOf maps a selected virtual mailbox's backing ids to the folders
	// they name, built once per selection rather than once per message.
	backingOf map[uint32]backingFolder
	// virtualMoved says a sync rewrote the selected virtual mailbox: a pass
	// that only removed records leaves its modseq where it was.
	virtualMoved bool
	// liveRelay is a relayed SASL exchange this session started; cancelled on
	// teardown so an aborted AUTHENTICATE frees the service's half at once.
	liveRelay *authrelay.RelayServer
	// box / mbox / subs alias the personal namespace handle. Cross-namespace
	// ops route through s.dispatch() and use the resulting handle instead.
	box  mailbox.UserMailbox
	mbox mailbox.Box
	subs *subs.Store

	limitIP string
	// keyRelease lets go of the user key this session holds under
	// user_key: password; nil otherwise.
	keyRelease func()
	folder     *mailbox.Folder
	// readOnly: the folder was opened by EXAMINE, so nothing may change its
	// state (RFC 9051 §6.3.3). A folder the ACL makes read-only keeps the
	// per-command rights checks, which answer with NOPERM.
	readOnly bool

	// markedCorrupt records folders this session already flagged FSCKD so a
	// FETCH over many corrupt messages marks once, not per message. Keyed
	// by folder ID (stable across mark and clear sites, unlike the name).
	markedCorrupt map[uint64]bool

	// knownMsgs is the server's copy of the client's sequence→message state
	// for the selected folder. Each entry records uid and modseq; the slice
	// index+1 is the IMAP sequence number. Populated at SELECT, updated by
	// Poll, Expunge, and Move. Nil when no folder is selected.
	knownMsgs []sessionMsg
	// syncModSeq is the HighestModSeq seen at the last successful full
	// GetMessages diff. Used as a cheap fast-path: when the index has not
	// advanced past this value and hasPendingExpunge is false, Poll skips
	// the GetMessages call entirely.
	syncModSeq uint64
	// hasPendingExpunge is set when Poll found expunged UIDs but could not
	// deliver * EXPUNGE because allowExpunge was false. The flag bypasses
	// the syncModSeq fast-path on the next Poll call so the expunges are
	// retried as soon as allowExpunge becomes true.
	hasPendingExpunge bool
	// knownKeywords tracks keyword flags announced to the client in SELECT or
	// via subsequent * FLAGS responses; used to detect new keywords during Poll.
	// Nil when no folder is selected.
	knownKeywords map[string]struct{}
	// recent is the UIDs this session holds as \Recent; claimsRecent is set
	// for a SELECT, which takes new arrivals too, and clear for EXAMINE.
	recent       imaplib.UIDSet
	claimsRecent bool
	// enabledCaps copies the connection's set under its mutex: asked only
	// for a \Recent message, and a yes is kept since ENABLE is one-way.
	enabledCaps func() imaplib.CapSet
	isRev2      bool
	rev2Asked   bool

	// NOTIFY (RFC 5465) state. notifyActive is set by NOTIFY SET and cleared
	// by NOTIFY NONE; while set, unsolicited responses for the selected
	// mailbox are governed by selNew/selExpunge/selFlagChange.
	// selImmediateExpunge distinguishes SELECTED from SELECTED-DELAYED.
	notifyActive        bool
	selNew              bool
	selExpunge          bool
	selFlagChange       bool
	selImmediateExpunge bool
	// notifyWatch monitors non-selected mailboxes named by RFC 5465 §6
	// filters. Nil unless NOTIFY SET requested one. Its activity surfaces
	// as "* STATUS" responses drained by Poll and Idle.
	notifyWatch *notifyWatcher

	// ops runs this user's mutations and the quota, index and events after
	// them (#2207); set at login.
	ops *mailops.Ops

	// What the tail of a STORE cost, filled by writeFlagsBatch and read by the
	// timing line Store defers. Split because the two halves have different
	// cures: one lock for every rename, one lock per name recorded (#1646).
	storeRenameMS int64
	storeNameMS   int64
	storeRenamed  int

	// namespaces holds the per-namespace storage handles keyed by prefix;
	// the personal namespace has key "". Declared-only namespaces are
	// absent - dispatch() catches them via the wire-spec list.
	namespaces map[string]*nsHandle
	// primary is the personal namespace handle; equals namespaces[""].
	primary *nsHandle
	// ownerHandles caches owner-templated namespace handles built on demand,
	// keyed by prefix + owner. Bounded and closed at teardown (dispatch.go).
	ownerHandles map[string]*nsHandle
	// folderNS is the namespace handle of the selected folder, captured at
	// SELECT so folder-bound ops route without re-parsing the name. Nil
	// means s.primary.
	folderNS *nsHandle

	// savedSearchUIDs is the last SEARCH RETURN SAVE result (RFC 5182);
	// substituted for $ in later commands.
	savedSearchUIDs imaplib.UIDSet

	// specialUse persists per-user RFC 6154 overrides set via CREATE
	// (USE ...) and resolves folder→attr for LIST. Personal namespace only.
	specialUse *specialuse.Store
	// metadataOn: METADATA is offered to this client, decided once from its
	// address when the connection opens.
	metadataOn bool

	statsDeleted    int
	statsExpunged   int
	statsFetchHdr   int
	statsFetchHdrB  int64
	statsFetchBody  int
	statsFetchBodyB int64
}

// folderBox returns the UserMailbox backing s.folder. Returns s.box
// (personal alias) when no folder is selected or when the selected
// folder happens to be in the personal namespace.
func (s *session) folderBox() mailbox.UserMailbox {
	if s.folderNS != nil {
		return s.folderNS.box
	}
	return s.box
}

// folderMailbox is s.folder's two halves together, which is what a read asks:
// a record either resolves to a body or is reported (#1715).
func (s *session) folderMailbox() mailbox.Box {
	if s.folderNS != nil && s.folderNS.mbox != nil {
		return s.folderNS.mbox
	}
	return s.mbox
}

var _ imapserver.SessionIMAP4rev2 = (*session)(nil)

// emitMailboxChange is fire-and-forget: events are advisory wake-ups for
// IDLE sessions on other pods, the authoritative state is already on disk.
// A 1-second timeout keeps a slow locks server from stalling the command.
// f identifies the folder for the FTS hook, which needs its GUID; the event
// bus needs only the name, so a folder without a resolvable GUID still wakes
// IDLE sessions (#1183).
func (s *session) emitMailboxChange(f *mailbox.Folder, eventType locks.EventType, uid uint32) {
	s.emitMailboxChangeSized(f, eventType, uid, 0, [16]byte{})
}

// pendingStore is one message a STORE touched: what the index settled on, and
// the file it was in when the command started.
type pendingStore struct {
	seqNum   uint32
	uid      uint32
	newFlags []string
	newKW    []string
	filename string
	altTier  bool
}

// writeFlagsToStorage hands the settled flag set to the driver that keeps it,
// through the one operation both writers share (#1724).
func (s *session) writeFlagsToStorage(pending []pendingStore) {
	writes := make([]mailbox.FlagWrite, 0, len(pending))
	for i := range pending {
		p := &pending[i]
		if p.filename == "" {
			continue
		}
		writes = append(writes, mailbox.FlagWrite{
			UID: p.uid, Filename: p.filename, Flags: p.newFlags, Keywords: p.newKW,
		})
	}
	renameStart := time.Now()
	results := s.folderMailbox().WriteFlags(s.folder, s.folder.Name, writes)
	s.storeRenameMS = time.Since(renameStart).Milliseconds()

	nameStart := time.Now()
	s.storeRenamed = renamedCount(writes, results)
	s.storeNameMS = time.Since(nameStart).Milliseconds()
}

// renamedCount is how many messages the store holds under a new name. Keyed by
// uid: the writer skips what it cannot name, so position does not line up.
func renamedCount(writes []mailbox.FlagWrite, results []mailbox.FlagWriteResult) int {
	sent := make(map[uint32]string, len(writes))
	for _, w := range writes {
		sent[w.UID] = w.Filename
	}
	renamed := 0
	for _, res := range results {
		was, known := sent[res.UID]
		if res.Err == nil && known && res.Filename != was {
			renamed++
		}
	}
	return renamed
}

// emitMailboxChangeSized is emitMailboxChange for a caller that knows how large
// the message was, so the usage moves by it instead of a recount (#1548).
func (s *session) emitMailboxChangeSized(f *mailbox.Folder, eventType locks.EventType, uid, vsize uint32, guid [16]byte) {
	s.emitMailboxChangeIn(s.folderMailbox(), f, eventType, uid, vsize, guid)
}

// emitMailboxChangeIn is the same for a folder of box, which need not be the
// selected one's: box's store names the event (#2600).
func (s *session) emitMailboxChangeIn(box mailbox.Box, f *mailbox.Folder, eventType locks.EventType, uid, vsize uint32, guid [16]byte) {
	if s.ops == nil {
		return
	}
	s.ops.CommittedIn(box, f, eventType, uid, vsize, guid)
}

// emitMailboxList publishes a change to the folder list; it can run before
// the session has its layer, while a login makes configured mailboxes.
func (s *session) emitMailboxList(eventType locks.EventType, payload string) {
	mailops.New(s.mailopsConfig(), nil, s.userInfo).EmitList(eventType, payload)
}

func (s *session) Close() error {
	if s.keyRelease != nil {
		s.keyRelease()
	}
	s.cancelRelay()
	s.cloneFlushFinal()
	s.stopNotifyWatch()
	if s.srv.opts.ConnLimit != nil && s.userInfo != nil {
		s.srv.opts.ConnLimit.Release(s.userInfo.Username, s.limitIP)
	}
	if s.srv.opts.LogoutFormat != "" && s.userInfo != nil {
		msg := formatLogoutMsg(s.srv.opts.LogoutFormat, map[string]string{
			"deleted":          strconv.Itoa(s.statsDeleted),
			"expunged":         strconv.Itoa(s.statsExpunged),
			"fetch_hdr_count":  strconv.Itoa(s.statsFetchHdr),
			"fetch_hdr_bytes":  strconv.FormatInt(s.statsFetchHdrB, 10),
			"fetch_body_count": strconv.Itoa(s.statsFetchBody),
			"fetch_body_bytes": strconv.FormatInt(s.statsFetchBodyB, 10),
		})
		slog.Info("imap: logout", "sid", s.sid, "user", s.userInfo.Username, "stats", msg)
	}
	s.autoexpunge()
	if s.srv.opts.MetadataDict != nil && s.userInfo != nil {
		dict.ReleaseUser(s.srv.opts.MetadataDict, s.metadataOps())
	}
	// tears down every per-namespace box+idx, including the personal handle.
	s.closeHandles()
	return nil
}

func formatLogoutMsg(format string, vars map[string]string) string {
	var sb strings.Builder
	i := 0
	for i < len(format) {
		if format[i] != '%' || i+2 >= len(format) || format[i+1] != '{' {
			sb.WriteByte(format[i])
			i++
			continue
		}
		end := strings.IndexByte(format[i:], '}')
		if end < 0 {
			sb.WriteByte(format[i])
			i++
			continue
		}
		key := format[i+2 : i+end]
		if v, ok := vars[key]; ok {
			sb.WriteString(v)
		} else {
			sb.WriteString(format[i : i+end+1])
		}
		i += end + 1
	}
	return sb.String()
}

func (s *session) Login(username, password string) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Login")
	// The LOGIN command is a PLAIN login (#2830).
	if !s.offers(sasl.Plain) {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Code: imaplib.ResponseCodeCannot, Text: "LOGIN is disabled: PLAIN is not offered"}
	}
	res, err := s.authenticate("", username, password)
	if err != nil {
		s.delayFailure()
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Invalid credentials"}
	}
	if err := s.completeLogin(res); err != nil {
		return err
	}
	// A master login by separator ("user*master") carries the master's
	// password: the auth answer, not the command, says it is one.
	if !protocol.Impersonated(res.Fields) {
		s.unlockUserKey([]byte(password))
	}
	return nil
}

// delayFailure sleeps for opts.FailureDelay before an auth failure
// surfaces, so wire timing carries no information about whether the
// user exists.
func (s *session) delayFailure() {
	if d := s.srv.opts.FailureDelay; d > 0 {
		time.Sleep(d)
	}
}

// AuthenticateMechanisms advertises the SASL mechanisms this session
// implements. PLAIN is unconditional; OAUTHBEARER/XOAUTH2 require a
// configured OAuth provider; SCRAM requires a passdb with SCRAM verifiers.
// The PLUS variants additionally require TLS 1.3+ for the RFC 9266
// exporter.
func (s *session) AuthenticateMechanisms() []string {
	var out []string
	// auth.mechanisms cuts what the service offers, and this list (#2830).
	if s.offers(sasl.Plain) {
		out = append(out, sasl.Plain)
	}
	if s.srv.opts.OAuth2Enabled {
		for _, m := range []string{sasl.OAuthBearer, sasl.XOAuth2} {
			if s.offers(m) {
				out = append(out, m)
			}
		}
	}
	// The service says which SCRAM mechanisms exist, because it runs them: a
	// session that answered from its own chain would advertise what it cannot
	// relay once the chain is gone (#1733).
	for _, mech := range s.relayMechanisms() {
		if strings.HasSuffix(mech, "-PLUS") && s.tlsExporter() == nil {
			continue
		}
		out = append(out, mech)
	}
	return out
}

// relayMechanisms are the SCRAM mechanisms the auth service announced; the
// session holds no verifier of its own (#1733).
func (s *session) relayMechanisms() []string {
	relay := s.srv.opts.AuthRelay
	if relay == nil {
		return nil
	}
	var out []string
	for _, mech := range relay.Mechanisms() {
		if strings.HasPrefix(mech, "SCRAM-") {
			out = append(out, mech)
		}
	}
	return out
}

// Authenticate returns the SASL server for the requested mechanism.
// OAUTHBEARER routes the bearer token through the regular Authenticator
// (the OAuth passdb extracts it from the password field). SCRAM variants
// route through the lookup interfaces; no plain password is compared.
func (s *session) Authenticate(mech string) (sasl.Server, error) {
	if !s.offers(mech) {
		return nil, &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "SASL mechanism not supported"}
	}
	switch mech {
	case sasl.Plain:
		return sasl.NewPlainServer(s.authenticatePlainSASL), nil
	case sasl.OAuthBearer:
		if !s.srv.opts.OAuth2Enabled {
			return nil, &imaplib.Error{
				Type: imaplib.StatusResponseTypeNo,
				Text: "SASL mechanism not supported",
			}
		}
		return oauth2.NewOAuthBearerSASLServer(s.authenticateOAuthBearer), nil
	case sasl.XOAuth2:
		if !s.srv.opts.OAuth2Enabled {
			return nil, &imaplib.Error{
				Type: imaplib.StatusResponseTypeNo,
				Text: "SASL mechanism not supported",
			}
		}
		return oauth2.NewXOAuth2SASLServer(s.authenticateXOAuth2), nil
	case sasl.ScramSha256, sasl.ScramSha256Plus, sasl.ScramSha1, sasl.ScramSha1Plus:
		return s.scramServer(mech)
	}
	return nil, &imaplib.Error{
		Type: imaplib.StatusResponseTypeNo,
		Text: "SASL mechanism not supported",
	}
}

// cancelRelay abandons a relayed exchange this session started and did not
// finish. Idempotent, so the teardown path may always call it.
func (s *session) cancelRelay() {
	if s.liveRelay == nil {
		return
	}
	s.liveRelay.Cancel()
	s.liveRelay = nil
}

// verifyBearer validates a bearer token in the auth service: a token checked
// in two places is two places to keep in step (#1733).
func (s *session) verifyBearer(username, token string) (*protocol.AuthResponse, error) {
	return s.authenticate("", username, token)
}

// scramServer runs a SCRAM mechanism in the auth service; the session holds no
// verifier of its own (#1733).
func (s *session) scramServer(mech string) (sasl.Server, error) {
	unsupported := &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "SASL mechanism not supported"}
	var cb []byte
	if strings.HasSuffix(mech, "-PLUS") {
		if cb = s.tlsExporter(); cb == nil {
			return nil, &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Channel binding unavailable"}
		}
	}
	relay := s.srv.opts.AuthRelay
	if relay == nil {
		return nil, unsupported
	}
	// Held so an AUTHENTICATE the client aborts frees the service's half at
	// once, rather than waiting out its deadline there (#1733).
	s.cancelRelay()
	srv := authrelay.NewRelayServer(relay, mech, "imap", remoteIP(s.imapConn.NetConn()), loginproto.LocalIP(s.imapConn.NetConn()), s.sessionID(), cb)
	srv.OnSuccess = func(res *authrelay.AuthResult) error { return s.completeLogin(res.Response()) }
	s.liveRelay = srv
	return srv, nil
}

// tlsExporter returns the 32-byte RFC 9266 exporter output used as
// SCRAM-PLUS channel binding, or nil when the conn is not TLS 1.3+.
func (s *session) tlsExporter() []byte {
	netConn := s.imapConn.NetConn()
	if netConn == nil {
		return nil
	}
	tc, ok := netConn.(*tls.Conn)
	if !ok {
		return nil
	}
	state := tc.ConnectionState()
	if state.Version < tls.VersionTLS13 {
		return nil
	}
	out, err := state.ExportKeyingMaterial("EXPORTER-Channel-Binding", nil, 32)
	if err != nil {
		return nil
	}
	return out
}

// authenticateOAuthBearer translates (Username, Token) into the chain's
// Authenticate call. Wire-shape concerns (GS2 parsing, RFC 7628 JSON
// error blob) live inside go-sasl.
func (s *session) authenticateOAuthBearer(opts sasl.OAuthBearerOptions) *sasl.OAuthBearerError {
	res, err := s.verifyBearer(opts.Username, opts.Token)
	if err != nil || res == nil || res.Result != protocol.AuthOK {
		s.delayFailure()
		return &sasl.OAuthBearerError{
			Status:  "invalid_token",
			Schemes: "bearer",
		}
	}
	if err := s.completeLogin(res); err != nil {
		return &sasl.OAuthBearerError{
			Status:  "invalid_token",
			Schemes: "bearer",
		}
	}
	return nil
}

// authenticateXOAuth2 is the XOAUTH2 callback. Same token validation
// path as OAUTHBEARER; only the wire format differs.
func (s *session) authenticateXOAuth2(opts sasl.XOAuth2Options) *sasl.OAuthBearerError {
	res, err := s.verifyBearer(opts.Username, opts.Token)
	if err != nil || res == nil || res.Result != protocol.AuthOK {
		s.delayFailure()
		return &sasl.OAuthBearerError{
			Status:  "invalid_token",
			Schemes: "bearer",
		}
	}
	if err := s.completeLogin(res); err != nil {
		return &sasl.OAuthBearerError{
			Status:  "invalid_token",
			Schemes: "bearer",
		}
	}
	return nil
}

// authenticatePlainSASL handles AUTHENTICATE PLAIN. authzid carries the
// impersonation target (master-user model); empty or equal-to-authid
// falls back to the regular login path. Without a MasterAuthenticator a
// distinct authzid is rejected with no detail given to the client.
func (s *session) authenticatePlainSASL(authzid, authid, password string) error {
	invalid := &imaplib.Error{
		Type: imaplib.StatusResponseTypeNo,
		Text: "Invalid credentials",
	}
	res, err := s.authenticate(authzid, authid, password)
	if err != nil {
		s.delayFailure()
		return invalid
	}
	if err := s.completeLogin(res); err != nil {
		return err
	}
	// A master login carries the master's password, which opens no user key;
	// the auth answer says it is one, whether by authzid or by separator.
	if !protocol.Impersonated(res.Fields) && (authzid == "" || authzid == authid) {
		s.unlockUserKey([]byte(password))
	}
	return nil
}

// completeLogin runs the post-auth setup shared by LOGIN and AUTHENTICATE.
// res carries the resolved username and userdb fields needed to open the
// per-namespace storage handles.
// errNoAuthService is what a session answers when no auth service is wired: a
// startup check refuses that config, so reaching it is a bug, not a state.
var errNoAuthService = errors.New("imap: no auth service configured")

// authenticate runs a password login in the auth service. authzid is the
// impersonation target: empty for an ordinary login, the master's target else.
func (s *session) authenticate(authzid, authid, password string) (*protocol.AuthResponse, error) {
	relay := s.srv.opts.AuthRelay
	if relay == nil {
		return nil, errNoAuthService
	}
	res, err := relay.AuthenticateAs(authzid, authid, password, "imap", remoteIP(s.imapConn.NetConn()), loginproto.LocalIP(s.imapConn.NetConn()), s.sessionID())
	if err != nil {
		return nil, err
	}
	return res.Response(), nil
}

func (s *session) completeLogin(res *protocol.AuthResponse) error {
	resolver := s.srv.opts.Resolver
	if resolver == nil {
		resolver = &mailbox.Resolver{}
	}
	userInfo, err := resolver.UserInfo(res.Username, res.Home)
	if err != nil {
		slog.Warn("imap: login refused", "sid", s.sid, "user", res.Username, "err", err)
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Code: imaplib.ResponseCodeAuthenticationFailed, Text: "Authentication failed."}
	}
	userInfo.Groups = res.Groups
	userInfo.ACLUser = res.ACLUser
	userInfo.ACLGroups = res.ACLGroups
	userInfo.QuotaRules = res.QuotaRules
	userInfo.QuotaOverFlag = res.QuotaOverFlag
	userInfo.SessionID = s.sid
	if userInfo.SessionID == "" {
		// testSessionID is the seam that plants a known id (#1652); with none
		// planted the session mints its own, because no path may reach storage
		// without one (#1670).
		userInfo.SessionID = testSessionID
	}
	if userInfo.SessionID == "" {
		userInfo.SessionID = locks.NewID()
	}
	s.sid = userInfo.SessionID
	locErr, drvErr := mailbox.ApplyUserdb(userInfo, mailbox.UserdbOverrides{
		VolatileDir:  res.VolatileDir,
		IndexDir:     res.IndexDir,
		ControlDir:   res.ControlDir,
		AltDir:       res.AltDir,
		MailPath:     res.MailPath,
		InboxPath:    res.InboxPath,
		MailLocation: res.MailLoc,
		Driver:       res.MailboxFormat,
	})
	if locErr != nil {
		slog.Warn("imap: mail_location parse failed; using global mailbox backend",
			"user", userInfo.Username, "mail_location", res.MailLoc, "err", locErr)
	}
	if drvErr != nil {
		slog.Warn("imap: userdb named a storage driver we do not have; using the one from mail_location",
			"user", userInfo.Username, "mail_driver", res.MailboxFormat, "err", drvErr)
	}

	if lim := s.srv.opts.ConnLimit; lim != nil {
		ip := remoteIP(s.imapConn.NetConn())
		if !lim.Acquire(userInfo.Username, ip) {
			slog.Warn("imap: connection limit reached", "sid", s.sid, "user", userInfo.Username, "ip", ip, "result", "fail")
			return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Too many simultaneous connections"}
		}
		s.limitIP = ip
	}

	s.userInfo = userInfo
	// The quota mirror keeps this user's pending value until the last session
	// of theirs closes, which is where it is flushed.
	s.srv.opts.QuotaClone.Acquire(userInfo.Username)
	// The annotation dict may hold this user's rows in memory; it holds them
	// for the session, not for the life of the process.
	if s.srv.opts.MetadataDict != nil {
		if err := dict.AcquireUser(s.srv.opts.MetadataDict, s.metadataOps()); err != nil {
			slog.Warn("imap: annotation dict refused the user", "sid", s.sid, "user", userInfo.Username, "err", err)
		}
	}

	handles, primary, err := s.openHandles(userInfo)
	if err != nil {
		slog.Error("imap: namespace handle init failed", "user", userInfo.Username, "err", err)
		if s.srv.opts.ConnLimit != nil {
			s.srv.opts.ConnLimit.Release(userInfo.Username, s.limitIP)
		}
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Internal error"}
	}
	s.namespaces = handles
	s.primary = primary
	s.box = primary.box
	s.mbox = primary.mailbox()
	s.subs = primary.subs

	s.ops = mailops.New(s.mailopsConfig(), s.mbox, userInfo)
	s.ops.Quota.LoginOverStatus()

	owner := locks.Owner(userInfo.Username, userInfo.LockID())
	s.specialUse = specialuse.New(
		userInfo.Home, userInfo.Username, owner, s.srv.opts.Locker,
		s.srv.opts.SpecialUseDefaults)

	// Audit log. master_user is non-empty only on the impersonation path;
	// emitted for all logins so SIEM sees one log shape.
	master, _ := res.Fields.Get("master_user")
	slog.Info("imap: login",
		"sid", s.sid,
		"user", userInfo.Username,
		"master_user", master,
		"remoteIP", remoteIP(s.imapConn.NetConn()),
		"result", "ok",
	)
	return nil
}

func remoteIP(c net.Conn) string {
	if c == nil {
		return ""
	}
	if tcp, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		return tcp.IP.String()
	}
	return c.RemoteAddr().String()
}

func (s *session) Select(name string, opts *imaplib.SelectOptions) (*imaplib.SelectData, error) {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Select")
	s.viewChanging()
	tSelect := time.Now()
	h, rel, err := s.dispatch(name)
	if err != nil {
		return nil, err
	}
	exists, err := h.mailbox().FolderExists(rel)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCodeNonExistent,
			Text: "No such mailbox",
		}
	}
	if err := s.requireRight(h, rel, mailbox.RightRead); err != nil {
		return nil, err
	}
	readOnly, err := s.selectReadOnly(h, rel)
	if err != nil {
		return nil, err
	}
	tOpen := time.Now()
	f, err := h.mailbox().Folder(rel, uint32(time.Now().Unix()))
	if err != nil {
		return nil, err
	}
	slog.Debug("imap: select timing open_ms", "folder", rel, "open_ms", time.Since(tOpen).Milliseconds())
	if n, ferr := h.mailbox().FillSizeless(f); ferr != nil {
		slog.Warn("imap: sizes not filled", "folder", rel, "err", ferr)
	} else if n > 0 {
		slog.Info("imap: records took the size their storage holds",
			"user", s.username(), "folder", rel, "filled", n)
	}
	if refreshed := s.dboxHealIfCorrupt(h, rel, f); refreshed != nil {
		f = refreshed
	}
	if refreshed := s.dboxRestoreIfIndexLost(h, rel, f); refreshed != nil {
		f = refreshed
	}
	// Mail stored before per-message GUIDs carries none, so stamp it once here.
	// Not fatal: the folder stays pending and every other operation works.
	if err := h.mailbox().BackfillGUIDs(f, rel); err != nil {
		slog.Warn("imap: guid backfill failed", "folder", rel, "err", err)
	}
	s.folder = f
	s.folderNS = h
	s.readOnly = opts != nil && opts.ReadOnly
	s.snap.selected = name
	s.backingOf = nil // another selection, another set of backing folders
	// A selection starts $ empty (RFC 5182 §2.1).
	s.savedSearchUIDs = nil
	// seed a usage baseline so a quota_warning "under" crossing fires even
	// when the session only deletes mail.
	if s.ops != nil {
		s.ops.Quota.SeedSnap()
	}
	tWarden := time.Now()
	s.pushWardenSelect(name)
	slog.Debug("imap: select timing warden_ms", "folder", rel, "warden_ms", time.Since(tWarden).Milliseconds())

	tGetMsgs := time.Now()
	msgs, err := readMessages(h.mailbox(), f.ID)
	slog.Debug("imap: select timing getmsgs_ms", "folder", rel, "getmsgs_ms", time.Since(tGetMsgs).Milliseconds(), "total_ms", time.Since(tSelect).Milliseconds())
	if err != nil {
		return nil, fmt.Errorf("imap: select getmsgs %s: %w", rel, err)
	}
	s.knownMsgs = make([]sessionMsg, len(msgs))
	for i, m := range msgs {
		s.knownMsgs[i] = sessionMsg{uid: m.UID, modseq: m.ModSeq}
	}
	s.selectRecent(f, msgs, opts != nil && opts.ReadOnly)
	s.syncModSeq = f.HighestModSeq
	s.hasPendingExpunge = false
	sysFlags := []imaplib.Flag{
		imaplib.FlagAnswered, imaplib.FlagFlagged,
		imaplib.FlagDeleted, imaplib.FlagSeen, imaplib.FlagDraft,
	}
	allFlags := sysFlags
	s.knownKeywords = make(map[string]struct{})
	if kws, err := h.mailbox().Keywords(f.ID); err == nil {
		for _, kw := range kws {
			allFlags = append(allFlags, imaplib.Flag(kw))
			s.knownKeywords[kw] = struct{}{}
		}
	}
	data := &imaplib.SelectData{
		Flags:          allFlags,
		PermanentFlags: append(allFlags, imaplib.Flag(`\*`)),
		NumMessages:    uint32(len(msgs)),
		NumRecent:      s.numRecent(),
		UIDValidity:    f.UIDValidity,
		UIDNext:        imaplib.UID(f.NextUID),
		HighestModSeq:  f.HighestModSeq,
		MailboxID:      mailbox.FormatObjectID(f.GUID), // RFC 8474 OBJECTID
		ReadOnly:       readOnly,
	}
	// QRESYNC SELECT (RFC 7162 §3.2): on matching UIDVALIDITY, reply with
	// VANISHED (EARLIER) for the uids expunged since the client's modseq, within
	// its known uids; from the folder when the history no longer reaches it.
	if opts != nil && opts.QResync != nil && opts.QResync.UIDValidity == f.UIDValidity {
		vset, vErr := vanishedSince(h.mailbox(), f.ID, opts.QResync.ModSeq, opts.QResync.KnownUIDs, f.NextUID, msgs)
		if vErr != nil {
			return nil, vErr
		}
		if len(vset) > 0 {
			data.Vanished = vset
		}
	}
	return data, nil
}

// refuseReadOnly answers a command that would change the selected folder when
// that folder is read-only.
func (s *session) refuseReadOnly() error {
	if !s.readOnly {
		return nil
	}
	return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Mailbox is read-only"}
}

func (s *session) Unselect() error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Unselect")
	s.viewChanged()
	s.snap.selected = ""
	s.folder = nil
	s.folderNS = nil
	s.readOnly = false
	s.knownMsgs = nil
	s.syncModSeq = 0
	s.hasPendingExpunge = false
	s.knownKeywords = nil
	s.recent, s.claimsRecent = nil, false
	s.pushWardenSelect("")
	return nil
}

func (s *session) Create(name string, opts *imaplib.CreateOptions) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Create")
	h, rel, err := s.dispatch(name)
	if err != nil {
		return err
	}
	if err := s.requireRightOnParent(h, rel, mailbox.RightCreate); err != nil {
		return err
	}
	// A virtual mailbox is its configuration file: making one here would
	// leave a mailbox with no rule, so the namespace says no (#1986).
	if _, virtualNS := mailbox.Driver(h.box).(virtualConfigured); virtualNS {
		return &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCodeCannot,
			Text: "a virtual mailbox is created by its configuration file",
		}
	}
	if err := s.ops.CreateFolder(h.mailbox(), rel, name); err != nil {
		return createError(err)
	}
	if err := s.afterCreate(h, rel, name); err != nil {
		return err
	}
	// CREATE-SPECIAL-USE (RFC 6154 §3): record the requested use attr for
	// later LIST replies. The RFC allows one attr per folder; honour the
	// first, ignore the rest. Personal namespace only.
	if opts != nil && len(opts.SpecialUse) > 0 && s.specialUse != nil && h == s.primary {
		if err := s.specialUse.Set(rel, opts.SpecialUse[0]); err != nil {
			slog.Warn("imap: special_use persist failed",
				"folder", name, "attr", string(opts.SpecialUse[0]), "err", err)
		}
	}
	return nil
}

// createError answers a refused creation: quota_mailbox_count with LIMIT, a
// name the store refuses as a client error.
func createError(err error) error {
	if errors.Is(err, mailboxcreate.ErrLimit) {
		return &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCode("LIMIT"),
			Text: "Maximum number of mailboxes reached",
		}
	}
	return nameError(err)
}

// nameError converts a folder-name refusal from the storage layer into a
// protocol answer. Anything the library does not recognise as an *imap.Error
// becomes NO [SERVERBUG] "Internal server error", which tells the client the
// server is broken and sends the operator hunting a crash that never happened
// -- the name was simply invalid (#1072).
func nameError(err error) error {
	if err == nil || !errors.Is(err, mailbox.ErrInvalidFolderName) {
		return err
	}
	return &imaplib.Error{
		Type: imaplib.StatusResponseTypeNo,
		Code: imaplib.ResponseCodeCannot,
		Text: "Invalid mailbox name",
	}
}

func (s *session) Delete(name string) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Delete")
	h, rel, err := s.dispatch(name)
	if err != nil {
		return err
	}
	if s.isVirtualName(name) {
		return errVirtualCannot("a virtual mailbox is removed with its configuration file")
	}
	// RFC 9051 6.3.5: DELETE of INBOX is refused. The name is legitimate
	// everywhere else, so the refusal belongs to the destructive verb rather
	// than to name validation -- on maildir INBOX *is* the mail root, and
	// removing it takes every message and the root index (#1063).
	if strings.EqualFold(rel, "INBOX") {
		return &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCodeCannot,
			Text: "INBOX cannot be deleted",
		}
	}
	// A mailbox that is not there is refused, not reported as deleted
	// (RFC 9051 §6.3.5, code from RFC 5530). The client asked for it to be
	// gone and it is gone, so the difference looks academic -- but a cleanup
	// that deletes the wrong name reporting success is how a mailbox being
	// destroyed by an unidentified caller stayed unidentified (#1063, #1066).
	//
	// Existence before rights, as SELECT does at line 986: the same answer to
	// the same question, rather than two orders for a client to reason about.
	exists, err := h.box.FolderExists(rel)
	if err != nil {
		return err
	}
	if !exists {
		return &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCodeNonExistent,
			Text: "No such mailbox",
		}
	}
	if err := s.requireRight(h, rel, mailbox.RightDeleteMailbox); err != nil {
		return err
	}
	// Closed before it goes, as the reference does: the poll after the command
	// would reopen it and mint a new index with a new UIDVALIDITY (#2084).
	selected := s.folder != nil && s.folderNS == h && s.folder.Name == rel
	if selected {
		s.Unselect() //nolint:errcheck // it only clears session state
	}
	if err := s.ops.DeleteFolder(h.mailbox(), h.folderACL(), rel, name); err != nil {
		var busy *mailops.FolderBusyError
		if errors.As(err, &busy) {
			// Mail kept arriving while it was being deleted: the mailbox is
			// in use, and a later DELETE may succeed (RFC 5530 INUSE).
			return &imaplib.Error{
				Type: imaplib.StatusResponseTypeNo,
				Code: imaplib.ResponseCodeInUse,
				Text: "New mail kept arriving while the mailbox was being deleted, try again",
			}
		}
		return nameError(err)
	}
	// The command is answered first, then the session ends, as the reference
	// ends one whose selected mailbox is gone (#2084).
	if selected && s.imapConn != nil {
		conn := s.imapConn
		conn.AfterResponse(func() { _ = conn.Bye("Selected mailbox was deleted, have to disconnect.") })
	}
	return nil
}

func (s *session) Rename(oldName, newName string, _ *imaplib.RenameOptions) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Rename")
	if strings.EqualFold(oldName, "INBOX") {
		return s.renameInbox(newName)
	}
	if s.isVirtualName(oldName) || s.isVirtualName(newName) {
		return errVirtualCannot("a virtual mailbox is renamed with its configuration directory")
	}
	hOld, relOld, err := s.dispatch(oldName)
	if err != nil {
		return err
	}
	hNew, relNew, err := s.dispatch(newName)
	if err != nil {
		return err
	}
	if hOld != hNew {
		return &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Text: "RENAME across namespaces is not supported",
		}
	}
	// Same as DELETE: renaming a mailbox that is not there is refused rather
	// than answered OK (RFC 9051 §6.3.6). The two share the lookup and the
	// failure they hide.
	exists, err := hOld.box.FolderExists(relOld)
	if err != nil {
		return err
	}
	if !exists {
		return &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCodeNonExistent,
			Text: "No such mailbox",
		}
	}
	// RENAME requires DELETE on the source plus CREATE on the destination's
	// parent, so move rights can be granted without blanket delete.
	if err := s.requireRight(hOld, relOld, mailbox.RightDeleteMailbox); err != nil {
		return err
	}
	if err := s.requireRightOnParent(hNew, relNew, mailbox.RightCreate); err != nil {
		return err
	}
	if err := s.ops.RenameFolder(hOld.mailbox(), hOld.folderACL(), relOld, relNew, oldName, newName); err != nil {
		return nameError(err)
	}
	return nil
}

// renameInbox implements RFC 3501 §6.3.5 INBOX rename semantics:
// messages are moved to the new mailbox; INBOX itself is cleared but not deleted.
func (s *session) renameInbox(dest string) error {
	// The destination is a name the client chose: its refusal is a client
	// error, as for the source (#1075).
	if err := s.ops.CreateFolder(s.mbox, dest, dest); err != nil {
		return createError(fmt.Errorf("imap/rename-inbox create: %w", err))
	}
	srcFolder, err := s.mbox.Folder("INBOX", 0)
	if err != nil {
		return err
	}
	// The source's records go in one commit, the one they were read in (#1805).
	tx, err := s.mbox.Begin(srcFolder.ID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	msgs, err := tx.Messages(mailbox.SeqSet{})
	if err != nil {
		return err
	}
	// Just created by the line above: there is nothing in the store for it to
	// take (#1875).
	destFolder, err := mailbox.Counting(s.mbox).Folder(dest, uint32(time.Now().Unix()))
	if err != nil {
		return err
	}
	req := mailops.MoveRequest{
		Src: s.mbox, Dst: s.mbox, SrcFolder: srcFolder, DstFolder: destFolder,
		SrcName: "INBOX", DstName: dest, Msgs: msgs,
	}
	moved, err := s.ops.MoveIn(req)
	// What landed leaves INBOX even when a later message failed.
	s.ops.ExpungeMoved(req, tx, moved)
	if err != nil {
		return fmt.Errorf("imap/rename-inbox: %w", err)
	}
	return nil
}

func (s *session) Subscribe(name string) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Subscribe")
	h, rel, err := s.dispatch(name)
	if err != nil {
		return err
	}
	// Before the name is judged or anything is written: the definition
	// directory a virtual namespace reads may be shared and read-only.
	if _, virtualNS := mailbox.Driver(h.box).(virtualConfigured); virtualNS {
		return errVirtualCannot("a virtual mailbox is not subscribed to")
	}
	// Existence is deliberately not checked: RFC 9051 6.3.7 allows subscribing
	// to a mailbox that does not exist yet, and clients rely on it. The name
	// itself still has to be one this server would accept somewhere -- storing
	// ".." produces a subscription no command can ever act on, and LSUB would
	// hand it back to the client as though it meant something (#1075).
	if err := mailbox.CheckName(h.box, rel); err != nil {
		return nameError(err)
	}
	// A subscription is the subscriber's state, so it is kept by the namespace
	// that keeps subscriptions -- normally the caller's own -- under the
	// client-visible name, not in the store of whoever owns the mailbox.
	store, key, err := s.subsTarget(h.visiblePrefix() + rel)
	if err != nil {
		return err
	}
	if err := store.Add(key); err != nil {
		return fmt.Errorf("imap: subscribe %q: %w", name, err)
	}
	s.ops.Subscribed(name, true)
	return nil
}

func (s *session) Unsubscribe(name string) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Unsubscribe")
	// Deliberately not through dispatch. Removing a row from the list the caller
	// owns is not learning about anyone else's space, so the owner-templated
	// visibility gate (#1138) must not reach it: gated, a peer's own row would
	// be one nothing could remove. Resolving the storing namespace needs no
	// owner lookup either -- an owner-templated namespace never keeps
	// subscriptions.
	store, key, err := s.subsTarget(s.visibleName(name))
	if err != nil {
		return err
	}
	if err := store.Remove(key); err != nil {
		return fmt.Errorf("imap: unsubscribe %q: %w", name, err)
	}
	s.ops.Subscribed(name, false)
	return nil
}

func (s *session) List(w *imapserver.ListWriter, ref string, patterns []string, opts *imaplib.ListOptions) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "List")
	// The SUBSCRIBED selection implies RETURN (SUBSCRIBED) (RFC 5258 §3.1).
	if opts != nil && opts.SelectSubscribed && !opts.Lsub && !opts.ReturnSubscribed {
		implied := *opts
		implied.ReturnSubscribed = true
		opts = &implied
	}
	if s.srv.opts.ClientWorkarounds&workaroundTBExtraMailboxSep != 0 {
		ref = strings.TrimPrefix(ref, "/")
		for i, p := range patterns {
			patterns[i] = strings.TrimPrefix(p, "/")
		}
	}

	// iterate every implemented namespace (personal first, then by prefix);
	// folders are emitted with the namespace prefix re-attached.
	for _, h := range s.orderedHandles() {
		if err := s.listNamespace(w, h, ref, patterns, opts); err != nil {
			return err
		}
	}

	// A pattern naming an owner-templated space with the owner written out
	// (user/alice/*) materialises that owner's namespace and lists it like
	// any other; a wildcard in the owner segment enumerates nobody -- there
	// is no registry of owners to enumerate (#1139). An owner that does not
	// resolve and an owner whose space is ACL-hidden both yield the same
	// silence, so the #1138 oracle stays closed.
	materialised, err := s.listMaterialisedOwners(w, ref, patterns, opts)
	if err != nil {
		return err
	}

	// Owner-templated subscriptions: their namespace opens no handle until
	// referenced, so the loop above never sees them. The rows are the
	// caller's own list and are always shown; the resolver's visibility
	// answer (#1158) decides only what may be said about the mailbox,
	// never whether the row appears -- hiding here would recreate the
	// invisible-and-unremovable trap UNSUBSCRIBE just escaped.
	if opts != nil && opts.SelectSubscribed {
		if err := s.listTemplatedSubscriptions(w, materialised, ref, patterns, opts); err != nil {
			return err
		}
	}

	// emit namespace-root entries for shared/public (\Noselect
	// \HasChildren) so a top-level LIST shows the namespace even before
	// any sub-folder exists.
	for _, spec := range s.namespaceSpecsForList() {
		if spec.Type == NamespacePersonal || !spec.List.listed() {
			continue
		}
		// The node under the ADVERTISED prefix: for an owner-templated
		// namespace that is the literal head (user), never the template --
		// present even in children mode, as the reference presents its
		// truncated node, so a client walking down from the NAMESPACE answer
		// finds a container, not a hole. \HasChildren is truthful: the
		// caller's own space (user/<self>) always exists. A fixed namespace
		// in children mode keeps its node suppressed -- that is what the
		// mode is for.
		if !isOwnerTemplated(spec) && !spec.List.listsSelf() {
			continue
		}
		// declared-only namespaces get a \Noselect entry; SELECT under
		// them returns NO.
		rootName := strings.TrimSuffix(mailbox.AdvertisedPrefix(spec.Prefix), string(spec.Separator))
		if rootName == "" {
			continue
		}
		if !listMatch(rootName, refPatterns(ref, patterns), byte(spec.Separator)) {
			continue
		}
		attrs := []imaplib.MailboxAttr{
			imaplib.MailboxAttrNoSelect,
			imaplib.MailboxAttrHasChildren,
		}
		if err := w.WriteList(&imaplib.ListData{
			Mailbox: rootName,
			Delim:   spec.Separator,
			Attrs:   attrs,
		}); err != nil {
			return err
		}
	}
	return nil
}

// aclVisibleEntries filters folders by the RFC 4314 lookup right for a
// non-owned namespace. A no-lookup folder that is an ancestor of a visible
// one is kept as a \NoSelect container; every other no-lookup folder is
// dropped. On an ACL read error the folder fails closed (hidden).
func (s *session) aclVisibleEntries(h *nsHandle, entries []mailbox.FolderEntry, sep string) []mailbox.FolderEntry {
	sepByte := byte(h.spec.Separator)
	aclUser, aclGroups := s.userInfo.ACLIdentity()
	lookup := make(map[string]bool, len(entries))
	for _, e := range entries {
		r, err := h.acl.EffectiveFor(e.Name, aclUser, aclGroups, false, sepByte)
		if err != nil {
			slog.Warn("imap: acl list lookup failed", "ns", h.name, "folder", e.Name, "err", err)
			lookup[e.Name] = false
			continue
		}
		lookup[e.Name] = r.Has(mailbox.RightLookup)
	}
	// mark ancestors of visible folders so they survive as \NoSelect.
	visibleAncestor := make(map[string]bool)
	for name, ok := range lookup {
		if !ok {
			continue
		}
		for sep != "" {
			i := strings.LastIndex(name, sep)
			if i < 0 {
				break
			}
			name = name[:i]
			visibleAncestor[name] = true
		}
	}
	out := make([]mailbox.FolderEntry, 0, len(entries))
	for _, e := range entries {
		switch {
		case lookup[e.Name]:
			out = append(out, e)
		case visibleAncestor[e.Name]:
			out = append(out, mailbox.FolderEntry{Name: e.Name, Selectable: false})
		}
	}
	return out
}

// listNamespace emits LIST replies for one namespace's folders.
// Folder names are wire-encoded with the namespace prefix re-attached.
func (s *session) listNamespace(w *imapserver.ListWriter, h *nsHandle, ref string, patterns []string, opts *imaplib.ListOptions) error {
	if !h.spec.List.listed() && !namedByPrefix(h.spec, ref, patterns) {
		return nil
	}
	tList := time.Now()
	entries, err := h.mailbox().ListFolders()
	slog.Debug("imap: list timing listfolders_ms", "listfolders_ms", time.Since(tList).Milliseconds())
	if err != nil {
		return err
	}
	sep := string(h.spec.Separator)

	// ACL LIST hiding (RFC 4314 lookup right); the owner has full rights so
	// filtering is skipped for the personal namespace.
	if s.aclEnforced(h) && h.acl != nil && !s.isOwner(h) {
		entries = s.aclVisibleEntries(h, entries, sep)
	}

	// flat name slice for the hierarchy helpers.
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name
	}

	// snapshot special-use once per LIST, alongside subscriptions below. Nil
	// for a non-personal namespace, where the attributes do not apply; a nil
	// map reads as empty, so the loop needs no second condition.
	var specialUse map[string]imaplib.MailboxAttr
	if h == s.primary && s.specialUse != nil {
		specialUse = s.specialUse.Attrs()
	}

	// snapshot subscriptions once per LIST so every folder consults the
	// same view.
	// The subscribed set comes from whichever namespace keeps this one's
	// subscriptions, and its keys carry that namespace's prefix -- so a
	// relative name is looked up as subsKeyPrefix+name, not bare.
	var subs map[string]struct{}
	var subsKeyPrefix string
	if store, keyPrefix, terr := s.subsView(h); terr == nil && opts != nil && (opts.SelectSubscribed || opts.ReturnSubscribed) {
		subsKeyPrefix = keyPrefix
		tSubs := time.Now()
		subs, err = store.Snapshot()
		slog.Debug("imap: list timing subs_ms", "subs_ms", time.Since(tSubs).Milliseconds())
		if err != nil {
			slog.Warn("imap: subscription snapshot failed", "ns", h.name, "err", err)
			subs = make(map[string]struct{})
		}
	}

	var unreached map[string]bool
	if opts != nil && opts.SelectSubscribed && opts.SelectRecursiveMatch {
		unreached = s.unreachedParents(h, subs, subsKeyPrefix, ref, patterns)
	}

	for _, entry := range entries {
		name := entry.Name
		// wire-protocol name = namespace prefix + relative name. The
		// reference is not part of it: it combines with the pattern (RFC 9051
		// 6.3.9), and gluing it onto results made LIST answer with names that
		// exist nowhere -- a personal folder wearing another namespace's
		// prefix (#1099).
		full := h.fullName(name)
		if !listMatch(full, refPatterns(ref, patterns), byte(h.spec.Separator)) {
			continue
		}
		// SELECT SUBSCRIBED drops folders the user has not subscribed to; with
		// RECURSIVEMATCH a parent of an unreached subscription stays.
		var childInfo *imaplib.ListDataChildInfo
		if opts != nil && opts.SelectSubscribed {
			_, sub := subs[subsKeyPrefix+name]
			if !sub && !unreached[name] {
				continue
			}
			childInfo = recursiveChildInfo(unreached[name], sub, opts)
		}
		attrs := mailboxAttrs(name, names, sep, s.srv.opts.ClientWorkarounds)
		if !entry.Selectable {
			attrs = append(attrs, imaplib.MailboxAttrNoSelect)
		}
		if opts != nil && opts.ReturnChildren {
			attrs = append(attrs, childrenAttr(name, names, sep))
		}
		if opts != nil && opts.ReturnSubscribed {
			if _, ok := subs[subsKeyPrefix+name]; ok {
				attrs = append(attrs, imaplib.MailboxAttrSubscribed)
			}
		}
		// SPECIAL-USE (RFC 6154); personal namespace only. Read once per LIST,
		// for the same reason subscriptions are: the document describes the
		// whole user, so asking per name asked the same question once per
		// folder - and each ask was two round trips to the lock service.
		if attr := specialUse[name]; attr != "" {
			attrs = append(attrs, attr)
		}
		data := &imaplib.ListData{Mailbox: full, Delim: h.spec.Separator, Attrs: attrs, ChildInfo: childInfo}
		// RETURN STATUS (RFC 5819): skip on failure rather than abort the
		// whole LIST.
		if opts != nil && opts.ReturnStatus != nil {
			if status, statErr := s.Status(full, opts.ReturnStatus); statErr == nil {
				data.Status = status
			}
		}
		if err := w.WriteList(data); err != nil {
			return err
		}
	}

	// Subscriptions whose mailbox is gone are still rows in the caller's own
	// list; dropping them here would leave state that can be seen nowhere and
	// removed only blind.
	if opts != nil && opts.SelectSubscribed && subs != nil {
		existing := make(map[string]bool, len(entries))
		for _, entry := range entries {
			existing[entry.Name] = true
		}
		if err := s.listNamespaceOrphans(w, h, existing, subs, subsKeyPrefix, ref, patterns, opts, unreached); err != nil {
			return err
		}
	}
	return nil
}

// unreachedParents names, once per LIST, every mailbox the patterns match
// that has a subscribed descendant they do not (RFC 5258 §3.5).
func (s *session) unreachedParents(h *nsHandle, subs map[string]struct{}, keyPrefix, ref string, patterns []string) map[string]bool {
	sep := string(h.spec.Separator)
	pats := refPatterns(ref, patterns)
	out := make(map[string]bool)
	for key := range subs {
		rel, ok := strings.CutPrefix(key, keyPrefix)
		if !ok || rel == "" || (h == s.primary && !s.namesPrimaryFolder(rel)) {
			continue
		}
		if listMatch(h.fullName(rel), pats, byte(h.spec.Separator)) {
			continue
		}
		for i := strings.LastIndex(rel, sep); i > 0; i = strings.LastIndex(rel[:i], sep) {
			parent := rel[:i]
			if out[parent] {
				break // its own parents are marked already
			}
			if listMatch(h.fullName(parent), pats, byte(h.spec.Separator)) {
				out[parent] = true
			}
		}
	}
	return out
}

// recursiveChildInfo is the CHILDINFO of a row: present for a parent of an
// unreached subscription, except a subscribed one under LSUB, which has no
// such item and would turn it into \Noselect.
func recursiveChildInfo(parent, subscribed bool, opts *imaplib.ListOptions) *imaplib.ListDataChildInfo {
	if !parent || (subscribed && opts.Lsub) {
		return nil
	}
	return &imaplib.ListDataChildInfo{Subscribed: true}
}

// orphanAttrs renders a subscribed name whose mailbox does not exist, per
// command form (RFC 5258 §3.1): extended LIST carries \NonExistent, a
// non-extended LIST can only say \Noselect, LSUB says nothing at all.
func orphanAttrs(opts *imaplib.ListOptions) []imaplib.MailboxAttr {
	switch {
	case opts.Lsub:
		return nil
	case opts.SelectSubscribed:
		attrs := []imaplib.MailboxAttr{imaplib.MailboxAttrNonExistent}
		if opts.ReturnSubscribed {
			attrs = append(attrs, imaplib.MailboxAttrSubscribed)
		}
		return attrs
	default:
		return []imaplib.MailboxAttr{imaplib.MailboxAttrNoSelect}
	}
}

// listNamespaceOrphans emits rows for subscriptions in h's view whose mailbox
// is not in the listing. The row is the caller's own state, so it is never
// hidden; existence is judged against the same (ACL-filtered) listing the
// regular rows came from, so an ACL-hidden mailbox reads as nonexistent --
// the answer #1158 already gives, not a new distinguisher.
// namedByPrefix reports whether a pattern reaches a list=no namespace the only
// way it may be reached: by its prefix, or, at the root, without a wildcard.
func namedByPrefix(spec NamespaceSpec, ref string, patterns []string) bool {
	prefix := mailbox.AdvertisedPrefix(spec.Prefix)
	for _, p := range patterns {
		full := ref + p
		if prefix == "" {
			if !strings.ContainsAny(full, "*%") {
				return true
			}
			continue
		}
		if len(full) >= len(prefix) && strings.EqualFold(full[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

func (s *session) listNamespaceOrphans(w *imapserver.ListWriter, h *nsHandle, existing map[string]bool, subs map[string]struct{}, subsKeyPrefix, ref string, patterns []string, opts *imaplib.ListOptions, unreached map[string]bool) error {
	orphans := make([]string, 0)
	for key := range subs {
		rel, ok := strings.CutPrefix(key, subsKeyPrefix)
		if !ok || rel == "" {
			continue
		}
		// The personal view holds every delegated row too; another
		// namespace's visible name is not a personal folder (B1).
		if h == s.primary && !s.namesPrimaryFolder(rel) {
			continue
		}
		if existing[rel] {
			continue
		}
		if !listMatch(h.fullName(rel), refPatterns(ref, patterns), byte(h.spec.Separator)) {
			continue
		}
		orphans = append(orphans, rel)
	}
	sort.Strings(orphans)
	for _, rel := range orphans {
		data := &imaplib.ListData{Mailbox: h.fullName(rel), Delim: h.spec.Separator, Attrs: orphanAttrs(opts),
			ChildInfo: recursiveChildInfo(unreached[rel], true, opts)}
		if err := w.WriteList(data); err != nil {
			return err
		}
	}
	return s.listAbsentParents(w, h, existing, subs, subsKeyPrefix, opts, unreached)
}

// listAbsentParents answers RECURSIVEMATCH for a parent that is no mailbox and
// no subscription (p of a subscribed p/c created alone): the row stands for
// its unreached subscribed descendants.
func (s *session) listAbsentParents(w *imapserver.ListWriter, h *nsHandle, existing map[string]bool, subs map[string]struct{}, subsKeyPrefix string, opts *imaplib.ListOptions, unreached map[string]bool) error {
	parents := make([]string, 0, len(unreached))
	for parent := range unreached {
		if _, sub := subs[subsKeyPrefix+parent]; !existing[parent] && !sub {
			parents = append(parents, parent)
		}
	}
	sort.Strings(parents)
	for _, parent := range parents {
		var attrs []imaplib.MailboxAttr
		if !opts.Lsub {
			attrs = []imaplib.MailboxAttr{imaplib.MailboxAttrNonExistent}
		}
		data := &imaplib.ListData{Mailbox: h.fullName(parent), Delim: h.spec.Separator, Attrs: attrs,
			ChildInfo: recursiveChildInfo(true, false, opts)}
		if err := w.WriteList(data); err != nil {
			return err
		}
	}
	return nil
}

// listMaterialisedOwners opens the owner namespaces the patterns can reach --
// named outright (user/alice/*) or discovered through the registry when the
// owner segment is wildcarded (#1168) -- and lists each through the regular
// per-namespace path, ACL filtering included. Returns the visible prefixes it
// listed so the subscription pass does not emit their rows twice.
func (s *session) listMaterialisedOwners(w *imapserver.ListWriter, ref string, patterns []string, opts *imaplib.ListOptions) (map[string]bool, error) {
	done := make(map[string]bool)
	for _, spec := range s.namespaceSpecsForList() {
		if !isOwnerTemplated(spec) || !spec.List.listed() {
			continue
		}
		owners := make([]string, 0)
		enumerate := false
		for _, p := range refPatterns(ref, patterns) {
			if owner, _, ok := extractOwner(spec, p); ok && !strings.ContainsAny(owner, "*%") {
				owners = append(owners, owner)
				continue
			}
			if patternTouchesHead(p, mailbox.AdvertisedPrefix(spec.Prefix)) {
				enumerate = true
			}
		}
		// A wildcarded owner segment enumerates the registry: the owners who
		// granted this caller something (their user, their groups, anyone).
		// Rows may be stale -- a revoked grant not yet reconciled -- and each
		// owner still resolves through the same gate as any verb, so a stale
		// row and an invented owner produce the same silence (#1138).
		if enumerate && s.srv.opts.SharedDict != nil && s.userInfo != nil {
			aclUser, aclGroups := s.userInfo.ACLIdentity()
			ctx, cancel := context.WithTimeout(context.Background(), s.srv.opts.SharedACLLookupTimeout)
			found, err := acl.OwnersFor(ctx, s.srv.opts.SharedDict, aclUser, aclGroups)
			cancel()
			if err != nil {
				slog.Warn("imap: owner registry scan failed; discovery degraded", "sid", s.sid, "err", err)
			} else {
				owners = append(owners, found...)
			}
		}
		for _, owner := range owners {
			prefix := strings.Replace(spec.Prefix, mailbox.OwnerVar, owner, 1)
			if done[prefix] {
				continue
			}
			h, err := s.ownerHandle(spec, owner)
			if err != nil {
				// Unresolvable owner: the same nothing an ACL-hidden
				// space produces below, so the two cannot be told apart.
				continue
			}
			done[prefix] = true
			if err := s.listNamespace(w, h, ref, patterns, opts); err != nil {
				return done, err
			}
		}
	}
	return done, nil
}

// patternTouchesHead reports whether a LIST pattern can match names under the
// advertised head of a templated namespace: either the pattern descends into
// it literally, or a wildcard opens before the head ends ("*", "us*").
func patternTouchesHead(p, head string) bool {
	if head == "" {
		return false
	}
	if strings.HasPrefix(p, head) {
		return true
	}
	i := strings.IndexAny(p, "*%")
	return i >= 0 && strings.HasPrefix(head, p[:i])
}

// listTemplatedSubscriptions emits rows for subscriptions naming an
// owner-templated namespace. Resolution goes through dispatch like any verb:
// its visibility answer decides only whether the mailbox may be called
// existing -- a hidden or unresolvable owner renders the same orphan row as a
// deleted mailbox, so the #1138 oracle stays closed and the row stays visible.
// Rows under a prefix in materialised were already listed (orphans included)
// by the regular per-namespace path and are skipped here.
func (s *session) listTemplatedSubscriptions(w *imapserver.ListWriter, materialised map[string]bool, ref string, patterns []string, opts *imaplib.ListOptions) error {
	store, keyPrefix, err := s.subsView(s.primary)
	if err != nil {
		return nil
	}
	snap, err := store.Snapshot()
	if err != nil {
		slog.Warn("imap: subscription snapshot failed", "ns", "personal", "err", err)
		return nil
	}
	specs := s.namespaceSpecsForList()
	type row struct {
		name string
		sep  rune
	}
	rows := make([]row, 0)
	for key := range snap {
		rel, ok := strings.CutPrefix(key, keyPrefix)
		if !ok || rel == "" {
			continue
		}
		for _, spec := range specs {
			if !isOwnerTemplated(spec) {
				continue
			}
			owner, _, tok := extractOwner(spec, rel)
			if !tok {
				continue
			}
			if materialised[strings.Replace(spec.Prefix, mailbox.OwnerVar, owner, 1)] {
				break
			}
			rows = append(rows, row{name: rel, sep: spec.Separator})
			break
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].name < rows[j].name })
	for _, r := range rows {
		if !listMatch(r.name, refPatterns(ref, patterns), byte(r.sep)) {
			continue
		}
		exists := false
		if h, hrel, derr := s.dispatch(r.name); derr == nil {
			if ex, ferr := h.box.FolderExists(hrel); ferr == nil {
				exists = ex
			}
		}
		attrs := orphanAttrs(opts)
		if exists {
			attrs = nil
			if opts.ReturnSubscribed && !opts.Lsub {
				attrs = []imaplib.MailboxAttr{imaplib.MailboxAttrSubscribed}
			}
		}
		if err := w.WriteList(&imaplib.ListData{Mailbox: r.name, Delim: r.sep, Attrs: attrs}); err != nil {
			return err
		}
	}
	return nil
}

// namespaceSpecsForList returns the wire-protocol spec list used for
// emitting root entries. Falls back to defaultNamespaces when the
// operator did not configure any.
func (s *session) namespaceSpecsForList() []NamespaceSpec {
	specs := s.srv.opts.Namespaces
	if len(specs) == 0 {
		specs = defaultNamespaces
	}
	return specs
}

// childrenAttr returns \HasChildren when name is a hierarchy prefix of any
// other listed folder, otherwise \HasNoChildren.
func childrenAttr(name string, all []string, sep string) imaplib.MailboxAttr {
	prefix := name + sep
	for _, other := range all {
		if other == name {
			continue
		}
		if strings.HasPrefix(other, prefix) {
			return imaplib.MailboxAttrHasChildren
		}
	}
	return imaplib.MailboxAttrHasNoChildren
}

func (s *session) Status(name string, opts *imaplib.StatusOptions) (*imaplib.StatusData, error) {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Status")
	h, rel, err := s.dispatch(name)
	if err != nil {
		return nil, err
	}
	// Existence is checked before the index is touched, matching SELECT.
	// Without it OpenFolder *creates* the folder's index, so STATUS on a name
	// that resolves outside the mailbox initialised a fresh index at that
	// path and reported it as an empty mailbox (#1072).
	exists, err := h.mailbox().FolderExists(rel)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCodeNonExistent,
			Text: "No such mailbox",
		}
	}
	if err := s.requireRight(h, rel, mailbox.RightRead); err != nil {
		return nil, err
	}
	// Opening settles the folder, so STATUS -- a common new-mail probe --
	// reflects an out-of-band delivery without a prior SELECT.
	f, err := h.mailbox().Folder(rel, 0)
	if err != nil {
		return nil, err
	}
	// Heal a dbox folder flagged corrupt so STATUS counts exclude ghost records.
	if refreshed := s.dboxHealIfCorrupt(h, rel, f); refreshed != nil {
		f = refreshed
	}
	// A virtual mailbox counts what its folders hold now, not at the last SELECT.
	refreshed, verr := h.mailbox().Poll(f)
	if verr != nil {
		return nil, s.virtualSyncFailed(rel, verr)
	}
	if refreshed != nil {
		f = refreshed
	}
	// The counts from the folder's header, as the reference answers them: a
	// read of every record per STATUS was a third of the memory behind the
	// imap OOM (#2661). SIZE alone needs the records, and the store for what
	// a record does not carry, as the reference fills it too (#1726, #1959).
	unseen, deleted := f.Unseen, f.Deleted
	var totalSize int64
	if opts.Size {
		msgs, err := readMessages(h.mailbox(), f.ID)
		if err != nil {
			return nil, fmt.Errorf("imap: status getmsgs %s: %w", rel, err)
		}
		for _, m := range msgs {
			totalSize += int64(h.mailbox().RFC822Size(rel, m))
		}
	}
	d := &imaplib.StatusData{Mailbox: name}
	if opts.NumMessages {
		n := f.Messages
		d.NumMessages = &n
	}
	if opts.UIDNext {
		d.UIDNext = imaplib.UID(f.NextUID)
	}
	if opts.UIDValidity {
		d.UIDValidity = f.UIDValidity
	}
	if opts.NumUnseen {
		d.NumUnseen = &unseen
	}
	if opts.NumDeleted {
		d.NumDeleted = &deleted
	}
	if opts.Size {
		d.Size = &totalSize
	}
	if opts.HighestModSeq {
		d.HighestModSeq = f.HighestModSeq
	}
	if opts.NumRecent {
		n := f.Recent
		d.NumRecent = &n
	}
	if opts.MailboxID {
		d.MailboxID = mailbox.FormatObjectID(f.GUID) // RFC 8474 OBJECTID
	}
	return d, nil
}

func (s *session) Append(name string, r imaplib.LiteralReader, opts *imaplib.AppendOptions) (*imaplib.AppendData, error) {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Append")
	tAppend := time.Now()
	if opts != nil {
		if err := refuseRecent(opts.Flags); err != nil {
			return nil, err
		}
	}
	if target, redirected, err := s.virtualSaveTarget(name); err != nil {
		return nil, err
	} else if redirected {
		// No APPENDUID: the uid is the save folder's, not the virtual
		// mailbox's, which learns of it at its next sync (as the reference does).
		_, err := s.Append(target, r, opts)
		return nil, err
	}
	h, rel, f, err := s.ensureFolderHandle(name)
	if err != nil {
		return nil, tryCreate(err)
	}
	// APPEND requires 'i' (insert), in every namespace. The right depends on
	// the kind of session, not the namespace type: 'p' (post) is the delivery
	// right, set only by the LMTP path, and an IMAP session never carries it
	// (RFC 4314 §4; reference: MAILBOX_FLAG_POST_SESSION). Choosing by namespace
	// type demanded 'p' for APPEND into a shared mailbox, refusing the peer
	// granted the RFC-correct right for the operation (#1119).
	if err := s.requireRight(h, rel, mailbox.RightInsert); err != nil {
		return nil, err
	}

	var flagList, kwList []string
	if opts != nil {
		for _, fl := range opts.Flags {
			fs := string(fl)
			if strings.HasPrefix(fs, `\`) {
				flagList = append(flagList, fs)
			} else {
				kwList = append(kwList, fs)
			}
		}
	}

	size := r.Size()
	internalDate := time.Now()
	if opts != nil && !opts.Time.IsZero() {
		internalDate = opts.Time
	}
	saved, err := s.ops.Save(h.mailbox(), rel, f, mailops.SaveRequest{
		Body: r, Size: size, Flags: flagList, Keywords: kwList,
		Received: internalDate, QuotaFolder: name,
	})
	if err != nil {
		return nil, s.appendError(err)
	}
	m, filename := saved.Meta, saved.Filename
	slog.Debug("imap: append timing", "user", s.userInfo.Username, "folder", rel, "size", size,
		"total_ms", time.Since(tAppend).Milliseconds())
	if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		if rc, ferr := h.box.Fetch(rel, filename, false); ferr == nil {
			raw, _ := io.ReadAll(rc)
			rc.Close()
			sum := md5.Sum(raw)
			slog.Debug("imap: append saved",
				"user", s.userInfo.Username,
				"folder", rel,
				"uid", m.UID,
				"file", filename,
				"size", len(raw),
				"md5", fmt.Sprintf("%x", sum),
			)
		}
	}
	// imapsieve (RFC 6785): run scripts bound to this mailbox on the APPEND
	// event; may refile, discard, or reflag the message just stored.
	s.runImapSieveEvent("APPEND", name, rel, h, f, m.UID, filename, m.AltTier, "", nil)

	return &imaplib.AppendData{UIDValidity: f.UIDValidity, UID: imaplib.UID(m.UID)}, nil
}

// appendError answers a refused or failed save. A short literal is the
// client's fault unless its partial body could not be removed (#1129).
func (s *session) appendError(err error) error {
	// The mailbox was deleted while the message was being saved: it is not
	// there, as for a name that never was (#2838).
	if errors.Is(err, mailbox.ErrFolderGone) {
		return tryCreate(err)
	}
	var refused *mailops.RefusedError
	if errors.As(err, &refused) {
		return s.quotaRefusal(refused)
	}
	var short *mailops.ShortBodyError
	if !errors.As(err, &short) {
		return err
	}
	if short.Orphaned {
		return &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCodeServerBug,
			Text: "APPEND literal under-delivered and cleanup failed; message may be partially stored",
		}
	}
	return &imaplib.Error{
		Type: imaplib.StatusResponseTypeBad,
		Code: imaplib.ResponseCodeClientBug,
		Text: fmt.Sprintf("APPEND literal under-delivered: %d of %d octets", short.Got, short.Want),
	}
}

// Notify configures NOTIFY (RFC 5465) for this session. options == nil is
// NOTIFY NONE. Once NOTIFY SET is issued the selected mailbox's unsolicited
// responses are suppressed unless a SELECTED or SELECTED-DELAYED filter
// re-enables specific events (RFC 5465 §5).
func (s *session) Notify(w *imapserver.UpdateWriter, options *imaplib.NotifyOptions) error {
	s.notifySet(options)
	s.notifyActive = false
	s.selNew, s.selExpunge, s.selFlagChange, s.selImmediateExpunge = false, false, false, false
	s.stopNotifyWatch()
	if options == nil {
		return nil
	}
	s.notifyActive = true
	s.startNotifyWatch(options.Items)
	for _, it := range options.Items {
		if it.MailboxSpec != imaplib.NotifyMailboxSpecSelected &&
			it.MailboxSpec != imaplib.NotifyMailboxSpecSelectedDelayed {
			continue
		}
		if it.MailboxSpec == imaplib.NotifyMailboxSpecSelected {
			s.selImmediateExpunge = true
		}
		for _, e := range it.Events {
			switch e {
			case imaplib.NotifyEventMessageNew:
				s.selNew = true
			case imaplib.NotifyEventMessageExpunge:
				s.selExpunge = true
			case imaplib.NotifyEventFlagChange:
				s.selFlagChange = true
			}
		}
	}
	return nil
}

// Poll delivers pending mailbox updates to the client between commands
// (RFC 3501 §5.2). Three classes of update are handled:
//
//   - * N EXPUNGE - UIDs in knownMsgs that are no longer in the index
//     (expunged by another session). Emitted in descending sequence order
//     (RFC 3501 §7.4.1). Withheld when allowExpunge is false; hasPendingExpunge
//     ensures the next allowExpunge=true call retries them.
//   - * N FETCH (FLAGS ...) - UIDs still present but with a changed modseq,
//     meaning flags were altered by another session.
//   - * N EXISTS - new messages appended to the folder since last poll.
//
// Fast-path: OpenFolder reads only the folder header for HighestModSeq;
// GetMessages (full index scan) runs only when the modseq advanced or
// pending expunges remain to deliver.
func (s *session) Poll(w *imapserver.UpdateWriter, allowExpunge bool) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Poll")
	// Non-selected NOTIFY activity is independent of the selected mailbox and
	// must flush even when nothing is selected.
	if err := s.drainNotifyStatus(w); err != nil {
		return err
	}
	if s.folder == nil || s.knownMsgs == nil {
		return nil
	}
	// A virtual mailbox follows its folders (as the reference does); a failed
	// pass goes out untagged and the command completes.
	if err := s.pollVirtual(w); err != nil {
		return err
	}
	if s.claimsRecent {
		s.claimPlusFolders()
	}

	// The reopen settles the folder, so an IDLE / NOOP client sees an
	// out-of-band delivery (#1779).

	// Cheap modseq check - skip full scan when nothing changed and no
	// pending expunges are waiting for an allowExpunge=true window.
	refreshed, err := s.reopenSelected()
	if err != nil {
		return nil
	}
	// Every uid the client holds names another message now; the reference
	// disconnects rather than confuse it (#2083).
	if refreshed.UIDValidity != s.folder.UIDValidity {
		slog.Warn("imap: the selected mailbox changed UIDVALIDITY; disconnecting",
			"sid", s.sid, "user", s.userInfo.Username, "folder", s.folder.Name,
			"was", s.folder.UIDValidity, "now", refreshed.UIDValidity)
		if s.imapConn != nil {
			_ = s.imapConn.Bye("Mailbox UIDVALIDITY changed")
		}
		return errUIDValidityChanged
	}
	// Heal a dbox folder flagged corrupt (by this or another session's read) so
	// an IDLE/NOOP client sees the ghost records expunged. The heal bumps
	// HighestModSeq, which the diff below turns into EXPUNGE updates.
	if s.folderNS != nil && refreshed.Fsckd {
		if r2 := s.dboxHealIfCorrupt(s.folderNS, s.folder.Name, refreshed); r2 != nil {
			refreshed = r2
		}
	}
	if refreshed.HighestModSeq == s.syncModSeq && !s.hasPendingExpunge && !s.virtualMoved {
		return nil
	}
	s.virtualMoved = false

	current, err := readMessages(s.folderMailbox(), s.folder.ID)
	if err != nil {
		return nil
	}
	type curInfo struct {
		modseq uint64
		flags  []string
		kw     []string
	}
	curMap := make(map[uint32]curInfo, len(current))
	for _, m := range current {
		curMap[m.UID] = curInfo{m.ModSeq, m.Flags, m.Keywords}
	}

	// NOTIFY (RFC 5465): once NOTIFY SET is active the selected mailbox emits
	// only the events the client re-enabled via SELECTED / SELECTED-DELAYED.
	// Without NOTIFY, all three are on (default IMAP behavior). A suppressed
	// expunge is left in knownMsgs (RFC 5465 §5) so the client's sequence view
	// stays consistent until it re-selects.
	notifyExpunge := !s.notifyActive || s.selExpunge
	notifyFlags := !s.notifyActive || s.selFlagChange
	notifyNew := !s.notifyActive || s.selNew

	// Phase 1: expunges - descending seq so each WriteExpungeUID seq number
	// remains valid as earlier entries are removed from knownMsgs.
	if notifyExpunge {
		hadExpunges := false
		for i := len(s.knownMsgs) - 1; i >= 0; i-- {
			uid := s.knownMsgs[i].uid
			if _, exists := curMap[uid]; exists {
				continue
			}
			hadExpunges = true
			if !allowExpunge {
				continue
			}
			s.viewChanging()
			if err := w.WriteExpungeUID(uint32(i+1), imaplib.UID(uid)); err != nil {
				return err
			}
			s.knownMsgs = append(s.knownMsgs[:i], s.knownMsgs[i+1:]...)
		}
		s.hasPendingExpunge = hadExpunges && !allowExpunge
	}

	// Phase 2: flag updates - skipped entirely when hasPendingExpunge is true
	// because the pre-expunge sequence numbers would be wrong on the client side.
	if !s.hasPendingExpunge {
		type flagsUpdate struct {
			seq uint32
			uid uint32
			ci  curInfo
		}
		var pending []flagsUpdate
		newKwSet := make(map[string]struct{})
		var newKws []string
		for i, km := range s.knownMsgs {
			ci, exists := curMap[km.uid]
			if !exists || ci.modseq == km.modseq {
				continue
			}
			pending = append(pending, flagsUpdate{uint32(i + 1), km.uid, ci})
			for _, kw := range ci.kw {
				if _, known := s.knownKeywords[kw]; !known {
					if _, dup := newKwSet[kw]; !dup {
						newKws = append(newKws, kw)
						newKwSet[kw] = struct{}{}
					}
				}
			}
		}
		if notifyFlags && len(newKws) > 0 {
			sysFlags := []imaplib.Flag{
				imaplib.FlagAnswered, imaplib.FlagFlagged,
				imaplib.FlagDeleted, imaplib.FlagSeen, imaplib.FlagDraft,
			}
			mbFlags := make([]imaplib.Flag, len(sysFlags), len(sysFlags)+len(s.knownKeywords)+len(newKws))
			copy(mbFlags, sysFlags)
			for kw := range s.knownKeywords {
				mbFlags = append(mbFlags, imaplib.Flag(kw))
			}
			for _, kw := range newKws {
				mbFlags = append(mbFlags, imaplib.Flag(kw))
				s.knownKeywords[kw] = struct{}{}
			}
			s.viewChanging()
			if err := w.WriteMailboxFlags(mbFlags); err != nil {
				return err
			}
		}
		for _, p := range pending {
			// Advance the known modseq even when suppressing the FETCH, so the
			// change is not re-detected on the next poll.
			s.knownMsgs[p.seq-1].modseq = p.ci.modseq
			if !notifyFlags {
				continue
			}
			allFlags := make([]imaplib.Flag, 0, len(p.ci.flags)+len(p.ci.kw))
			for _, f := range p.ci.flags {
				allFlags = append(allFlags, imaplib.Flag(f))
			}
			for _, k := range p.ci.kw {
				allFlags = append(allFlags, imaplib.Flag(k))
			}
			// The writer adds MODSEQ once the client enabled CONDSTORE (RFC 7162 3.2.4).
			allFlags = s.withRecent(allFlags, p.uid)
			s.viewChanging()
			if err := w.WriteMessageFlagsModSeq(p.seq, imaplib.UID(p.uid), allFlags, p.ci.modseq); err != nil {
				return err
			}
		}
	}

	// Phase 3: new messages - UIDs in current that are not yet in knownMsgs.
	// Suppressed (not added to knownMsgs, no EXISTS) when the client turned
	// MessageNew off for the selected mailbox; it learns of them on re-select.
	if notifyNew {
		knownSet := make(map[uint32]struct{}, len(s.knownMsgs))
		for _, km := range s.knownMsgs {
			knownSet[km.uid] = struct{}{}
		}
		added := 0
		var arrived []*mailbox.MessageMeta
		var newKwsFromAppend []string
		newKwSetFromAppend := make(map[string]struct{})
		for _, m := range current {
			if _, seen := knownSet[m.UID]; seen {
				continue
			}
			s.knownMsgs = append(s.knownMsgs, sessionMsg{uid: m.UID, modseq: m.ModSeq})
			arrived = append(arrived, m)
			added++
			for _, kw := range m.Keywords {
				if _, known := s.knownKeywords[kw]; known {
					continue
				}
				if _, dup := newKwSetFromAppend[kw]; dup {
					continue
				}
				newKwsFromAppend = append(newKwsFromAppend, kw)
				newKwSetFromAppend[kw] = struct{}{}
			}
		}
		if len(newKwsFromAppend) > 0 {
			sysFlags := []imaplib.Flag{
				imaplib.FlagAnswered, imaplib.FlagFlagged,
				imaplib.FlagDeleted, imaplib.FlagSeen, imaplib.FlagDraft,
			}
			mbFlags := make([]imaplib.Flag, len(sysFlags), len(sysFlags)+len(s.knownKeywords)+len(newKwsFromAppend))
			copy(mbFlags, sysFlags)
			for kw := range s.knownKeywords {
				mbFlags = append(mbFlags, imaplib.Flag(kw))
			}
			for _, kw := range newKwsFromAppend {
				mbFlags = append(mbFlags, imaplib.Flag(kw))
				s.knownKeywords[kw] = struct{}{}
			}
			s.viewChanging()
			if err := w.WriteMailboxFlags(mbFlags); err != nil {
				return err
			}
		}
		if added > 0 {
			s.viewChanging()
			if err := w.WriteNumMessages(uint32(len(s.knownMsgs))); err != nil {
				return err
			}
			s.recentArrived(refreshed, arrived)
			if err := w.WriteNumRecent(s.numRecent()); err != nil {
				return err
			}
		}
	}

	// Only advance syncModSeq when we have fully delivered all expunges.
	// If hasPendingExpunge is true, leave syncModSeq unchanged so the next
	// call (with allowExpunge=true) re-reads the index and retries.
	if !s.hasPendingExpunge {
		s.syncModSeq = refreshed.HighestModSeq
	}
	return nil
}

// announceNewKeywords checks keywords against knownKeywords and, if any are
// new, writes an untagged "* FLAGS (...)" response via w before the caller
// sends per-message FETCH responses. This satisfies RFC 3501 §7.2.6, which
// requires the server to announce keyword flags before including them in
// FETCH data items.
func (s *session) announceNewKeywords(w *imapserver.FetchWriter, keywords []string) error {
	var newKws []string
	for _, kw := range keywords {
		if _, known := s.knownKeywords[kw]; !known {
			newKws = append(newKws, kw)
		}
	}
	if len(newKws) == 0 {
		return nil
	}
	sysFlags := []imaplib.Flag{
		imaplib.FlagAnswered, imaplib.FlagFlagged,
		imaplib.FlagDeleted, imaplib.FlagSeen, imaplib.FlagDraft,
	}
	mbFlags := make([]imaplib.Flag, len(sysFlags), len(sysFlags)+len(s.knownKeywords)+len(newKws))
	copy(mbFlags, sysFlags)
	for kw := range s.knownKeywords {
		mbFlags = append(mbFlags, imaplib.Flag(kw))
	}
	for _, kw := range newKws {
		mbFlags = append(mbFlags, imaplib.Flag(kw))
		s.knownKeywords[kw] = struct{}{}
	}
	s.viewChanging()
	return w.WriteMailboxFlags(mbFlags)
}

func (s *session) Idle(w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Idle")
	interval := s.srv.opts.IdleNotifyInterval

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Flush any non-selected NOTIFY activity that queued before IDLE began,
	// then wake on the watcher's signal for the rest of the IDLE window.
	if err := s.drainNotifyStatus(w); err != nil {
		return err
	}
	var wake <-chan struct{}
	if s.notifyWatch != nil {
		wake = s.notifyWatch.wake
	}

	// Cross-pod event subscription: an EVENT from another process writing this
	// user's folder refreshes the count and pushes EXISTS immediately, without
	// waiting for the timer. Selected mailbox only; non-selected mailboxes use
	// the NOTIFY watcher above.
	var events <-chan locks.Event
	var tickC <-chan time.Time
	if s.folder != nil {
		if s.srv.opts.Locker != nil && s.userInfo != nil {
			ch, err := s.subscribeSelected(ctx)
			if err != nil {
				slog.Debug("imap: idle subscribe failed; falling back to timer-only", "err", err)
			} else {
				events = ch
				// "+ idling" went out before the subscription: a change in
				// between raised no event.
				if err := s.idleRefresh(w, false); err != nil {
					return err
				}
			}
		}
		// Heartbeat tick - a liveness signal for misbehaving clients, useful
		// even when the subscription is up.
		if interval > 0 {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			tickC = ticker.C
		}
	}

	if events == nil && tickC == nil && wake == nil {
		// Nothing to watch - purely passive IDLE.
		<-stop
		return nil
	}

	for {
		select {
		case <-stop:
			return nil
		case <-wake:
			if err := s.drainNotifyStatus(w); err != nil {
				return err
			}
		case _, ok := <-events:
			if !ok {
				events = nil // subscription dropped; keep heartbeat going
				continue
			}
			if err := s.idleRefresh(w, true); err != nil {
				return err
			}
		case <-tickC:
			if err := w.WriteNumMessages(s.idleCount()); err != nil {
				return err
			}
		}
	}
}

// refreshIdleCount re-reads the selected folder's message count from the
// index and writes EXISTS. Used by IDLE after a cross-pod EVENT - the
// in-memory s.folder.Messages may be stale if another process appended.
func (s *session) refreshIdleCount(w *imapserver.UpdateWriter, always bool) error {
	if s.folder == nil {
		return nil
	}
	if err := s.pollVirtual(w); err != nil {
		return err
	}
	refreshed, err := s.reopenSelected()
	if err != nil {
		// Best-effort: report what we have. Authoritative state lives on disk
		// and the next user command will re-read it.
		return w.WriteNumMessages(s.folder.Messages)
	}
	if !always && refreshed.Messages == s.folder.Messages {
		return nil
	}
	s.folder.Messages = refreshed.Messages
	return w.WriteNumMessages(refreshed.Messages)
}

func (s *session) Expunge(w *imapserver.ExpungeWriter, uids *imaplib.UIDSet) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Expunge")
	tExpunge := time.Now()
	if uids != nil {
		if saved, ok := s.resolveSearchRes(*uids).(imaplib.UIDSet); ok {
			uids = &saved
		}
	}
	if s.folder == nil {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "No mailbox selected"}
	}
	if err := s.refuseReadOnly(); err != nil {
		return err
	}
	if err := s.requireRightOnSelected(mailbox.RightExpunge); err != nil {
		return err
	}
	msgs, err := readForWrite(s.folderMailbox(), s.folder.ID)
	if err != nil {
		return err
	}
	// Highest UID first; the base owns the order and the shared-body rule (#1794).
	var doomed []*mailbox.MessageMeta
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if hasFlag(m.Flags, `\Deleted`) &&
			(uids == nil || uids.Contains(imaplib.UID(m.UID))) {
			doomed = append(doomed, m)
		}
	}

	virtualSel := s.isVirtualSelected()
	var removed []*mailbox.MessageMeta
	var herr error
	if virtualSel {
		s.ops.Quota.CaptureSnap()
		removed, herr = s.expungeCopies(doomed)
		if herr != nil {
			return dependencyError(herr)
		}
		// EXPUNGE also drops what stopped matching its rule; the poll after
		// the command reports those (as the reference does).
		defer s.folderMailbox().Folder(s.folder.Name, s.folder.UIDValidity) //nolint:errcheck // an open pass; the poll after reports a failure
	} else if removed, _, herr = s.ops.ExpungeMarked(s.folderMailbox(), s.folder, s.folder.Name, doomed); herr != nil {
		return herr
	}
	// Numbered by the session's view, highest first; a message the session was
	// never told of gets no line (RFC 9051 §7.5.1, #3068).
	expunge_count := len(removed)
	s.statsExpunged += expunge_count
	gone := make(map[uint32]struct{}, len(removed))
	for _, m := range removed {
		gone[m.UID] = struct{}{}
	}
	for i := len(s.knownMsgs) - 1; i >= 0; i-- {
		if _, ok := gone[s.knownMsgs[i].uid]; !ok {
			continue
		}
		s.viewChanging()
		if err := w.WriteExpunge(uint32(i + 1)); err != nil {
			return err
		}
		// Remove from knownMsgs so Poll does not re-deliver this expunge.
		s.knownMsgs = append(s.knownMsgs[:i], s.knownMsgs[i+1:]...)
	}
	slog.Debug("imap: expunge timing",
		"user", s.userInfo.Username, "folder", s.folder.Name,
		"count", expunge_count, "total_ms", time.Since(tExpunge).Milliseconds())
	return nil
}

// viewSeqs numbers a folder message as the session's view does: an expunge not
// yet sent keeps its slot (RFC 9051 §7.5.1, #3067); an unannounced one is out.
func (s *session) viewSeqs() func(i int, uid uint32) (uint32, bool) {
	if s.knownMsgs == nil {
		return func(i int, _ uint32) (uint32, bool) { return uint32(i + 1), true }
	}
	seq := make(map[uint32]uint32, len(s.knownMsgs))
	for i, km := range s.knownMsgs {
		seq[km.uid] = uint32(i + 1)
	}
	return func(_ int, uid uint32) (uint32, bool) {
		n, ok := seq[uid]
		return n, ok
	}
}

// matchMessage answers whether one message satisfies the criteria, and hands
// back the bytes it had to read so a caller that needs them again does not
// read twice. SEARCH and THREAD share it: two matchers would let the same
// criteria select two different sets of messages.
//
// A read failure is reported, never folded into "did not match". MatchMessage
// answers TRUE for a BODY/TEXT criterion when it is given no message, so a
// dropped error made every unreadable message match every body search (#1283)
// -- a message nobody looked at is not a message that matched.
func (s *session) matchMessage(seqNum uint32, m *mailbox.MessageMeta, criteria *imaplib.SearchCriteria, needRaw bool) (bool, []byte, error) {
	var rawMsg []byte
	if needRaw && s.readableSelected(m) {
		rc, err := s.fetchSelected(m)
		if err == nil {
			rawMsg, err = io.ReadAll(rc)
			rc.Close()
		}
		if err != nil {
			return false, nil, err
		}
	}

	return search.Match(seqNum, s.recentMeta(m), criteria, rawMsg), rawMsg, nil
}

func (s *session) Search(kind imapserver.NumKind, criteria *imaplib.SearchCriteria, opts *imaplib.SearchOptions) (*imaplib.SearchData, error) {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Search")
	// $ in the criteria is the previous result; SAVE then starts empty, so a
	// refused SEARCH leaves $ empty (RFC 5182 §2.1).
	criteria = s.substituteSearchRes(criteria)
	if opts != nil && opts.ReturnSave {
		s.savedSearchUIDs = nil
		s.viewChanged()
	}
	if s.folder == nil {
		return nil, &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "No mailbox selected"}
	}
	if err := s.requireRightOnSelected(mailbox.RightRead); err != nil {
		return nil, err
	}

	msgs, err := readMessages(s.folderMailbox(), s.folder.ID)
	if err != nil {
		return nil, err
	}
	// LARGER/SMALLER compare a number, and a record that carries none would
	// compare zero against every bound (#1726).
	s.folderMailbox().FillResponseSizes(s.folder.Name, msgs)

	needsBody := search.NeedsBody(criteria)

	// Full-text path: answer Body/Text/Header criteria from the index and
	// scan only the candidates (https://doc.yarilomail.org/latest/features/fts.html §11). nil = sequential scan.
	// A virtual mailbox is answered over the folders it draws from; the
	// ordinary path would index the mailbox itself, which holds nothing.
	var (
		ftsF   *search.Plan
		ftsErr error
	)
	if s.isVirtualSelected() {
		ftsF, ftsErr = s.prepareVirtualFTSSearch(criteria, msgs)
	} else if s.userInfo != nil {
		ftsF, ftsErr = s.searchOptions().Plan(s.userInfo.Username, search.RefOf(s.folder), criteria, msgs)
	}
	if ftsErr != nil {
		return nil, searchError(ftsErr)
	}

	// Collect both representations - clients may want UID set OR sequence
	// numbers via RETURN ALL, while MIN/MAX/COUNT always operate on the
	// kind requested.
	var (
		uidHits    imaplib.UIDSet
		seqHits    imaplib.SeqSet
		first      uint32
		last       uint32
		hitCount   uint32
		highestMod uint64 // CONDSTORE MODSEQ across all matched messages
		// matchedOrder is every hit's UID in the same ascending enumeration
		// order as uidHits/seqHits (msgs is already scanned seq-ascending),
		// used only to build the RELEVANCY list - see relevancyScores below.
		matchedOrder []uint32
		// unreadable collects the messages whose bytes the scan could not
		// read. A body criterion cannot match what was never read, so without
		// this an unreadable mailbox and an empty one answer identically
		// (#1283).
		unreadable []uint32
		// byReason splits those between a message that is gone and one that is
		// there and unreadable: only the second says the store is damaged.
		byReason    = map[string]int{}
		lastReadErr error
	)
	viewSeq := s.viewSeqs()
	for i, m := range msgs {
		seqNum, inView := viewSeq(i, m.UID)
		if !inView {
			continue
		}

		matchCrit, needRaw := criteria, needsBody
		if ftsF != nil {
			if !ftsF.Covered[m.UID] {
				continue
			}
			if ftsF.Verify[m.UID] {
				needRaw = true
			} else {
				matchCrit, needRaw = ftsF.Rest, ftsF.RestNeedsBody
			}
		}
		matched, _, readErr := s.matchMessage(seqNum, m, matchCrit, needRaw)
		if readErr != nil {
			unreadable = append(unreadable, m.UID)
			byReason[unreadableReason(readErr)]++
			lastReadErr = readErr
			continue
		}
		if !matched {
			continue
		}

		// CONDSTORE SEARCH MODSEQ filter (RFC 7162 §3.1.5). Per-attribute
		// modseq tracking is unimplemented: the attribute qualifier is ignored
		// and criteria.ModSeq compared at message level. Strictly more
		// permissive (extra matches), which is RFC-acceptable.
		if criteria.ModSeq != nil && m.ModSeq < criteria.ModSeq.ModSeq {
			continue
		}
		hitCount++
		matchedOrder = append(matchedOrder, m.UID)
		var current uint32
		if kind == imapserver.NumKindUID {
			current = m.UID
			uidHits.AddNum(imaplib.UID(m.UID))
		} else {
			current = seqNum
			seqHits.AddNum(seqNum)
		}
		if first == 0 || current < first {
			first = current
		}
		if current > last {
			last = current
		}
		if m.ModSeq > highestMod {
			highestMod = m.ModSeq
		}
	}

	// A message the scan could not read did not "not match" -- it was never
	// looked at. Reported once per SEARCH with counts and one example error,
	// never per message: a mailbox whose storage is gone would otherwise write
	// a line per record. WARN because the answer the client is about to get is
	// incomplete and nothing else says so.
	if len(unreadable) > 0 {
		for reason, n := range byReason {
			metricUnreadable.WithLabelValues("search", reason).Add(float64(n))
		}
		slog.Log(context.Background(), unreadableLevelOf(byReason), "imap: search could not read some messages; the result is incomplete",
			"user", s.userInfo.Username,
			"folder", s.folder.Name,
			"unreadable", len(unreadable),
			"records_scanned", len(msgs),
			"matched", hitCount,
			"first_unreadable_uid", unreadable[0],
			"err", lastReadErr,
		)
	}

	// On a zero-match search, log the scanned record count and UID range so a
	// delivery/visibility mismatch is diagnosable. DEBUG-gated, counts only.
	if hitCount == 0 {
		var uidMin, uidMax uint32
		for _, m := range msgs {
			if uidMin == 0 || m.UID < uidMin {
				uidMin = m.UID
			}
			if m.UID > uidMax {
				uidMax = m.UID
			}
		}
		slog.Debug("imap: search matched no messages",
			"user", s.userInfo.Username,
			"folder", s.folder.Name,
			"records_scanned", len(msgs),
			"uid_min", uidMin,
			"uid_max", uidMax,
			"kind", kind,
			"unreadable", len(unreadable),
		)
	}

	data := &imaplib.SearchData{}
	// ESEARCH RETURN handling. Per RFC 4731: when RETURN is given, only the
	// requested data items are sent. When RETURN is omitted, send ALL by
	// default (legacy SEARCH response).
	wantAll := opts == nil ||
		(!opts.ReturnMin && !opts.ReturnMax && !opts.ReturnCount && !opts.ReturnAll && !opts.ReturnSave)
	if wantAll || (opts != nil && opts.ReturnAll) {
		if kind == imapserver.NumKindUID {
			data.All = uidHits
		} else {
			data.All = seqHits
		}
	}
	if opts != nil && opts.ReturnMin {
		data.Min = first
	}
	if opts != nil && opts.ReturnMax {
		data.Max = last
	}
	if opts != nil && opts.ReturnCount {
		data.Count = hitCount
	}
	// CONDSTORE (RFC 7162 §3.1.5): surface the max matched modseq so the client
	// can persist its highest-seen modseq, regardless of RETURN items requested.
	if highestMod > 0 {
		data.ModSeq = highestMod
	}
	// RELEVANCY (RFC 4731/6203): only available when FTS engaged and returned
	// scores. A sequential scan has no ranking signal; nil omits the item
	// from the response rather than erroring.
	if opts != nil && opts.ReturnRelevancy && ftsF != nil && ftsF.Scores != nil {
		data.Relevancy = relevancyScores(ftsF.Scores, matchedOrder)
	}
	// SEARCHRES (RFC 5182): RETURN SAVE pins the hit set for later $ refs.
	// The spec says the saved set is always the UID-typed result; convert
	// from sequence numbers if SEARCH was issued in sequence-number mode.
	if opts != nil && opts.ReturnSave {
		if kind == imapserver.NumKindUID {
			s.savedSearchUIDs = uidHits
			s.viewChanged()
		} else {
			// Sequence-number SEARCH still saves UIDs (RFC 5182 §2.1). The
			// set is the one the scan above answered with: a second scan
			// could match differently, and did, on a body it could not read.
			var saved imaplib.UIDSet
			for _, uid := range matchedOrder {
				saved.AddNum(imaplib.UID(uid))
			}
			s.savedSearchUIDs = saved
			s.viewChanged()
		}
	}
	return data, nil
}

// resolveSearchRes turns a $ message set into the saved UIDs, which address
// messages by UID even in a sequence-number command (RFC 5182 §2.1).
func (s *session) resolveSearchRes(numSet imaplib.NumSet) imaplib.NumSet {
	if !imaplib.IsSearchRes(numSet) {
		return numSet
	}
	return append(imaplib.UIDSet(nil), s.savedSearchUIDs...)
}

// substituteSearchRes walks criteria.UID looking for the SearchRes ($)
// marker and replaces it with the in-memory saved set from a previous
// RETURN SAVE. Returns the original criteria unchanged if no marker is
// present, so non-$ SEARCH calls pay no cost.
func (s *session) substituteSearchRes(criteria *imaplib.SearchCriteria) *imaplib.SearchCriteria {
	if criteria == nil {
		return criteria
	}
	needsSub := false
	for _, u := range criteria.UID {
		if imaplib.IsSearchRes(u) {
			needsSub = true
			break
		}
	}
	if !needsSub {
		return criteria
	}
	clone := *criteria
	clone.UID = make([]imaplib.UIDSet, 0, len(criteria.UID))
	for _, u := range criteria.UID {
		if imaplib.IsSearchRes(u) {
			clone.UID = append(clone.UID, s.savedSearchUIDs)
			continue
		}
		clone.UID = append(clone.UID, u)
	}
	return &clone
}

// openEnvCache is msgcache.Open behind a seam: the sharing decision is
// otherwise reachable only through a live race (#1673).
var openEnvCache = func(box mailbox.Box, folderID uint64, o mailbox.EnvelopeCacheOptions) mailbox.EnvelopeCache {
	return box.EnvelopeCache(folderID, o)
}

// setsSeen: RFC 3501 §6.4.5, BODY[] without .PEEK. It decides both the flag
// write and the sharing, so the two cannot disagree (#1673).
func setsSeen(opts *imaplib.FetchOptions) bool {
	for _, sec := range opts.BodySection {
		if !sec.Peek {
			return true
		}
	}
	return false
}

func (s *session) Fetch(w *imapserver.FetchWriter, numSet imaplib.NumSet, opts *imaplib.FetchOptions) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Fetch")
	s.fetchStarts(opts)
	defer s.fetchEnds()
	numSet = s.resolveSearchRes(numSet)
	if s.folder == nil {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "No mailbox selected"}
	}
	if err := s.requireRightOnSelected(mailbox.RightRead); err != nil {
		return err
	}
	backendMsgs, err := readMessages(s.folderMailbox(), s.folder.ID)
	if err != nil {
		return err
	}
	// UID FETCH (CHANGEDSINCE N VANISHED) - RFC 7162 §3.2.10. Emit
	// VANISHED (EARLIER) for UIDs expunged since the supplied modseq.
	// VANISHED on a sequence-number FETCH is invalid; the patched lib
	// rejects that at parse time so we do not need to re-check here.
	if opts.Vanished && opts.ChangedSince > 0 {
		// Only the uids the command named, as §3.2.6 asks; from the folder when
		// the history no longer reaches the modseq.
		within, _ := numSet.(imaplib.UIDSet)
		if len(within) == 0 {
			within = imaplib.UIDSet{{Start: 1, Stop: 0}}
		}
		vset, vErr := vanishedSince(s.folderMailbox(), s.folder.ID, opts.ChangedSince, within, s.folder.NextUID, backendMsgs)
		if vErr != nil {
			return vErr
		}
		if len(vset) > 0 {
			if writeErr := w.WriteVanished(vset); writeErr != nil {
				return writeErr
			}
		}
	}

	// Build a UID→message lookup from the backend so we can resolve by UID
	// independently of the backend's current sequence numbering.
	backendByUID := make(map[uint32]*mailbox.MessageMeta, len(backendMsgs))
	for _, m := range backendMsgs {
		backendByUID[m.UID] = m
	}

	type fetchEntry struct {
		seqNum uint32
		msg    *mailbox.MessageMeta
	}
	// Report sequence numbers from the client's knownMsgs view (both seq and
	// UID FETCH), avoiding "UID changed" errors when another session expunged
	// messages and the backend positions shifted before the client got the
	// EXPUNGE. Messages expunged since the last Poll are skipped; Poll delivers
	// their EXPUNGE after the tagged response.
	uidToClientSeq := make(map[uint32]uint32, len(s.knownMsgs))
	for i, km := range s.knownMsgs {
		uidToClientSeq[km.uid] = uint32(i + 1)
	}
	numSet = resolveStar(numSet, backendMsgs, uidToClientSeq)

	var fetchList []fetchEntry
	if _, isUID := numSet.(imaplib.UIDSet); isUID {
		for _, m := range backendMsgs {
			seqNum, ok := uidToClientSeq[m.UID]
			if !ok {
				// UID appended after the pre-OK poll: not yet in the client's
				// sequence view. Skip; the client learns of it on the next Poll.
				slog.Debug("imap: fetch skipped uid absent from client view",
					"user", s.userInfo.Username,
					"folder", s.folder.Name,
					"uid", m.UID,
					"known_msgs", len(s.knownMsgs),
				)
				continue
			}
			fetchList = append(fetchList, fetchEntry{seqNum, m})
		}
	} else {
		for i, km := range s.knownMsgs {
			m, ok := backendByUID[km.uid]
			if !ok {
				continue
			}
			fetchList = append(fetchList, fetchEntry{uint32(i + 1), m})
		}
	}

	// Once per command: it is a property of the request, not of each message.
	// \Seen takes the s right; without it the body is served, the flag kept.
	markSeen := !s.readOnly && setsSeen(opts) && s.requireRightOnSelected(mailbox.RightWriteSeen) == nil
	// ENVELOPE, BODYSTRUCTURE and PREVIEW from the index cache, once per FETCH
	// (#1030); a nil handle answers every call as a miss, so a fault only costs
	// a parse. PREVIEW (LAZY) has nothing else to answer from but NIL.
	var envCache mailbox.EnvelopeCache = (*msgcache.Handle)(nil)
	if opts.Envelope || opts.BodyStructure != nil || opts.Preview != nil {
		envCache = openEnvCache(s.folderMailbox(), s.folder.ID, mailbox.EnvelopeCacheOptions{
			Locker:    s.srv.opts.Locker,
			User:      s.userInfo.Username,
			SessionID: s.userInfo.SessionID,
			Folder:    s.folder.Name,
			TraceID:   s.sid,
			// The response below reads bodies from storage and writes them to
			// a socket. Holding the cache locks across that made one client on
			// a slow link block every other session of the same user on this
			// folder (#1545). Deferred, they are held to read the file and
			// again to write what was parsed, and not in between.
			DeferWrites: true,
			// A FETCH that does not set \Seen writes nothing the other
			// sessions must be kept out of, so it shares the key (#1673).
			Shared: !markSeen,
		})
		defer envCache.Close()
	}
	// THREADID, like the envelope cache above, is resolved once per command:
	// see threadIDs for why per-message reads are both costly and wrong.
	var threadIDs map[uint32]string
	if opts.ThreadID {
		msgs := make([]*mailbox.MessageMeta, 0, len(fetchList))
		for _, fe := range fetchList {
			msgs = append(msgs, fe.msg)
		}
		threadIDs = s.threadIDs(msgs)
	}
	// Keywords are announced once, before the first message writer is opened.
	//
	// It used to be announced from inside the message block, and that block
	// holds the connection's encoder: CreateMessage takes it and Close releases
	// it. Writing an untagged response from in there asks the same goroutine
	// for the same encoder a second time and it stops there for good -- with
	// the msgcache handle still open, so every other session of that user
	// queued behind it (#1543). The holder is invisible in a goroutine dump
	// because the holder is the blocked goroutine itself.
	//
	// Announced for every message in the list, not only the ones the filters
	// below will return: FLAGS names what the mailbox supports, so a keyword
	// belonging to a message that is skipped is still true of the mailbox.
	if markSeen {
		s.viewChanging()
	}
	if opts.Flags || markSeen {
		var kws []string
		for _, fe := range fetchList {
			kws = append(kws, fe.msg.Keywords...)
		}
		if err := s.announceNewKeywords(w, kws); err != nil {
			return err
		}
	}

	// Implicit \Seen goes to storage after the responses, in one pass, the way
	// STORE writes its own (#1724).
	var seenWrites []pendingStore
	// RFC 3516: a section that cannot be decoded fails the command.
	var binaryErr error
	// A message read short is answered NO, not with what an empty read parses to.
	var readErr error
	var readUID uint32
	noteReadErr := func(uid uint32, err error) {
		if readErr == nil {
			readErr, readUID = err, uid
		}
	}
	for _, fe := range fetchList {
		m := fe.msg
		// CHANGEDSINCE filter - skip messages whose modseq has not moved
		// past the client's last-known value (RFC 4551 §3.3.1).
		if opts.ChangedSince > 0 && m.ModSeq <= opts.ChangedSince {
			continue
		}
		seqNum := fe.seqNum
		if !numSetContains(numSet, seqNum, imaplib.UID(m.UID)) {
			continue
		}
		if s.fetchMessage(m.UID) {
			continue
		}
		mw := w.CreateMessage(seqNum)
		msgBody := &fetchBody{s: s, m: m}
		// What this response could not produce, gathered per message rather
		// than per attribute: one message the server answered short is one
		// event, whether it lost the envelope, the structure, or the body.
		var unreadable []string
		// The reason is the worst one seen: an attribute that could not be read
		// from a file that is there says more than one lost because the message
		// had been expunged, and a message that produced both is the first.
		reason := ""
		var reasonErr error
		mark := func(what string, err error) {
			unreadable = append(unreadable, what)
			r := unreadableReason(err)
			if r == reasonUnreadable && err != nil && s.expungedUnderUs(m, err) {
				r = reasonGone
			}
			if reason == "" || r == reasonUnreadable {
				reason, reasonErr = r, err
			}
			// An attribute of a message that is there and could not be read
			// ends the command NO once the other messages are sent: answered
			// short, the client takes what it got for the message (reviewer,
			// 2026-12-06). A message expunged under the read stays OK.
			if err != nil && r != reasonGone {
				noteReadErr(m.UID, err)
			}
		}
		// Implicit \Seen: update index before writing FLAGS so the response
		// carries the new flag set (whether or not the client asked for FLAGS).
		seenJustSet := false
		if markSeen && !hasFlag(m.Flags, `\Seen`) {
			// Add the flag, do not declare the set. The flags in hand came from
			// the read this response is built on; writing them back as an
			// absolute list drops anything another session set in between
			// (#1250).
			if uerr := s.folderMailbox().UpdateFlags(s.folder.ID, m.UID, mailbox.FlagsUpdate{Mode: mailbox.FlagsAdd, Flags: []string{`\Seen`}}); uerr == nil {
				m.Flags = append(append([]string(nil), m.Flags...), `\Seen`)
				seenJustSet = true
				s.emitMailboxChange(s.folder, locks.EventChanged, m.UID)
				// The name is what a maildir reconcile restores from, so an
				// index-only \Seen was reverted by the next pass (#1784).
				if name, nameErr := s.folderMailbox().MessagePath(s.folder.Name, m); nameErr == nil {
					seenWrites = append(seenWrites, pendingStore{
						seqNum: seqNum, uid: m.UID,
						newFlags: m.Flags, newKW: m.Keywords,
						filename: name, altTier: m.AltTier,
					})
				}
			}
		}
		if opts.Flags || seenJustSet {
			mw.WriteFlags(s.withRecent(toImapFlags(append(m.Flags, m.Keywords...)), m.UID))
		}
		if opts.UID {
			mw.WriteUID(imaplib.UID(m.UID))
		}
		if opts.InternalDate {
			mw.WriteInternalDate(m.InternalDate)
		}
		if opts.RFC822Size {
			// The cache first, as the reference's index_mail_get_*_size do: a
			// listing that has the numbers must not reach storage for them.
			size, vsize, cached := envCache.Sizes(m)
			if !cached {
				var serr error
				size, vsize, serr = s.folderMailbox().MessageSize(s.folder.Name, m)
				if serr != nil {
					// The number still goes out, from the record: the one
					// attribute here with a second source, so a wrong answer is
					// otherwise mute.
					mark("rfc822.size", serr)
				}
				envCache.StoreSizes(m, size, vsize)
			}
			if vsize != 0 {
				size = vsize
			}
			mw.WriteRFC822Size(int64(size))
		}
		if opts.ModSeq && m.ModSeq > 0 {
			mw.WriteModSeq(m.ModSeq)
		}
		if opts.EmailID {
			mw.WriteEmailID(mailbox.FormatObjectID(m.GUID)) // RFC 8474 OBJECTID
		}
		if opts.ThreadID {
			// RFC 8474: NIL means the server cannot determine a thread, which
			// is exactly true for an account the migration step has not
			// reached -- and is what this answered for every message before
			// threading existed.
			mw.WriteThreadID(threadIDs[m.UID])
		}
		if opts.Envelope && !s.readableSelected(m) {
			mark("envelope", errNoRecordAddress)
		} else if opts.Envelope {
			// One text, whoever wrote it: built from the raw header by the
			// reference's rules, so an encoded word and an address group reach
			// the client as the message wrote them (#1714).
			if text, ok := envCache.EnvelopeText(m); ok {
				mw.WriteEnvelopeRaw(text)
			} else if rc, ferr := msgBody.open(); ferr == nil {
				rd := &missReader{r: rc}
				hdr, _ := textproto.ReadHeader(bufio.NewReader(rd))
				rc.Close()
				if rerr := rd.missed(m); rerr != nil {
					mark("envelope", rerr)
				} else {
					text := msgcache.EnvelopeTextOf(hdr)
					mw.WriteEnvelopeRaw(text)
					envCache.StoreFromHeader(m, hdr, text)
					envCache.StoreSentDate(m, imapserver.ExtractEnvelope(hdr).Date)
				}
			} else {
				mark("envelope", ferr)
			}
		}
		if opts.BodyStructure != nil && !s.readableSelected(m) {
			mark("bodystructure", errNoRecordAddress)
		} else if opts.BodyStructure != nil {
			if bs := envCache.BodyStructure(m); bs != nil {
				mw.WriteBodyStructure(bs)
			} else if rc, ferr := msgBody.open(); ferr == nil {
				rd := &missReader{r: rc}
				bs := imaptext.Canonical(imapserver.ExtractBodyStructure(rd))
				rerr := rd.missedWhole(m)
				rc.Close()
				if rerr != nil {
					mark("bodystructure", rerr)
				} else {
					mw.WriteBodyStructure(bs)
					envCache.StoreBodyStructure(m, bs)
				}
			} else {
				mark("bodystructure", ferr)
			}
		}
		if opts.Preview != nil {
			// RFC 8970: the cached text answers both forms. On a miss LAZY
			// gets NIL and no disk read (§4.1); the plain form makes the text
			// and caches it, the record JMAP reads too. A message with no
			// preview has an empty text, never NIL (§3.2).
			if text, ok := envCache.Preview(m); ok {
				mw.WritePreview(&text)
			} else if opts.Preview.Lazy {
				mw.WritePreview(nil)
			} else if !s.readableSelected(m) {
				mark("preview", errNoRecordAddress)
			} else if rc, ferr := msgBody.open(); ferr == nil {
				rd := &missReader{r: rc}
				text, _ := preview.Generate(rd)
				rerr := rd.missed(m)
				rc.Close()
				if rerr != nil {
					mark("preview", rerr)
				} else {
					mw.WritePreview(&text)
					envCache.StorePreview(m, text)
				}
			} else {
				mark("preview", ferr)
			}
		}
		for _, section := range opts.BodySection {
			if !s.readableSelected(m) {
				if slog.Default().Enabled(context.Background(), slog.LevelDebug) &&
					section.Specifier == imaplib.PartSpecifierNone && len(section.Part) == 0 {
					slog.Debug("imap: fetch body[] no filename",
						"user", s.userInfo.Username,
						"folder", s.folder.Name,
						"uid", m.UID,
					)
				}
				mark("body["+string(section.Specifier)+"]", errNoRecordAddress)
				break
			}
			rc, ferr := msgBody.open()
			if ferr != nil {
				if slog.Default().Enabled(context.Background(), slog.LevelDebug) &&
					section.Specifier == imaplib.PartSpecifierNone && len(section.Part) == 0 {
					slog.Debug("imap: fetch body[] file error",
						"user", s.userInfo.Username,
						"folder", s.folder.Name,
						"uid", m.UID,
						"err", ferr,
					)
				}
				mark("body["+string(section.Specifier)+"]", ferr)
				break
			}
			var extracted []byte
			var rerr error
			if rr, ok := rc.(mailbox.RangeReader); ok && wholeMessage(section) {
				extracted, rerr = readRange(rr, orAll(section.Partial))
			} else if wholeMessage(section) {
				extracted, rerr = readStreamRange(rc, orAll(section.Partial))
			} else {
				src := &bodyReadErr{r: rc}
				extracted, rerr = imapserver.ExtractBodySection(src, section), src.err
			}
			rc.Close()
			if rerr != nil {
				mark("body["+string(section.Specifier)+"]", rerr)
				break
			}
			if extracted == nil {
				// The section could not be produced: since #1377 the library
				// serves a message whose header it cannot parse, so what is
				// left is a part spec that needs a parse the message does not
				// support. An empty literal is the only thing the protocol
				// lets us put here, so the reason goes to the log rather than
				// nowhere -- a client seeing {0} has no way to tell "empty"
				// from "we could not".
				// The file read fine and the section could not be produced,
				// so this is never the expunge race.
				mark("body["+string(section.Specifier)+"]", nil)
				extracted = []byte{}
			}
			if slog.Default().Enabled(context.Background(), slog.LevelDebug) &&
				section.Specifier == imaplib.PartSpecifierNone && len(section.Part) == 0 {
				sum := md5.Sum(extracted)
				slog.Debug("imap: fetch body[]",
					"user", s.userInfo.Username,
					"folder", s.folder.Name,
					"uid", m.UID,
					"size", len(extracted),
					"md5", fmt.Sprintf("%x", sum),
				)
			}
			switch section.Specifier {
			case imaplib.PartSpecifierHeader, imaplib.PartSpecifierMIME:
				s.statsFetchHdr++
				s.statsFetchHdrB += int64(len(extracted))
			default:
				s.statsFetchBody++
				s.statsFetchBodyB += int64(len(extracted))
			}
			bw := mw.WriteBodySection(section, int64(len(extracted)))
			io.Copy(bw, bytes.NewReader(extracted)) //nolint:errcheck
			bw.Close()
		}
		for _, section := range opts.BinarySection {
			if !s.readableSelected(m) {
				mark("binary[]", errNoRecordAddress)
				break
			}
			rc, ferr := msgBody.open()
			if ferr != nil {
				mark("binary[]", ferr)
				break
			}
			body, rerr := io.ReadAll(rc)
			rc.Close()
			if rerr != nil {
				mark("binary[]", rerr)
				break
			}
			decoded, derr := imaptext.BinarySection(body, section.Part)
			if derr != nil {
				binaryErr = derr
				continue
			}
			decoded = imaptext.BinaryPartial(decoded, section.Partial)
			s.statsFetchBody++
			s.statsFetchBodyB += int64(len(decoded))
			bw := mw.WriteBinarySection(section, int64(len(decoded)))
			io.Copy(bw, bytes.NewReader(decoded)) //nolint:errcheck
			bw.Close()
		}
		for _, section := range opts.BinarySectionSize {
			if !s.readableSelected(m) {
				mark("binary.size[]", errNoRecordAddress)
				break
			}
			rc, ferr := msgBody.open()
			if ferr != nil {
				mark("binary.size[]", ferr)
				break
			}
			body, rerr := io.ReadAll(rc)
			rc.Close()
			if rerr != nil {
				mark("binary.size[]", rerr)
				break
			}
			decoded, derr := imaptext.BinarySection(body, section.Part)
			if derr != nil {
				binaryErr = derr
				continue
			}
			mw.WriteBinarySectionSize(section, uint32(len(decoded)))
		}
		if len(unreadable) > 0 {
			metricUnreadable.WithLabelValues("fetch", reason).Inc()
			// A message expunged under the read is not an error, as the
			// reference's FETCH has it: counted, and a Debug line.
			slog.Log(context.Background(), unreadableLevel(reason), "imap: fetch answered without attributes it could not read",
				"user", s.userInfo.Username, "folder", s.folder.Name,
				"uid", m.UID, "reason", reason,
				"missing", strings.Join(unreadable, ","), "err", reasonErr)
		}
		msgBody.close()
		mw.Close() //nolint:errcheck
	}
	if len(seenWrites) > 0 {
		s.writeFlagsToStorage(seenWrites)
	}
	if errors.Is(readErr, mailcrypt.ErrUserKeyLocked) {
		return errKeyLocked
	}
	if errors.Is(readErr, mailcrypt.ErrNoShareCopy) {
		return errNoShareCopy
	}
	if readErr != nil {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo,
			Text: fmt.Sprintf("Message UID %d could not be read: %v", readUID, readErr)}
	}
	switch {
	case errors.Is(binaryErr, imaptext.ErrUnknownCTE):
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Code: imaplib.ResponseCodeUnknownCTE,
			Text: "Unknown Content-Transfer-Encoding"}
	case errors.Is(binaryErr, imaptext.ErrInvalidMIME):
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Code: imaplib.ResponseCodeParse,
			Text: "Invalid data in MIME part"}
	}
	return nil
}

func (s *session) Store(w *imapserver.FetchWriter, numSet imaplib.NumSet, storeFlags *imaplib.StoreFlags, opts *imaplib.StoreOptions) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Store")
	tStore := time.Now()
	numSet = s.resolveSearchRes(numSet)
	if s.folder == nil {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "No mailbox selected"}
	}
	if err := s.refuseReadOnly(); err != nil {
		return err
	}
	if storeFlags != nil {
		if err := refuseRecent(storeFlags.Flags); err != nil {
			return err
		}
		if err := s.requireAllRightsOnSelected(storeFlagRights(storeFlags.Flags)); err != nil {
			return err
		}
	}
	msgs, err := readForWrite(s.folderMailbox(), s.folder.ID)
	if err != nil {
		return err
	}
	tUpdate := time.Now()

	uidToClientSeq := make(map[uint32]uint32, len(s.knownMsgs))
	for i, km := range s.knownMsgs {
		uidToClientSeq[km.uid] = uint32(i + 1)
	}
	numSet = resolveStar(numSet, msgs, uidToClientSeq)

	// CONDSTORE STORE (UNCHANGEDSINCE N) - RFC 7162 §3.1.3.
	// Any message whose current modseq is greater than the client's
	// last-known value is *skipped* (no flag update, no FETCH response).
	// The list of skipped UIDs is returned as the MODIFIED response code
	// after STORE completes so the client can re-sync those messages.
	unchangedSince := uint64(0)
	if opts != nil {
		unchangedSince = opts.UnchangedSince
	}
	var modifiedUIDs imaplib.UIDSet

	virtualSel := s.isVirtualSelected()
	msgByUID := make(map[uint32]*mailbox.MessageMeta, len(msgs))
	for _, m := range msgs {
		msgByUID[m.UID] = m
	}

	// Pass 1: determine which messages to update and compute new flag sets.
	var pending []pendingStore
	batchUpdates := make(map[uint32]mailbox.FlagsUpdate)

	for _, m := range msgs {
		seqNum, ok := uidToClientSeq[m.UID]
		if !ok {
			continue
		}
		if !numSetContains(numSet, seqNum, imaplib.UID(m.UID)) {
			continue
		}
		if unchangedSince > 0 && m.ModSeq > unchangedSince {
			modifiedUIDs.AddNum(imaplib.UID(m.UID))
			continue
		}
		current := append(m.Flags, m.Keywords...)
		wasDeleted := hasFlag(current, `\Deleted`)
		allNew := applyStoreFlags(current, storeFlags)
		if !wasDeleted && hasFlag(allNew, `\Deleted`) {
			s.statsDeleted++
		}
		var newFlags, newKW []string
		for _, f := range allNew {
			if strings.HasPrefix(f, `\`) {
				newFlags = append(newFlags, f)
			} else {
				newKW = append(newKW, f)
			}
		}
		// FLAGS (...) declares the set, so the set is what we send. +FLAGS and
		// -FLAGS are deltas by definition: send the named flags and let the
		// index resolve them against the record under its own lock. Sending the
		// computed set instead would carry this read forward and overwrite
		// whatever another session changed in between (#1250).
		upd := mailbox.FlagsUpdate{Flags: newFlags, Keywords: newKW}
		switch storeFlags.Op {
		case imaplib.StoreFlagsAdd:
			upd = storeDelta(storeFlags, mailbox.FlagsAdd)
		case imaplib.StoreFlagsDel:
			upd = storeDelta(storeFlags, mailbox.FlagsRemove)
		}
		// The driver renames the file to carry the flags, so it is handed the
		// name it holds now -- resolved from the record, not carried in it.
		storeName, nameErr := "", error(nil)
		if !virtualSel {
			storeName, nameErr = s.folderMailbox().MessagePath(s.folder.Name, m)
		}
		if nameErr != nil {
			slog.Warn("imap: store cannot name the message, so its flags stay in the index only",
				"user", s.userInfo.Username, "folder", s.folder.Name, "uid", m.UID, "err", nameErr)
			storeName = ""
		}
		pending = append(pending, pendingStore{seqNum, m.UID, newFlags, newKW, storeName, m.AltTier})
		batchUpdates[m.UID] = upd
	}

	var virtualCopies map[uint32]virtualCopy
	if virtualSel && len(batchUpdates) > 0 {
		// The copy is the message: it takes the change, and the virtual record
		// then takes the set the copy ended with, moving its own modseq.
		onCopies, copies, cerr := s.storeOnCopies(msgByUID, batchUpdates, storeFlagRights(storeFlags.Flags))
		if cerr != nil {
			return dependencyError(cerr)
		}
		batchUpdates, virtualCopies = onCopies, copies
		kept := pending[:0]
		for _, p := range pending {
			if _, ok := batchUpdates[p.uid]; ok {
				kept = append(kept, p)
			}
		}
		pending = kept
	}

	// Pass 2: single lock/reload/flush for all flag updates.
	var results map[uint32]mailbox.FlagsResult
	if len(batchUpdates) > 0 {
		var err error
		results, err = s.ops.UpdateFlags(s.folderMailbox(), s.folder, batchUpdates)
		if err != nil {
			// Classified before it leaves: an unwrapped error becomes
			// NO [SERVERBUG] in the library, which tells the client this
			// server is broken when the lock service is merely restarting.
			return dependencyError(err)
		}
		// Under a delta the resulting set is only known after the write, so the
		// untagged FETCH reports what the index holds rather than what this
		// command predicted from its own read.
		for i := range pending {
			if r, ok := results[pending[i].uid]; ok {
				pending[i].newFlags, pending[i].newKW = r.Flags, r.Keywords
			}
		}
	}
	// Registered before the storage write below, so LIFO runs it after: the
	// window has to contain the rename pass, which is where the measured part
	// of a slow STORE stopped short of the stall it was meant to explain.
	getMS, updMS := tUpdate.Sub(tStore).Milliseconds(), time.Since(tUpdate).Milliseconds()
	s.storeRenameMS, s.storeNameMS, s.storeRenamed = 0, 0, 0
	defer func() {
		slog.Debug("imap: store timing",
			"user", s.userInfo.Username, "folder", s.folder.Name, "count", len(batchUpdates),
			"getmsgs_ms", getMS,
			"update_ms", updMS,
			"rename_ms", s.storeRenameMS,
			"names_ms", s.storeNameMS,
			"renamed", s.storeRenamed,
			"total_ms", time.Since(tStore).Milliseconds(),
		)
	}()

	// Pass 3: send FETCH responses using modseqs returned from the batch.
	// Also update knownMsgs.modseq so the post-command Poll skips these
	// messages - without this Poll would see modseq changed and emit a
	// second duplicate * FETCH for every STOREd message.
	for i := range s.knownMsgs {
		if r, ok := results[s.knownMsgs[i].uid]; ok {
			s.knownMsgs[i].modseq = r.ModSeq
		}
	}
	if !storeFlags.Silent {
		// Collect all new keywords across pending messages and announce once.
		var allNewKWs []string
		seen := make(map[string]struct{})
		for _, p := range pending {
			for _, kw := range p.newKW {
				if _, dup := seen[kw]; !dup {
					seen[kw] = struct{}{}
					allNewKWs = append(allNewKWs, kw)
				}
			}
		}
		if err := s.announceNewKeywords(w, allNewKWs); err != nil {
			return err
		}
		for _, p := range pending {
			s.viewChanging()
			mw := w.CreateMessage(p.seqNum)
			mw.WriteFlags(s.withRecent(toImapFlags(append(p.newFlags, p.newKW...)), p.uid))
			mw.WriteUID(imaplib.UID(p.uid))
			if r := results[p.uid]; r.ModSeq > 0 {
				mw.WriteModSeq(r.ModSeq)
			}
			mw.Close() //nolint:errcheck
		}
	}

	// One point, after the index has settled what the set is and after imapsieve
	// has had its say: a driver that keeps flags outside the index is told the
	// whole set once. Maildir is that driver -- its filename is where the state
	// lives, and a change that never reaches the name leaves the store
	// describing the message as it was delivered (#1601).
	//
	// After the script, not before: a FLAG cause may refile the message, and a
	// rename racing that leaves the script looking for a name that no longer
	// exists. A message the script moved has no file left here, and this skips
	// it rather than writing flags into the folder it left.
	if !virtualSel {
		defer s.writeFlagsToStorage(pending)
	}

	// imapsieve (RFC 6785): after the STORE responses are sent, the FLAG cause
	// fires on the selected mailbox for each message whose flags changed; the
	// script may refile / discard / reflag it. Gated on a bound script (or
	// globals) so a bulk STORE with no imapsieve script fetches nothing.
	if eng := s.srv.opts.SieveEngine; eng != nil && eng.ImapSieveEnabled() && storeFlags != nil && len(pending) > 0 {
		changed := make([]string, 0, len(storeFlags.Flags))
		for _, fl := range storeFlags.Flags {
			changed = append(changed, string(fl))
		}
		// Scripts are resolved once per folder: a bulk STORE would otherwise ask
		// the annotation dict for every message it touched (#1902).
		if virtualSel {
			s.imapSieveOnCopies(pending, virtualCopies, changed)
		} else if scriptName := s.imapSieveScriptName(s.folderNS, s.folder.Name, s.folder.GUID); scriptName != "" || eng.HasImapGlobals() {
			for _, p := range pending {
				s.runImapSieveScript(scriptName, "FLAG", s.folder.Name, s.folder.Name, s.folderNS, s.folder, p.uid, p.filename, p.altTier, "", changed)
			}
		}
	}

	if len(modifiedUIDs) > 0 {
		return &imaplib.Error{
			Type: imaplib.StatusResponseTypeOK,
			Code: imaplib.ResponseCode(string(imaplib.ResponseCodeModified) + " " + modifiedUIDs.String()),
			Text: "Some messages had a modseq greater than the supplied UNCHANGEDSINCE value",
		}
	}
	return nil
}

func (s *session) Copy(numSet imaplib.NumSet, dest string) (*imaplib.CopyData, error) {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Copy")
	tCopy := time.Now()
	numSet = s.resolveSearchRes(numSet)
	if target, redirected, err := s.virtualSaveTarget(dest); err != nil {
		return nil, err
	} else if redirected {
		_, err := s.Copy(numSet, target) // no COPYUID, as for APPEND
		return nil, err
	}
	if s.folder == nil {
		return nil, &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "No mailbox selected"}
	}
	if err := s.requireRightOnSelected(mailbox.RightRead); err != nil {
		return nil, err
	}
	destH, destRel, destFolder, err := s.ensureFolderHandle(dest)
	if err != nil {
		return nil, tryCreate(err)
	}
	if err := s.requireRight(destH, destRel, mailbox.RightInsert); err != nil {
		return nil, err
	}
	msgs, err := readForWrite(s.folderMailbox(), s.folder.ID)
	if err != nil {
		return nil, err
	}
	copyUIDToClientSeq := make(map[uint32]uint32, len(s.knownMsgs))
	for i, km := range s.knownMsgs {
		copyUIDToClientSeq[km.uid] = uint32(i + 1)
	}
	numSet = resolveStar(numSet, msgs, copyUIDToClientSeq)
	var selected []*mailbox.MessageMeta
	for _, m := range msgs {
		seqNum, ok := copyUIDToClientSeq[m.UID]
		if !ok || !numSetContains(numSet, seqNum, imaplib.UID(m.UID)) {
			continue
		}
		selected = append(selected, m)
	}
	// The selected-message read: a virtual record reads its copy (as the
	// reference does), whose stored body is not the selected folder's.
	virtual := s.isVirtualSelected()
	done, err := s.ops.CopyIn(mailops.CopyRequest{
		Src: s.folderMailbox(), Dst: destH.mailbox(), SrcName: s.folder.Name, DstName: destRel,
		DstFolder: destFolder, Msgs: selected, Read: s.fetchSelected,
		Seal: func(m *mailbox.MessageMeta) bool { return m.VirtualBacking == 0 || !virtual },
	})
	var refused *mailops.RefusedError
	var readErr *mailops.ReadError
	switch {
	case errors.As(err, &refused):
		return nil, s.quotaRefusal(refused)
	case errors.As(err, &readErr) && s.expungedUnderUs(readErr.Msg, readErr.Err):
		// RFC 2180 §4.4.1: a failed COPY leaves the destination as it was.
		saves := make([]*mailbox.MessageMeta, len(done))
		for i, c := range done {
			saves[i] = c.Saved.Meta
		}
		s.undoCopies(destH, destRel, destFolder, saves)
		return nil, &imaplib.Error{Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCode("EXPUNGEISSUED"),
			Text: "Some of the requested messages no longer exist."}
	case errors.Is(err, mailbox.ErrFolderGone):
		return nil, tryCreate(err)
	case err != nil:
		return nil, fmt.Errorf("imap/copy: %w", err)
	}
	var srcUIDs, dstUIDs imaplib.UIDSet
	count := len(done)
	type copiedMsg struct {
		uid      uint32
		filename string
	}
	copied := make([]copiedMsg, 0, len(done))
	for _, c := range done {
		srcUIDs.AddNum(imaplib.UID(c.Src.UID))
		dstUIDs.AddNum(imaplib.UID(c.Saved.Meta.UID))
		copied = append(copied, copiedMsg{uid: c.Saved.Meta.UID, filename: c.Saved.Filename})
	}
	// imapsieve (RFC 6785): COPY cause fires on the destination mailbox for each
	// copied message, after the copy is recorded (so COPYUID reflects the initial
	// landing). Scripts may refile / discard / reflag the copy.
	if s.srv.opts.SieveEngine != nil {
		for _, cm := range copied {
			s.runImapSieveEvent("COPY", dest, destRel, destH, destFolder, cm.uid, cm.filename, false, s.folder.Name, nil)
		}
	}
	slog.Debug("imap: copy timing",
		"user", s.userInfo.Username, "src", s.folder.Name, "dst", dest,
		"count", count, "total_ms", time.Since(tCopy).Milliseconds())
	// COPYUID needs at least one pair; the encoder rejects an empty set and
	// would truncate the reply mid-line. A zero-match COPY is a plain OK.
	if count == 0 {
		return nil, nil
	}
	return &imaplib.CopyData{
		UIDValidity: destFolder.UIDValidity,
		SourceUIDs:  srcUIDs,
		DestUIDs:    dstUIDs,
	}, nil
}

func (s *session) Namespace() (*imaplib.NamespaceData, error) {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Namespace")
	specs := s.srv.opts.Namespaces
	if len(specs) == 0 {
		specs = defaultNamespaces
	}
	var data imaplib.NamespaceData
	for _, ns := range specs {
		// Hidden, not List: a namespace kept out of wildcard LIST is still
		// advertised here, and only hidden=yes takes it out of this reply.
		if ns.Hidden {
			continue
		}
		// An owner-templated prefix is advertised truncated at the variable
		// (user/%u/ -> user/): the prefix is what a client prepends to a
		// name, and the template prepends to nothing (#1171).
		desc := imaplib.NamespaceDescriptor{Prefix: mailbox.AdvertisedPrefix(ns.Prefix), Delim: ns.Separator}
		switch ns.Type {
		case NamespacePersonal:
			data.Personal = append(data.Personal, desc)
		case NamespaceOther:
			data.Other = append(data.Other, desc)
		case NamespaceShared:
			data.Shared = append(data.Shared, desc)
		}
	}
	return &data, nil
}

// defaultNamespaces is the backwards-compatible fallback applied when
// Options.Namespaces is empty: a single personal namespace with the
// "/" separator, matching pre-v1.20 single-namespace behaviour.
var defaultNamespaces = []NamespaceSpec{
	{Type: NamespacePersonal, Prefix: "", Separator: '.', List: ListYes, Mailboxes: mailbox.DefaultMailboxes()},
}

// GetMetadata implements RFC 5464 GETMETADATA. mailbox == "" requests
// server-scope annotations (stored under INBOX's GUID with a vendor
// prefix so they cannot collide with INBOX's own mailbox attributes).
// Per RFC 5464, options.Depth controls whether entries below the
// requested name are included (0 = exact, 1 = direct children,
// infinity = whole subtree); options.MaxSize lets the server elide
// entries larger than the supplied byte cap.
func (s *session) GetMetadata(folder string, entries []string, opts *imaplib.GetMetadataOptions) (*imaplib.GetMetadataData, error) {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "GetMetadata")
	if s.srv.opts.MetadataDict == nil {
		return nil, &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Metadata storage not configured"}
	}
	h, guid, err := s.metadataResolve(folder)
	if err != nil {
		return nil, err
	}
	depth := imaplib.GetMetadataDepthZero
	var maxSize *uint32
	if opts != nil {
		depth = opts.Depth
		maxSize = opts.MaxSize
	}
	out := map[string]*[]byte{}
	if !s.metadataOn {
		return s.getOpenMetadata(h, folder, guid, entries, depth, maxSize, out)
	}
	for _, entry := range entries {
		scope, attrName, err := mailbox.ParseAttrEntry(entry)
		if root, ok := mailbox.ParseAttrScopeRoot(entry); ok {
			scope, attrName, err = root, "", nil
		}
		if err != nil {
			return nil, &imaplib.Error{Type: imaplib.StatusResponseTypeBad, Text: err.Error()}
		}
		if err := s.collectMetadata(h, folder, guid, scope, attrName, entry, depth, maxSize, out); err != nil {
			return nil, err
		}
	}
	return &imaplib.GetMetadataData{Mailbox: folder, Entries: out}, nil
}

// collectMetadata pulls either an exact key or a prefix iteration into out.
// Depth 0 = the entry itself; Depth 1 = entry + immediate children;
// Depth Infinity = entry + whole subtree. An empty attrName is the scope
// root, which has no value of its own and whose children start at the
// scope's prefix.
func (s *session) collectMetadata(
	h *nsHandle, folder string, guid [16]byte,
	scope mailbox.AttrScope, attrName, requestedEntry string,
	depth imaplib.GetMetadataDepth, maxSize *uint32,
	out map[string]*[]byte,
) error {
	if folder != "" && mailbox.ServerSubtree(attrName) {
		return nil
	}
	if isSpecialUseEntry(folder, scope, attrName) {
		s.putSpecialUse(folder, requestedEntry, maxSize, out)
		return nil
	}
	ctx := context.Background()
	ops := s.metadataOps()

	if attrName != "" {
		exactKey := s.metadataKey(h, folder, guid, scope, attrName)
		exactVals, found, err := s.srv.opts.MetadataDict.Lookup(ctx, ops, exactKey)
		if err != nil {
			return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Metadata lookup failed: " + err.Error()}
		}
		if found && len(exactVals) > 0 {
			v := exactVals[0]
			if maxSize == nil || uint32(len(v)) <= *maxSize {
				out[requestedEntry] = &v
			}
		}
	}

	if depth == imaplib.GetMetadataDepthZero {
		return nil
	}

	flags := dict.IterSortByKey
	if depth == imaplib.GetMetadataDepthInfinity {
		flags |= dict.IterRecurse
	}
	prefix := s.metadataPrefix(h, folder, guid, scope)
	if attrName != "" {
		prefix += attrName + "/"
	}
	it, err := s.srv.opts.MetadataDict.Iterate(ctx, ops, prefix, flags)
	if err != nil {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Metadata iterate failed: " + err.Error()}
	}
	defer it.Close() //nolint:errcheck
	stripPrefix := s.metadataPrefix(h, folder, guid, scope)
	for it.Next() {
		k := it.Key()
		vs := it.Values()
		if len(vs) == 0 {
			continue
		}
		v := vs[0]
		if maxSize != nil && uint32(len(v)) > *maxSize {
			continue
		}
		entryName := mailbox.TrimAttrPrefix(k, stripPrefix)
		if entryName == "" || folder != "" && mailbox.ServerSubtree(entryName) || isSpecialUseEntry(folder, scope, entryName) {
			continue
		}
		out[mailbox.FormatAttrEntry(scope, entryName)] = &v
	}
	if err := it.Err(); err != nil {
		return err
	}
	if attrName == "" && isSpecialUseEntry(folder, scope, specialUseAttrName) {
		s.putSpecialUse(folder, metadataOpenEntryName, maxSize, out)
	}
	return nil
}

// SetMetadata implements RFC 5464 SETMETADATA. A nil value in entries
// means "remove that attribute" (per the spec). Server-scope ops use
// mailbox == "".
func (s *session) SetMetadata(folder string, entries map[string]*[]byte) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "SetMetadata")
	if s.srv.opts.MetadataDict == nil {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Metadata storage not configured"}
	}
	if !s.metadataOn {
		for entry := range entries {
			if !metadataOpenEntry(folder, entry) {
				return errMetadataNotOffered
			}
		}
	}
	h, guid, err := s.metadataResolve(folder)
	if err != nil {
		return err
	}
	ctx := context.Background()
	tx, err := s.srv.opts.MetadataDict.Begin(ctx, s.metadataOps())
	if err != nil {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Metadata begin failed: " + err.Error()}
	}
	for entry, value := range entries {
		scope, attrName, err := mailbox.ParseAttrEntry(entry)
		if err != nil {
			_ = tx.Rollback()
			return &imaplib.Error{Type: imaplib.StatusResponseTypeBad, Text: err.Error()}
		}
		if folder != "" && mailbox.ServerSubtree(attrName) {
			_ = tx.Rollback()
			return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Entry " + entry + " is reserved"}
		}
		if isSpecialUseEntry(folder, scope, attrName) {
			_ = tx.Rollback()
			return errSpecialUseReadOnly
		}
		key := s.metadataKey(h, folder, guid, scope, attrName)
		if value == nil {
			if err := tx.Unset(key); err != nil {
				_ = tx.Rollback()
				return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Metadata unset failed: " + err.Error()}
			}
			continue
		}
		if err := tx.Set(key, *value); err != nil {
			_ = tx.Rollback()
			return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Metadata set failed: " + err.Error()}
		}
	}
	res, err := tx.Commit()
	if err != nil {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Metadata commit failed: " + err.Error()}
	}
	if res != dict.CommitOK {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Metadata commit returned " + strconv.Itoa(int(res))}
	}
	return nil
}

// metadataResolve returns the namespace handle and folder GUID used
// for keying the requested folder's attributes. Server-scope ops
// (folder == "") hash under the personal INBOX's GUID - server-scope
// state is per-user, never per-namespace.
func (s *session) metadataResolve(folder string) (*nsHandle, [16]byte, error) {
	target := folder
	if target == "" {
		target = "INBOX"
	}
	h, rel, err := s.dispatch(target)
	if err != nil {
		return nil, [16]byte{}, err
	}
	// RFC 5464 mailbox METADATA is gated by ACL: the accessing user needs
	// the lookup right plus one access right. Server-scope (folder == "")
	// has no mailbox to gate. Owner / ACL-disabled short-circuit inside.
	if folder != "" {
		if err := s.requireMetadataAccess(h, rel); err != nil {
			return nil, [16]byte{}, err
		}
	}
	// The last OpenFolder outside ensureFolderHandle, and it carried the same
	// defect: METADATA on a name that resolves outside the mailbox answered OK
	// and left a complete index behind for a mailbox that does not exist
	// (#1072).
	exists, err := h.box.FolderExists(rel)
	if err != nil {
		return nil, [16]byte{}, err
	}
	if !exists {
		return nil, [16]byte{}, &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCodeNonExistent,
			Text: "No such mailbox",
		}
	}
	// The GUID is all this answers with, so the folder is opened as it is
	// (#1875).
	f, err := mailbox.Counting(h.mailbox()).Folder(rel, uint32(time.Now().Unix()))
	if err != nil {
		return nil, [16]byte{}, &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Mailbox lookup failed: " + err.Error()}
	}
	if f.GUID == ([16]byte{}) {
		return nil, [16]byte{}, &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "Mailbox missing GUID"}
	}
	return h, f.GUID, nil
}

func (s *session) metadataKey(h *nsHandle, folder string, guid [16]byte, scope mailbox.AttrScope, attrName string) string {
	if folder == "" {
		return mailbox.ServerAttrKey(scope, guid, attrName)
	}
	if h == nil || h == s.primary {
		return mailbox.AttrKey(scope, guid, attrName)
	}
	// Shared / public namespaces - priv/ keys carry an accessing-user
	// dimension so users do not see each other's private annotations
	// on the same shared folder. shared/ keys are global to the
	// folder regardless of accessing user.
	return mailbox.SharedAttrKey(scope, guid, s.userInfo.Username, attrName)
}

func (s *session) metadataPrefix(h *nsHandle, folder string, guid [16]byte, scope mailbox.AttrScope) string {
	if folder == "" {
		return mailbox.ServerAttrPrefix(scope, guid)
	}
	if h == nil || h == s.primary {
		return mailbox.AttrPrefix(scope, guid)
	}
	return mailbox.SharedAttrPrefix(scope, guid, s.userInfo.Username)
}

func (s *session) metadataOps() *dict.OpSettings {
	if s.userInfo == nil {
		return nil
	}
	return &dict.OpSettings{
		Username: s.userInfo.Username,
		HomeDir:  s.userInfo.Home,
	}
}

func (s *session) Move(w *imapserver.MoveWriter, numSet imaplib.NumSet, dest string) error {
	slog.Debug("imap: command", "sid", s.sid, "cmd", "Move")
	tMove := time.Now()
	numSet = s.resolveSearchRes(numSet)
	if s.folder == nil {
		return &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Text: "No mailbox selected"}
	}
	// MOVE expunges the source.
	if err := s.refuseReadOnly(); err != nil {
		return err
	}
	// Resolved before anything is touched: a refusal leaves the source whole.
	target, redirected, err := s.virtualSaveTarget(dest)
	if err != nil {
		return err
	}
	dest = target
	// MOVE = COPY + STORE \Deleted + EXPUNGE on the source, so the
	// caller must hold r on the source (to read the message), t (to
	// delete it), and e (to expunge it); plus i/p on the destination.
	if err := s.requireAllRightsOnSelected([]rune{
		mailbox.RightRead, mailbox.RightDeleteMessage, mailbox.RightExpunge,
	}); err != nil {
		return err
	}
	srcMailbox := s.folderMailbox()
	destH, destRel, destFolder, err := s.ensureFolderHandle(dest)
	if err != nil {
		return tryCreate(err)
	}
	if err := s.requireRight(destH, destRel, mailbox.RightInsert); err != nil {
		return err
	}
	// The source is read and expunged in one transaction: a record another
	// session changed in between is skipped, not expunged as read (#1805).
	srcTx, err := srcMailbox.Begin(s.folder.ID)
	if err != nil {
		return err
	}
	defer srcTx.Rollback()
	msgs, err := srcTx.Messages(mailbox.SeqSet{})
	if err != nil {
		return err
	}

	moveUIDToClientSeq := make(map[uint32]uint32, len(s.knownMsgs))
	for i, km := range s.knownMsgs {
		moveUIDToClientSeq[km.uid] = uint32(i + 1)
	}
	numSet = resolveStar(numSet, msgs, moveUIDToClientSeq)
	srcVirtual := s.isVirtualSelected()
	byUID := make(map[uint32]*mailbox.MessageMeta, len(msgs))
	for _, m := range msgs {
		byUID[m.UID] = m
	}

	var selected []*mailbox.MessageMeta
	seqOf := make(map[uint32]uint32)
	for _, m := range msgs {
		seqNum, ok := moveUIDToClientSeq[m.UID]
		if !ok || !numSetContains(numSet, seqNum, imaplib.UID(m.UID)) {
			continue
		}
		selected = append(selected, m)
		seqOf[m.UID] = seqNum
	}
	req := mailops.MoveRequest{
		Src: srcMailbox, Dst: destH.mailbox(),
		SrcFolder: s.folder, DstFolder: destFolder,
		SrcName: s.folder.Name, DstName: destRel,
		Msgs: selected, Read: s.fetchSelected,
	}
	hits, err := s.ops.MoveIn(req)
	if errors.Is(err, mailbox.ErrFolderGone) {
		return tryCreate(err)
	}
	if err != nil {
		return fmt.Errorf("imap/move: %w", err)
	}
	var srcUIDs, dstUIDs imaplib.UIDSet
	for _, h := range hits {
		srcUIDs.AddNum(imaplib.UID(h.Src.UID))
		dstUIDs.AddNum(imaplib.UID(h.Dst.UID))
	}

	// COPYUID needs at least one pair; the encoder rejects an empty set and
	// would truncate the reply mid-line. A zero-match MOVE is a plain OK.
	// Into a virtual mailbox there is none: the uids are the save folder's.
	if len(hits) > 0 && !redirected {
		if err := w.WriteCopyData(&imaplib.CopyData{
			UIDValidity: destFolder.UIDValidity,
			SourceUIDs:  srcUIDs,
			DestUIDs:    dstUIDs,
		}); err != nil {
			return err
		}
	}

	// Out of a virtual mailbox the source is the copy, expunged in its own
	// folder (as the reference does); a record leaves only if its copy did.
	gone := map[uint32]bool{}
	if srcVirtual {
		var vms []*mailbox.MessageMeta
		for _, h := range hits {
			vms = append(vms, byUID[h.Src.UID])
		}
		left, gerr := s.expungeCopies(vms)
		if gerr != nil {
			return dependencyError(gerr)
		}
		for _, g := range left {
			gone[g.UID] = true
		}
	} else {
		kept := s.ops.ExpungeMoved(req, srcTx, hits)
		for _, h := range hits {
			gone[h.Src.UID] = !kept[h.Src.UID]
		}
	}
	expunged := 0
	// Expunge source in descending seq order (RFC 6851 §3.3).
	for i := len(hits) - 1; i >= 0; i-- {
		h := hits[i]
		if !gone[h.Src.UID] {
			continue
		}
		expunged++
		seqNum := seqOf[h.Src.UID]
		s.viewChanging()
		if err := w.WriteExpunge(seqNum); err != nil {
			return err
		}
		kIdx := int(seqNum) - 1
		if kIdx >= 0 && kIdx < len(s.knownMsgs) {
			s.knownMsgs = append(s.knownMsgs[:kIdx], s.knownMsgs[kIdx+1:]...)
		}
	}
	s.folder.Messages -= uint32(expunged)
	// imapsieve (RFC 6785): a MOVE lands each message in the destination - the
	// COPY cause fires there after the move completes; scripts may refile/discard.
	if s.srv.opts.SieveEngine != nil {
		src := s.folder.Name
		for _, h := range hits {
			s.runImapSieveEvent("COPY", dest, destRel, destH, destFolder, h.Dst.UID, h.DstFile, false, src, nil)
		}
	}
	slog.Debug("imap: move timing",
		"user", s.userInfo.Username, "src", s.folder.Name, "dst", dest,
		"count", len(hits), "total_ms", time.Since(tMove).Milliseconds())
	return nil
}

// ---- session message tracker -----------------------------------------------

// sessionMsg is the server's copy of one message's state as last communicated
// to the IMAP client. The slice position+1 is the RFC 3501 sequence number.
type sessionMsg struct {
	uid    uint32
	modseq uint64
}

type slogLogger struct{}

func (l *slogLogger) Printf(format string, args ...interface{}) {
	slog.Error(fmt.Sprintf(format, args...))
}

// ensureFolderHandle resolves a wire-protocol mailbox name to its
// namespace handle, the namespace-relative folder name, and the
// opened *Folder. Used by ops that need to know which backend the
// folder lives on (APPEND, COPY, MOVE, METADATA). Re-uses the
// currently-SELECTed folder when name matches, to avoid re-OpenFolder
// round-trips inside short-lived ops.
// errFolderNotFound reports a mailbox that does not exist. Each caller answers
// with its own response code -- APPEND, COPY and MOVE owe the client TRYCREATE
// (RFC 9051), which NONEXISTENT would not tell it.
var errFolderNotFound = errors.New("imap: no such mailbox")

// errUIDValidityChanged ends a session whose selected mailbox took a new
// UIDVALIDITY under it; the BYE has already gone out.
var errUIDValidityChanged = errors.New("imap: mailbox UIDVALIDITY changed")

func (s *session) ensureFolderHandle(name string) (*nsHandle, string, *mailbox.Folder, error) {
	h, rel, err := s.dispatch(name)
	if err != nil {
		return nil, "", nil, err
	}
	if s.folder != nil && s.folder.Name == rel && s.folderNS == h {
		return h, rel, s.folder, nil
	}
	// Existence is checked before the index is opened, not after. OpenFolder
	// creates what it is asked for with a fresh UIDVALIDITY, so every caller
	// that checked afterwards had already made index state for a mailbox that
	// does not exist -- the same defect STATUS had, reached through APPEND,
	// COPY and MOVE (#1072).
	exists, err := h.box.FolderExists(rel)
	if err != nil {
		return nil, "", nil, err
	}
	if !exists {
		return nil, "", nil, errFolderNotFound
	}
	// The destination of a save: the write puts its own record in, so walking
	// the store buys nothing here (#1875, #1706).
	f, err := mailbox.Counting(h.mailbox()).Folder(rel, uint32(time.Now().Unix()))
	if err != nil {
		return nil, "", nil, err
	}
	return h, rel, f, nil
}

// tryCreate turns the sentinel into the answer APPEND, COPY and MOVE owe a
// client naming a mailbox that is not there, and a storage name refusal into
// CANNOT. Anything else the library reports as an internal server error.
func tryCreate(err error) error {
	switch {
	case errors.Is(err, errFolderNotFound), errors.Is(err, mailbox.ErrFolderGone):
		return &imaplib.Error{
			Type: imaplib.StatusResponseTypeNo,
			Code: imaplib.ResponseCodeTryCreate,
			Text: "No such mailbox",
		}
	default:
		return nameError(err)
	}
}

// refPatterns combines the LIST reference with each pattern, which is what the
// reference is for: "the reference argument and the mailbox name argument are
// concatenated" (RFC 9051 6.3.9). It selects what to match, not what to
// return.
func refPatterns(ref string, patterns []string) []string {
	if ref == "" {
		return patterns
	}
	out := make([]string, len(patterns))
	for i, p := range patterns {
		out[i] = ref + p
	}
	return out
}

// listMatch reports whether name matches any of the LIST patterns, with the
// wildcards RFC 9051 6.3.9 defines: "*" spans hierarchy levels, "%" stops at
// the separator.
//
// It used to accept only a bare "*" or "%" or an exact name, so every other
// pattern matched nothing at all: LIST "" "Shared/*" and LIST "" "W*" both
// answered empty, and "%" behaved like "*". A client that lists a subtree --
// which is the ordinary way to explore a namespace -- was told it is empty
// (#1099).
func listMatch(name string, patterns []string, sep byte) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		if matchPattern(name, p, sep) {
			return true
		}
	}
	return false
}

// matchPattern is the RFC 9051 6.3.9 wildcard match (mailbox.MatchPattern).
func matchPattern(name, pattern string, sep byte) bool {
	return mailbox.MatchPattern(name, pattern, sep)
}

func hasFlag(flags []string, f string) bool {
	for _, fl := range flags {
		if fl == f {
			return true
		}
	}
	return false
}

func toImapFlags(flags []string) []imaplib.Flag {
	out := make([]imaplib.Flag, len(flags))
	for i, f := range flags {
		out[i] = imaplib.Flag(f)
	}
	return out
}

// virtualSizeFromRaw returns the octet count the message occupies once every
// bare LF is normalised to CRLF - the RFC822.SIZE a client observes on the
// wire. It mirrors the counting the storage backends do at Save() time and is
// the fallback for legacy index records that never recorded a virtual size.
func virtualSizeFromRaw(raw []byte) uint32 {
	n := uint32(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\n' && (i == 0 || raw[i-1] != '\r') {
			n++
		}
	}
	return n
}

func numSetContains(numSet imaplib.NumSet, seqNum uint32, uid imaplib.UID) bool {
	switch ns := numSet.(type) {
	case imaplib.SeqSet:
		return ns.Contains(seqNum)
	case imaplib.UIDSet:
		return ns.Contains(uid)
	}
	return false
}

// resolveStar rewrites a bare "*" as the largest number in the mailbox
// (RFC 3501 §9). It is encoded {0,0} and Range.Contains requires a non-zero
// Start, so it matches nothing unresolved; "n:*" is {n,0} and already works.
func resolveStar(numSet imaplib.NumSet, msgs []*mailbox.MessageMeta, uidToSeq map[uint32]uint32) imaplib.NumSet {
	var maxUID, maxSeq uint32
	for _, m := range msgs {
		if m.UID > maxUID {
			maxUID = m.UID
		}
		if seq, ok := uidToSeq[m.UID]; ok && seq > maxSeq {
			maxSeq = seq
		}
	}
	switch ns := numSet.(type) {
	case imaplib.UIDSet:
		if maxUID == 0 {
			return ns
		}
		out := make(imaplib.UIDSet, len(ns))
		copy(out, ns)
		for i := range out {
			if out[i].Start == 0 && out[i].Stop == 0 {
				out[i] = imaplib.UIDRange{Start: imaplib.UID(maxUID), Stop: imaplib.UID(maxUID)}
			}
		}
		return out
	case imaplib.SeqSet:
		if maxSeq == 0 {
			return ns
		}
		out := make(imaplib.SeqSet, len(ns))
		copy(out, ns)
		for i := range out {
			if out[i].Start == 0 && out[i].Stop == 0 {
				out[i] = imaplib.SeqRange{Start: maxSeq, Stop: maxSeq}
			}
		}
		return out
	}
	return numSet
}

// storeDelta turns a +FLAGS / -FLAGS command into an index update that names
// only the flags it changes.
func storeDelta(store *imaplib.StoreFlags, mode mailbox.FlagsMode) mailbox.FlagsUpdate {
	upd := mailbox.FlagsUpdate{Mode: mode}
	for _, f := range store.Flags {
		if strings.HasPrefix(string(f), `\`) {
			upd.Flags = append(upd.Flags, string(f))
		} else {
			upd.Keywords = append(upd.Keywords, string(f))
		}
	}
	return upd
}

// readForWriteSet is readForWrite over a set of uids.
func readForWriteSet(box mailbox.Box, folderID uint64, set mailbox.SeqSet) ([]*mailbox.MessageMeta, error) {
	tx, err := box.Begin(folderID)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return tx.Messages(set)
}

// readForWrite reads under the folder's lock for a decision (#1249), not as a
// condition on the write: EXPUNGE, STORE and COPY each guard the write apart.
func readForWrite(box mailbox.Box, folderID uint64) ([]*mailbox.MessageMeta, error) {
	tx, err := box.Begin(folderID)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return tx.Messages(mailbox.SeqSet{})
}

// readMessages is the read for handlers whose answer goes to the client and
// decides nothing on disk. Callers whose answer drives a write or a delete --
// STORE, EXPUNGE, COPY, MOVE -- must keep using GetMessages, which is why this
// is a separate function rather than a swap inside one (#1249).
func readMessages(box mailbox.Box, folderID uint64) ([]*mailbox.MessageMeta, error) {
	return box.Messages(folderID, mailbox.SeqSet{})
}

func applyStoreFlags(current []string, store *imaplib.StoreFlags) []string {
	newFlags := make([]string, len(store.Flags))
	for i, f := range store.Flags {
		newFlags[i] = string(f)
	}
	switch store.Op {
	case imaplib.StoreFlagsSet:
		return newFlags
	case imaplib.StoreFlagsAdd:
		result := make([]string, len(current))
		copy(result, current)
		for _, f := range newFlags {
			if !hasFlag(result, f) {
				result = append(result, f)
			}
		}
		return result
	case imaplib.StoreFlagsDel:
		var result []string
		for _, cf := range current {
			if !hasFlag(newFlags, cf) {
				result = append(result, cf)
			}
		}
		return result
	}
	return current
}

// unlockUserKey opens the user's key with the login password from the
// preamble under user_key: password, held until Close, and drops the
// password (MAILCRYPT §14.4). A password that does not open the key leaves
// the session open: it writes, and reading an encrypted body answers locked.
func (s *session) unlockUserKey(password []byte) {
	if len(password) == 0 || s.ops == nil {
		return
	}
	release, err := s.ops.UnlockUserKey(s.mbox, password)
	clear(password)
	s.keyRelease = release
	switch {
	case errors.Is(err, keyfile.ErrWrongPassword):
		slog.Info("imap: the login password does not open the user's mail key; reading stays locked",
			"sid", s.sid, "user", s.username())
	case err != nil:
		slog.Warn("imap: the user's mail key was not opened", "sid", s.sid, "user", s.username(), "err", err)
	}
}

// errKeyLocked answers a read of a body sealed to the user's key when this
// session does not hold it: user_key: password and a login that brought no
// password, or one that does not open the key (MAILCRYPT §14.4).
// errNoShareCopy answers a read of another user's folder the session user
// has the right to but no copy of the key for (MAILCRYPT §14.7).
var errNoShareCopy = &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Code: imaplib.ResponseCodeNoPerm,
	Text: "no copy of this folder's key for you: ask the owner to share the folder again"}

var errKeyLocked = &imaplib.Error{Type: imaplib.StatusResponseTypeNo, Code: imaplib.ResponseCodeUnavailable,
	Text: "message key locked: log in with your password"}

// offers reports whether mech may be offered and run here: auth.mechanisms
// decides, as it does in the auth service and the login proxies (#2830).
func (s *session) offers(mech string) bool { return protocol.Allowed(s.srv.opts.Mechanisms, mech) }
