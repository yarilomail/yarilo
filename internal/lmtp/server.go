// Package lmtp implements an LMTP server (RFC 2033) for local mail delivery.
package lmtp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"time"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"

	goSmtp "github.com/emersion/go-smtp"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/quotawarn"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/storage/nsopen"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// Options configures the LMTP server.
type Options struct {
	Hostname string
	Config   config.LMTPProtocolConfig
	Mailbox  mailbox.MailboxBackend
	Index    mailbox.IndexBackend
	Resolver *mailbox.Resolver

	// TLSConfig enables STARTTLS on the LMTP listener.
	// For immediate TLS (ssl mode), wrap the listener before calling Serve().
	TLSConfig *tls.Config

	// BackendPort is the LMTP port on backend pods. Default: 24.
	BackendPort int

	// Threads records which conversation a delivered message belongs to.
	// Nil disables threading: the account keeps behaving as it does before
	// the migration step reaches it -- every message its own thread (#1425).
	Threads *threads.Recorder

	// Locker is the cross-process write coordinator. Non-nil emits a
	// `delivered` EVENT after each delivery so IMAP IDLE on other pods
	// wakes up; nil disables cross-pod notifications.
	Locker locks.Locker

	// FTSClient, when set with FTSAutoindex, queues an INDEX after each
	// accepted delivery. Best-effort: rescan heals lost hooks.
	FTSClient    ftsproto.Client
	FTSAutoindex bool
	FTSMaxRecent int

	// UserdbLookup fetches per-user storage config before accepting RCPT TO.
	// (nil, nil) = user not found → 550; (nil, err) = transient → 451.
	// Nil skips the check (unit tests / director-only nodes).
	UserdbLookup func(ctx context.Context, username string) (*mailbox.UserInfo, error)

	// ResolveUserdb turns a userdb record yarilo-auth returned with a
	// recipient's token into the recipient's storage config, as UserdbLookup
	// does with its own. Nil keeps the resolver's defaults and the home.
	ResolveUserdb func(username string, ui *protocol.UserInfo) *mailbox.UserInfo

	// QuotaEngine enables quota enforcement on delivery: over-quota messages
	// are rejected with 452 4.2.2. Usage is summed from the recipient's index.
	QuotaEngine bool

	// QuotaExceededMessage is the 452 text when a delivery is over quota.
	QuotaExceededMessage string
	// QuotaMailSize rejects a single message larger than this many bytes
	// (0 = unlimited), independent of the usage limit.
	QuotaMailSize int64
	// QuotaPolicy carries the site-wide quota tunables. On this inbound-delivery
	// path storage grace IS applied (LMTP/LDA overshoot).
	QuotaPolicy quota.Policy
	// QuotaWarner runs quota_warning actions. Nil = warnings only log.
	QuotaWarner *quotawarn.Runner
	// QuotaClone mirrors usage to external dicts after delivery. Nil = disabled.
	QuotaClone *quota.Clone
	// AutoexpungeBatch is how many messages a folder's expunge rule removes
	// in one commit, after a delivery.
	AutoexpungeBatch int
	// AutoexpungeStampSkew is how far ahead a rename time may lie and count.
	AutoexpungeStampSkew time.Duration

	// MetadataDict backs the mboxmetadata / servermetadata Sieve tests
	// (RFC 5490 §4); same dict IMAP uses for RFC 5464 METADATA. Nil
	// reports every annotation as absent.
	MetadataDict dict.Dict

	// AuthAddr is the yarilo-auth client-protocol address used to verify
	// session tokens forwarded by lmtp-login. Empty skips preamble
	// verification (unit tests, or lmtp-login not in the path).
	AuthAddr string
	// AuthTLS optionally wraps the auth-client dialer with mTLS.
	AuthTLS *tls.Config
	// AuthClient sets how the yarilo-auth client waits (auth_client settings).
	AuthClient  authclient.Options
	PreambleTLS *tls.Config // internal mTLS on the data path (#824)
	// PreambleReadTimeout bounds the read of the preamble (login.preamble_read_timeout).
	PreambleReadTimeout time.Duration

	// SieveEngine executes per-user Sieve scripts during local delivery.
	// Nil disables filtering; messages go to the default folder.
	SieveEngine *sieve.Engine

	// MailboxByDriver, when non-nil, returns a MailboxBackend for a driver
	// name, selecting per-user storage when the user's mail_location driver
	// differs from the global default.
	MailboxByDriver func(driver string) mailbox.MailboxBackend
	// NamespaceMailboxes are the per-prefix backends a session opens a
	// namespace on; delivery opens it on the same (#2605).
	NamespaceMailboxes map[string]mailbox.MailboxBackend

	// Namespaces routes a namespace-prefixed target folder (e.g. "Public/News")
	// to that namespace's storage. Empty = everything lands in the recipient's
	// personal store.
	Namespaces []config.NamespaceConfig

	// ACL enforcement for cross-namespace delivery: shared/public targets
	// require the 'p' (post) right; a denial falls back to INBOX (implicit
	// keep). The personal store is never ACL-checked. The ACL* fields mirror
	// the IMAP resolution so both paths agree.
	ACLEnabled           bool
	ACLGlobal            *acl.Global
	ACLGlobalsOnly       bool
	ACLDefaultsFromInbox bool
	ACLCacheTTL          time.Duration
}

// Server is an LMTP server backed by a MailboxBackend and IndexBackend.
type Server struct {
	srv  *goSmtp.Server
	opts Options
}

// New creates an LMTP server from Options.
func New(opts Options) *Server {
	// Memoise the per-driver backend once. LMTP selected it per recipient per
	// message, so every delivery built a fresh backend with its own write
	// semaphore and max_concurrent_writes never bounded the highest-volume write
	// path on the shared volume (#1149).
	opts.MailboxByDriver = mailbox.MemoizeByDriver(opts.MailboxByDriver)

	s := &Server{opts: opts}
	be := &backend{opts: opts, srv: s}

	srv := goSmtp.NewServer(be)
	srv.Domain = opts.Hostname
	srv.LMTP = true
	// ORCPT is taken without DSN, as from lmtp-login; DSN itself is not offered.
	srv.AcceptORCPT = true
	srv.TLSConfig = opts.TLSConfig
	srv.ReadTimeout = time.Duration(opts.Config.ReadTimeout) * time.Second
	srv.WriteTimeout = time.Duration(opts.Config.WriteTimeout) * time.Second
	// Advertised as SIZE and enforced while reading, so an oversized body is never held.
	srv.MaxMessageBytes = opts.QuotaMailSize
	srv.MaxRecipients = opts.Config.MaxRecipients
	if opts.AuthAddr != "" {
		// Each recipient from lmtp-login carries its own token (#2724).
		srv.PrivateRcptParams = []string{loginproto.RcptTokenParam}
	}

	s.srv = srv
	return s
}

// Serve starts accepting LMTP connections on ln. When AuthAddr is set, the
// listener is wrapped with a PreambleListener that verifies the session token
// forwarded by lmtp-login before passing the connection to the LMTP backend.
func (s *Server) Serve(ln net.Listener) error {
	slog.Info("lmtp: listening", "addr", ln.Addr().String(),
		"preamble", s.opts.AuthAddr != "",
	)
	if s.opts.AuthAddr != "" {
		ln = &loginproto.PreambleListener{
			Listener:        ln,
			AuthAddr:        s.opts.AuthAddr,
			AuthTLS:         s.opts.AuthTLS,
			AuthClient:      s.opts.AuthClient,
			ExpectedService: "lmtp",
			TLSConfig:       s.opts.PreambleTLS,
			ReadTimeout:     s.opts.PreambleReadTimeout,
			RecipientTokens: true,
		}
	}
	wa, unknown := parseWorkarounds(s.opts.Config.ClientWorkarounds)
	if len(unknown) > 0 {
		slog.Warn("lmtp: unknown client workarounds ignored",
			"values", unknown, "known", knownWorkarounds())
	}
	if wa != 0 {
		ln = &lmtpWorkaroundListener{Listener: ln, workarounds: wa}
	}
	return s.srv.Serve(ln)
}

// ---- backend ----------------------------------------------------------------

type backend struct {
	opts Options
	srv  *Server
}

func (b *backend) NewSession(c *goSmtp.Conn) (goSmtp.Session, error) {
	peerIP := ""
	var mtaConn net.Conn
	if c != nil {
		mtaConn = c.Conn()
		if mtaConn != nil {
			if host, _, err := net.SplitHostPort(mtaConn.RemoteAddr().String()); err == nil {
				peerIP = host
			} else {
				peerIP = mtaConn.RemoteAddr().String()
			}
		}
	}
	s := &session{opts: b.opts, srv: b.srv, peerIP: peerIP, mtaConn: mtaConn, connID: nextConnID(), lockID: locks.NewID()}
	if pre := loginproto.UnwrapPreambleConn(mtaConn); pre != nil && pre.RecipientTokens() {
		s.tokens = newRcptTokens(pre)
	}
	return s, nil
}

// connIDSeq is a per-process monotonic counter identifying one LMTP
// connection (one upstream MTA session, potentially many MAIL/RCPT/DATA
// cycles) - distinct from deliverOne's per-delivery call_id, so a
// connection's full command sequence greps as one thread.
var connIDSeq atomic.Uint64

func nextConnID() uint64 { return connIDSeq.Add(1) }

// ---- session ----------------------------------------------------------------

type session struct {
	opts    Options
	srv     *Server  // back-reference
	peerIP  string   // upstream MTA IP, captured at NewSession
	mtaConn net.Conn // raw TCP conn from the upstream MTA
	from    string
	rcpts   []string // local recipients

	// rcptUserInfo caches per-recipient UserInfo fetched at RCPT TO time
	// so LMTPData can use correct Home and QuotaRules without re-querying.
	rcptUserInfo map[string]*mailbox.UserInfo

	// orcpt is each recipient's ORCPT, when the relay gave one (RFC 3461).
	orcpt map[string]string

	// connID identifies this LMTP connection (see nextConnID).
	connID uint64

	// tokens is set on a connection from lmtp-login: each recipient is
	// admitted by its own session token (#2724). Nil without a preamble.
	tokens *rcptTokens

	// lockID names this connection in every lock owner it takes -- per
	// connection, not per delivery: one id covers every message on the link.
	lockID string
}

// mailopsConfig is this server's wiring of the mutation layer.
func (s *session) mailopsConfig() mailops.Config {
	o := s.opts
	return mailops.Config{
		Protocol:     "lmtp",
		Locker:       o.Locker,
		FTS:          o.FTSClient,
		FTSAutoindex: o.FTSAutoindex,
		FTSMaxRecent: o.FTSMaxRecent,
		Quota: mailops.QuotaConfig{
			Engine:   o.QuotaEngine,
			Policy:   o.QuotaPolicy,
			MailSize: o.QuotaMailSize,
			Warner:   o.QuotaWarner,
			Clone:    o.QuotaClone,
		},
		Threads:     o.Threads,
		ThreadTimer: func(d time.Duration) { metricThreadRecordSeconds.Observe(d.Seconds()) },
	}
}

// quotaRefusal is the answer to a delivery the quota refused; the size
// refusal is permanent and keeps its own text.
func (s *session) quotaRefusal(refused *mailops.RefusedError) *goSmtp.SMTPError {
	switch refused.Reason {
	case mailops.RefusedMailSize:
		return &goSmtp.SMTPError{Code: 552, EnhancedCode: goSmtp.EnhancedCode{5, 2, 3}, Message: refused.Error()}
	case mailops.RefusedMessageCount:
		return s.quotaFullErrorText(refused.Error())
	}
	return s.quotaFullError()
}

// quotaExceededMessage is the 452 text for an over-quota delivery.
func (s *session) quotaExceededMessage() string {
	if m := s.opts.QuotaExceededMessage; m != "" {
		return m
	}
	return "Mailbox full"
}

// quotaFullError is permanent unless quota_full_tempfail asks the MTA to retry.
func (s *session) quotaFullError() *goSmtp.SMTPError {
	return s.quotaFullErrorText(s.quotaExceededMessage())
}

func (s *session) quotaFullErrorText(text string) *goSmtp.SMTPError {
	if s.opts.Config.QuotaFullTempfail {
		return &goSmtp.SMTPError{Code: 452, EnhancedCode: goSmtp.EnhancedCode{4, 2, 2}, Message: text}
	}
	return &goSmtp.SMTPError{Code: 552, EnhancedCode: goSmtp.EnhancedCode{5, 2, 2}, Message: text}
}

func (s *session) Mail(from string, _ *goSmtp.MailOptions) error {
	slog.Debug("lmtp: command", "conn_id", s.connID, "cmd", "MAIL", "from", from)
	s.from = from
	return nil
}

func (s *session) Rcpt(to string, opts *goSmtp.RcptOptions) error {
	slog.Debug("lmtp: command", "conn_id", s.connID, "cmd", "RCPT", "to", to)
	token := ""
	if opts != nil {
		token = opts.Private[loginproto.RcptTokenParam]
	}
	if err := s.rcptLocal(to, token); err != nil {
		return err
	}
	if opts != nil && opts.OriginalRecipient != "" {
		if s.orcpt == nil {
			s.orcpt = map[string]string{}
		}
		s.orcpt[to] = opts.OriginalRecipient
	}
	return nil
}

func (s *session) rcptLocal(to, token string) (err error) {
	user, _, err := resolveMailbox(to)
	if err != nil {
		return &goSmtp.SMTPError{Code: 501, EnhancedCode: goSmtp.EnhancedCode{5, 1, 3}, Message: "Bad recipient address"}
	}
	resolver := s.opts.Resolver
	if resolver == nil {
		resolver = &mailbox.Resolver{}
	}

	// Userdb lookup: verify recipient exists and get per-user storage config.
	// Done before opening the mailbox so Home and QuotaRules are correct.
	var userInfo *mailbox.UserInfo
	phase := time.Now()
	switch {
	case s.tokens != nil:
		// The recipient's own token admits it, its warden session owns the
		// recipient's locks, and the userdb record comes back in the same
		// exchange with yarilo-auth (#2724). One that fails later is retired
		// at once.
		ui, sessionID, admitted, rerr := s.rcptByToken(to, user, token, resolver)
		observeRcptPhase(rcptPhaseToken, phase)
		if admitted {
			defer func() {
				if err != nil {
					s.tokens.retire(to)
				}
			}()
		}
		if rerr != nil {
			return rerr
		}
		ui.SessionID = sessionID
		userInfo = ui
	case s.opts.UserdbLookup != nil:
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.opts.Config.UserdbLookupTimeout)*time.Second)
		ui, cherr := s.opts.UserdbLookup(ctx, user)
		cancel()
		observeRcptPhase(rcptPhaseUserdb, phase)
		if cherr != nil {
			slog.Error("lmtp: userdb lookup failed", "user", user, "err", cherr)
			return errUserLookupTemp
		}
		if ui == nil {
			return errNoSuchUser
		}
		userInfo = ui
	default:
		ui, err := resolver.UserInfo(user, "")
		if err != nil {
			return errNoSuchUser
		}
		userInfo = ui
	}
	s.stampLockID(userInfo)
	if s.rcptUserInfo == nil {
		s.rcptUserInfo = make(map[string]*mailbox.UserInfo)
	}
	s.rcptUserInfo[to] = userInfo

	phase = time.Now()
	box := s.opts.Mailbox.OpenUser(userInfo)
	defer box.Close() //nolint:errcheck

	// Quota is enforced at delivery time from the index (see LMTPData), the
	// authoritative source - no RCPT-time dict pre-check.

	exists, err := box.FolderExists("INBOX")
	if err != nil {
		slog.Error("lmtp: mailbox check failed", "user", user, "err", err)
		return &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 3, 0}, Message: "Temporary user lookup error"}
	}
	if !exists {
		if err := box.Init(); err != nil {
			slog.Error("lmtp: auto-provision failed", "user", user, "err", err)
			return &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 3, 0}, Message: "Mailbox provisioning failed"}
		}
		slog.Info("lmtp: provisioned mailbox", "user", user)
	}
	observeRcptPhase(rcptPhaseMailbox, phase)

	// Per-(IP, mailbox) rate limit (cluster-wide via
	// pkg/locks COUNTER-INC). Counter unavailable is non-fatal -
	// log + accept so a locks outage cannot block delivery.
	if rl := s.opts.Config.RateLimit; rl.Enabled && s.opts.Locker != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.opts.Config.RateCounterTimeout)*time.Second)
		phase = time.Now()
		err := checkRecipientRate(ctx, s.opts.Locker, s.peerIP, to,
			rl.PerRecipientBurst, rl.PerRecipientWindowSeconds)
		observeRcptPhase(rcptPhaseRate, phase)
		cancel()
		if errors.Is(err, ErrRateLimited) {
			slog.Warn("lmtp: recipient rate limit exceeded", "ip", s.peerIP, "rcpt", to,
				"burst", rl.PerRecipientBurst, "window_seconds", rl.PerRecipientWindowSeconds)
			// Not 421: that code says the server is closing the channel.
			return &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 7, 0}, Message: "Rate limit exceeded for recipient"}
		}
		if err != nil {
			slog.Warn("lmtp: rate-limit counter unavailable, accepting", "ip", s.peerIP, "rcpt", to, "err", err)
		}
	}

	s.rcpts = append(s.rcpts, to)
	return nil
}

// Data is never called in LMTP mode - LMTPData handles DATA instead.
func (s *session) Data(_ io.Reader) error { return nil }

// prependHeaders prepends Received and Delivered-To headers to data.
// rcpt is the original RCPT TO address; finalRcpt is after detail stripping.
func (s *session) prependHeaders(data []byte, rcpt, finalRcpt string) []byte {
	var hdrs []byte
	switch s.opts.Config.HdrDeliveryAddress {
	case "final":
		hdrs = append(hdrs, ("Delivered-To: " + finalRcpt + "\r\n")...)
	case "original":
		hdrs = append(hdrs, ("Delivered-To: " + rcpt + "\r\n")...)
	}
	if s.opts.Config.AddReceivedHeader {
		hdrs = append(hdrs, buildReceivedHeader(s.from, s.opts.Hostname)...)
	}
	// Before Sieve, before storage, before the thread sidecar: everything
	// downstream reads the bytes this returns, so a header added here is the
	// one they all see. Adding it later would give the stored message an
	// identity the conversation and the Sieve script never had.
	if s.opts.Config.AddMessageID && !hasMessageID(data) {
		hdrs = append(hdrs, buildMessageID(s.opts.Hostname)...)
	}
	if len(hdrs) == 0 {
		return data
	}
	return append(hdrs, data...)
}

// matchNamespace returns the configured namespace whose (non-empty) prefix is
// the longest prefix of folder, or nil when the folder belongs to the personal
// store. Longest-prefix match so nested namespaces resolve to the most specific.
func (s *session) matchNamespace(folder string) *config.NamespaceConfig {
	var best *config.NamespaceConfig
	for i := range s.opts.Namespaces {
		n := &s.opts.Namespaces[i]
		if n.Prefix == "" || n.Location == "" {
			continue
		}
		if strings.HasPrefix(folder, n.Prefix) {
			if best == nil || len(n.Prefix) > len(best.Prefix) {
				best = n
			}
		}
	}
	return best
}

// folderByMailboxID resolves a MAILBOXID (RFC 8474 objectid) to the name of the
// personal-namespace folder carrying it, backing fileinto :mailboxid and
// mailboxidexists (RFC 9042). It walks the user's selectable folders and matches
// the requested id against each folder's stable GUID. Returns ("", false) when
// no folder matches or the folder tree cannot be read.
func (s *session) folderByMailboxID(rcptBox mailbox.UserMailbox, rcptMbox mailbox.Box, id string) (string, bool) {
	if id == "" {
		return "", false
	}
	entries, err := rcptBox.ListFolders()
	if err != nil {
		slog.Warn("lmtp: mailboxid lookup: list folders failed", "err", err)
		return "", false
	}
	for _, e := range entries {
		if !e.Selectable {
			continue
		}
		f, err := rcptMbox.Folder(e.Name, 0)
		if err != nil {
			continue
		}
		if mailbox.FormatObjectID(f.GUID) == id {
			return e.Name, true
		}
	}
	return "", false
}

// mailboxMetadata reads a mailbox-scoped IMAP METADATA annotation (RFC 5464) on
// mbox for the recipient, backing the mboxmetadata Sieve tests (RFC 5490 §4). It
// reads the same personal-namespace dict keys the IMAP server writes. Returns
// ("", false, nil) when the dict is unconfigured, the entry name is malformed,
// the folder is unknown, or the annotation is absent.
func (s *session) mailboxMetadata(ctx context.Context, userInfo *mailbox.UserInfo, box mailbox.Box, mbox, annotation string) (string, bool, error) {
	if s.opts.MetadataDict == nil {
		return "", false, nil
	}
	scope, attrName, err := mailbox.ParseAttrEntry(annotation)
	if err != nil {
		return "", false, nil
	}
	f, err := box.Folder(mbox, 0)
	if err != nil {
		return "", false, nil
	}
	return s.lookupMetadata(ctx, userInfo, mailbox.AttrKey(scope, f.GUID, attrName))
}

// serverMetadata reads a server-scoped IMAP METADATA annotation, backing the
// servermetadata Sieve tests. Server-scope entries live under INBOX's GUID with
// the vendor prefix, matching the IMAP server's key derivation.
func (s *session) serverMetadata(ctx context.Context, userInfo *mailbox.UserInfo, box mailbox.Box, annotation string) (string, bool, error) {
	if s.opts.MetadataDict == nil {
		return "", false, nil
	}
	scope, attrName, err := mailbox.ParseAttrEntry(annotation)
	if err != nil {
		return "", false, nil
	}
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		return "", false, nil
	}
	return s.lookupMetadata(ctx, userInfo, mailbox.ServerAttrKey(scope, f.GUID, attrName))
}

func (s *session) lookupMetadata(ctx context.Context, userInfo *mailbox.UserInfo, key string) (string, bool, error) {
	ops := &dict.OpSettings{Username: userInfo.Username, HomeDir: userInfo.Home}
	vals, found, err := s.opts.MetadataDict.Lookup(ctx, ops, key)
	if err != nil {
		return "", false, fmt.Errorf("lmtp/metadata lookup: %w", err)
	}
	if !found || len(vals) == 0 {
		return "", false, nil
	}
	return string(vals[0]), true, nil
}

// deliveryTarget routes a folder through the recipient's namespaces: a denied
// post right falls back to INBOX, and the personal store is never ACL-checked.
func (s *session) deliveryTarget(userInfo *mailbox.UserInfo, rcptBox mailbox.UserMailbox, rcptMbox mailbox.Box, folder string, enforcePost bool) (mailbox.UserMailbox, mailbox.Box, string, func()) {
	noop := func() {}
	// One owner of NFC, here at the resolver, so a Sieve fileinto naming a
	// folder in a decomposed form addresses the same directory the mail tree
	// holds (#1113).
	folder = mailbox.NormalizeName(folder, userInfo != nil && userInfo.SkipNFCNormalize)
	ns := s.matchNamespace(folder)
	if ns == nil {
		return rcptBox, rcptMbox, folder, noop
	}
	// Expanded against the recipient, as a session does (#2605).
	nsd := deliveryNamespace(ns)
	_, ok, err := mailbox.ParseLocation(ns.Location, userInfo)
	if err != nil || !ok {
		slog.Warn("lmtp: namespace location parse failed, using personal store",
			"prefix", ns.Prefix, "location", ns.Location, "err", err)
		return rcptBox, rcptMbox, folder, noop
	}
	rel := strings.TrimPrefix(folder, ns.Prefix)
	if rel == "" {
		rel = "INBOX" // delivery to a bare namespace prefix → its INBOX
	}
	ui, _, err := nsopen.Fixed(nsd, userInfo, userInfo, nsopen.Kind(nsd))
	if err != nil {
		slog.Warn("lmtp: namespace not usable, delivering to INBOX",
			"prefix", ns.Prefix, "location", ns.Location, "err", err)
		return rcptBox, rcptMbox, "INBOX", noop
	}
	if enforcePost && !s.postAllowed(ui, ns, rel) {
		slog.Warn("lmtp: post right denied, falling back to INBOX",
			"rcpt", userInfo.Username, "prefix", ns.Prefix, "folder", rel)
		return rcptBox, rcptMbox, "INBOX", noop
	}
	mb := nsopen.Backends{
		Mailbox: s.opts.Mailbox, ByDriver: s.opts.MailboxByDriver, Overrides: s.opts.NamespaceMailboxes,
	}.For(ns.Prefix, ui)
	o, err := nsopen.Open(mb, s.opts.Index, ui, nsopen.Init, false,
		mailboxbase.SaveOnly(), mailboxbase.WithAuto(s.boxAuto(userInfo, s.namespaceIndex(ns), ui)))
	if err != nil {
		slog.Warn("lmtp: namespace store init failed, using personal store",
			"prefix", ns.Prefix, "err", err)
		return rcptBox, rcptMbox, folder, noop
	}
	return o.Store, o.Box, rel, func() {
		o.Store.Close() //nolint:errcheck
		o.Index.Close() //nolint:errcheck
	}
}

// deliveryNamespace is ns as the opener reads it.
func deliveryNamespace(ns *config.NamespaceConfig) nsopen.Namespace {
	return nsopen.Namespace{Type: ns.Type, Prefix: ns.Prefix, Separator: ns.Separator, Location: ns.Location}
}

// postAllowed reports whether the recipient holds the 'p' (post) right on the
// target folder of a shared / public namespace. It mirrors the IMAP ACL
// resolution (global rules, globals-only, defaults-from-inbox) so both paths
// agree. ACL read errors fail closed (no post) → the caller falls back to the
// recipient's INBOX rather than silently delivering past an unreadable ACL.
func (s *session) postAllowed(ui *mailbox.UserInfo, ns *config.NamespaceConfig, rel string) bool {
	if !s.opts.ACLEnabled {
		return true
	}
	// acl_defaults_from_inbox applies to private / shared namespaces only.
	defaultsFromInbox := s.opts.ACLDefaultsFromInbox && ns.Type != "public"
	lockOwner := locks.Owner(ui.Username, s.stampLockID(ui).LockID())
	store := nsopen.ACL(ui.Home, ui, ui.Username, lockOwner, acl.Policy{
		DefaultsFromInbox: defaultsFromInbox,
		GlobalsOnly:       s.opts.ACLGlobalsOnly,
		Global:            s.opts.ACLGlobal,
		CacheTTL:          s.opts.ACLCacheTTL,
	}, s.opts.Locker)
	var sep byte = '/'
	if ns.Separator != "" {
		sep = ns.Separator[0]
	}
	aclUser, aclGroups := ui.ACLIdentity()
	rights, err := store.EffectiveFor(rel, aclUser, aclGroups, false, sep)
	if err != nil {
		slog.Warn("lmtp: post-right ACL read failed, denying", "folder", rel, "err", err)
		return false
	}
	return rights.Has(mailbox.RightPost)
}

// LMTPData delivers the message and reports per-recipient status via status.SetStatus.
// resolveRcptUserInfo returns the UserInfo for a recipient at delivery time.
// The RCPT-time lookup normally caches it (with UserInfo.Driver stamped via the
// userdb); on a cache miss it re-runs the userdb lookup so Driver is still set,
// because the personal-backend selection hangs entirely on that field - a dbox
// recipient must not fall through to the global (maildir) store. Only when there
// is no userdb to consult does it fall back to the bare resolver (no per-user
// driver, so the global backend is correct).
// stampLockID gives a recipient's UserInfo this connection's id (#1670).
func (s *session) stampLockID(ui *mailbox.UserInfo) *mailbox.UserInfo {
	if ui != nil && ui.SessionID == "" {
		ui.SessionID = s.lockID
	}
	return ui
}

func (s *session) resolveRcptUserInfo(rcpt, username string) *mailbox.UserInfo {
	if ui := s.rcptUserInfo[rcpt]; ui != nil {
		return s.stampLockID(ui)
	}
	if s.opts.UserdbLookup != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.opts.Config.UserdbLookupTimeout)*time.Second)
		ui, err := s.opts.UserdbLookup(ctx, username)
		cancel()
		if err == nil && ui != nil {
			return s.stampLockID(ui)
		}
	}
	resolver := s.opts.Resolver
	if resolver == nil {
		resolver = &mailbox.Resolver{}
	}
	ui, err := resolver.UserInfo(username, "")
	if err != nil {
		return nil
	}
	return s.stampLockID(ui)
}

func (s *session) LMTPData(r io.Reader, status goSmtp.StatusCollector) error {
	slog.Debug("lmtp: command", "conn_id", s.connID, "cmd", "DATA", "from", s.from, "rcpts", len(s.rcpts))
	if s.tokens != nil {
		// Every recipient here is answered by the time this returns.
		defer s.tokens.retireAll()
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	s.deliverAll(s.rcpts, func(rcpt string) { s.deliverRcpt(rcpt, data, status) })
	return nil
}

// deliverRcpt delivers data to one recipient and reports its status.
func (s *session) deliverRcpt(rcpt string, data []byte, status goSmtp.StatusCollector) {
	// Every exit below reports a status for this recipient, and every one
	// of them is timed: see setStatus.
	deliveryStart := time.Now()
	deliverRcpt := rcpt
	if !s.opts.Config.SaveToDetailMailbox {
		deliverRcpt = stripDetail(rcpt)
	}

	msg := s.prependHeaders(data, rcpt, deliverRcpt)

	username, folder, _ := resolveMailbox(deliverRcpt)
	userInfo := s.resolveRcptUserInfo(rcpt, username)
	if userInfo == nil {
		setStatus(status, rcpt, deliveryStart, &goSmtp.SMTPError{Code: 550, EnhancedCode: goSmtp.EnhancedCode{5, 1, 1}, Message: "No such user here"})
		return
	}
	// The recipient's expunge rules run once it is answered, whatever the
	// delivery's outcome, as the reference runs them.
	defer s.autoexpunge(userInfo)

	mboxBackend := mailbox.SelectPersonalBackend(s.opts.Mailbox, s.opts.MailboxByDriver, userInfo.Driver)
	rcptBox := mboxBackend.OpenUser(userInfo)
	rcptIdx := s.opts.Index.OpenUser(userInfo)
	rcptMbox := mailboxbase.Open(rcptBox, rcptIdx, mailboxbase.SaveOnly(), mailboxbase.WithAuto(s.personalAuto(userInfo)))
	rcptBox.Init() //nolint:errcheck // idempotent; provisioned in rcptLocal

	// The quota is checked at the saves, with the usage counted once. The
	// script's messages go out only once the delivery is accepted, so a
	// refused or failed delivery sends nothing.
	ops := mailops.NewDelivery(s.mailopsConfig(), rcptMbox, userInfo)

	deliveries := []sieve.Delivery{{Folder: folder}}
	deliverMsg := msg
	scripted := false // the deliveries come from a script, not the default
	var (
		fopts    sieve.FilterOptions
		result   *sieve.FilterResult
		sieveCtx context.Context
	)
	if s.opts.SieveEngine != nil {
		fopts = sieve.FilterOptions{
			Username: username,
			HomeDir:  userInfo.Home,
			EnvFrom:  s.from,
			EnvTo:    rcpt,
			OrigRcpt: s.orcpt[rcpt],
			// The addresses the user may send as, for :from; never the
			// envelope, which the sending side sets.
			IdentityAliases: userInfo.IdentityAliases,
			MsgRaw:          msg,
			FolderExists: func(_ context.Context, f string) (bool, error) {
				box, _, rel, closeTarget := s.deliveryTarget(userInfo, rcptBox, rcptMbox, f, false)
				defer closeTarget()
				return box.FolderExists(rel)
			},
			MailboxByID: func(_ context.Context, id string) (string, bool) {
				return s.folderByMailboxID(rcptBox, rcptMbox, id)
			},
			MailboxMetadata: func(ctx context.Context, mbox, annotation string) (string, bool, error) {
				return s.mailboxMetadata(ctx, userInfo, rcptMbox, mbox, annotation)
			},
			ServerMetadata: func(ctx context.Context, annotation string) (string, bool, error) {
				return s.serverMetadata(ctx, userInfo, rcptMbox, annotation)
			},
		}
		// Sieve takes this user's script and duplicate locks; they announce the
		// delivery, not the process (#1672).
		sieveCtx = locks.WithID(context.Background(), userInfo.LockID())
		var ferr error
		result, ferr = s.opts.SieveEngine.Filter(sieveCtx, fopts)
		if ferr != nil {
			result = nil
			slog.Error("lmtp: sieve filter error, using implicit keep", "rcpt", rcpt, "err", ferr)
		} else if result == nil {
			if ierr := s.opts.SieveEngine.InitUser(sieveCtx, username, userInfo.Home); ierr != nil {
				slog.Warn("lmtp: sieve init user", "user", username, "err", ierr)
			}
		} else if result.Reject != nil {
			rcptBox.Close() //nolint:errcheck
			rcptIdx.Close() //nolint:errcheck
			code, enh := sieveRejectCode(result.Reject)
			slog.Info("lmtp: sieve rejected", "rcpt", rcpt, "reason", result.Reject.Reason)
			setStatus(status, rcpt, deliveryStart, &goSmtp.SMTPError{Code: code, EnhancedCode: enh, Message: result.Reject.Reason})
			return
		} else {
			deliveries = result.Deliveries
			scripted = true
		}
		if result != nil && result.Message != nil {
			deliverMsg = result.Message
		}
	}

	targets := s.resolveTargets(ops, userInfo, rcptBox, rcptMbox, rcpt, folder, deliveries)
	deliverErr := s.saveAll(ops, rcptMbox, targets, deliverMsg, username)
	if deliverErr != nil && scripted && len(deliveries) > 0 {
		// Nothing the script saved stays; the message goes where it would have
		// gone with no script, checked against that folder's quota.
		slog.Warn("lmtp: a save of the sieve script failed, delivering to the default mailbox",
			"rcpt", rcpt, "err", deliverErr)
		keep := []target{{d: sieve.Delivery{Folder: folder, Flags: keepFlags(deliveries, folder)},
			mbox: rcptMbox, rel: s.defaultMailbox(rcptMbox, folder, ""), close: func() {}}}
		deliverErr = s.saveAll(ops, rcptMbox, keep, deliverMsg, username)
	}
	if deliverErr == nil && result != nil {
		deliverErr = s.dispatchSieve(sieveCtx, ops, rcptMbox, fopts, result, rcpt, folder, deliverMsg, username, len(deliveries) == 0)
	}
	var refused *mailops.RefusedError
	if errors.As(deliverErr, &refused) {
		rcptBox.Close() //nolint:errcheck
		rcptIdx.Close() //nolint:errcheck
		slog.Warn("lmtp: delivery rejected by quota", "rcpt", rcpt, "user", username, "err", refused.Error())
		setStatus(status, rcpt, deliveryStart, s.quotaRefusal(refused))
		return
	}
	rcptBox.Close() //nolint:errcheck
	rcptIdx.Close() //nolint:errcheck
	switch {
	case errors.Is(deliverErr, mailcrypt.ErrNoUserKey):
		// user_key: password and no login yet: nothing to seal to, and the
		// message is never written in clear (MAILCRYPT §14.4).
		slog.Info("lmtp: delivery deferred: user has no mail key yet: first login creates it", "rcpt", rcpt)
		deliverErr = deliveryError(deliverErr, s.opts.Config.VerboseReplies)
	case deliverErr != nil:
		slog.Error("lmtp: delivery failed", "rcpt", rcpt, "err", deliverErr)
		deliverErr = deliveryError(deliverErr, s.opts.Config.VerboseReplies)
	}
	setStatus(status, rcpt, deliveryStart, deliverErr)
}

func sieveRejectCode(r *sieve.RejectErr) (int, goSmtp.EnhancedCode) {
	return 550, goSmtp.EnhancedCode{5, 7, 1}
}

func (s *session) Reset() {
	slog.Debug("lmtp: command", "conn_id", s.connID, "cmd", "RSET")
	s.from = ""
	s.rcpts = nil
	s.rcptUserInfo = nil
	s.orcpt = nil
	if s.tokens != nil {
		s.tokens.retireAll()
	}
}

// sessionEnded is a test seam: it runs when the session is torn down.
var sessionEnded = func() {}

func (s *session) Logout() error {
	defer sessionEnded()
	slog.Debug("lmtp: command", "conn_id", s.connID, "cmd", "QUIT")
	if s.tokens != nil {
		s.tokens.close()
	}
	return nil
}

// errNoMailKey defers a delivery to a user with no mail key under user_key:
// password: the first login makes it, and the sender retries.
var errNoMailKey = &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 2, 0},
	Message: "Mailbox not ready: the user has no mail key until the first login"}

// deliveryError answers a failed delivery. A full volume holds the message at
// the sender rather than bouncing it: the class is temporary (#1831).
func deliveryError(err error, verbose bool) error {
	if errors.Is(err, mailbox.ErrNoSpace) {
		return &goSmtp.SMTPError{Code: 452, EnhancedCode: goSmtp.EnhancedCode{4, 3, 1}, Message: "Mail system full"}
	}
	if errors.Is(err, mailcrypt.ErrNoUserKey) {
		return errNoMailKey
	}
	if verbose {
		return &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 2, 0}, Message: err.Error()}
	}
	return &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 2, 0}, Message: "Local delivery failed"}
}
