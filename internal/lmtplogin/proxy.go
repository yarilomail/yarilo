// Package lmtplogin implements the yarilo-lmtp-login service.
//
// It accepts LMTP connections from MTAs (e.g. Postfix), performs
// per-recipient warden CONNECT and yarilo-auth SESSION token issuance, then
// at DATA time fans out one backend connection per recipient - each
// preceded by a YARILO preamble carrying the recipient's session token.
package lmtplogin

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	goSmtp "github.com/emersion/go-smtp"
	proxyproto "github.com/pires/go-proxyproto"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/cluster/proto"
	"github.com/yarilomail/yarilo/v2/internal/lmtpreply"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/warden"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
)

// Options configures the lmtp-login proxy.
type Options struct {
	// Hostname is the LHLO name presented to both the MTA (on greeting) and
	// the backend (on the forwarded LHLO).
	Hostname string

	// BackendAddr is the TCP address of the LMTP backend used in standalone
	// mode. Ignored when DirectorAddr is set.
	BackendAddr string
	// ProxyTimeout caps each backend dial and transaction; a userdb proxy_timeout
	// overrides it per recipient. Default: 125s.
	ProxyTimeout time.Duration
	// BackendTLS optionally wraps the backend fan-out dial with internal mTLS.
	// nil = plain TCP.
	BackendTLS *tls.Config

	// DirectorAddr is the yarilo-director address for per-recipient LOOKUP.
	// When set, each RCPT TO triggers a LOOKUP to resolve the backend pod
	// address; BackendAddr is ignored.
	DirectorAddr string
	// DirectorTLS is the mTLS config for connecting to yarilo-director.
	DirectorTLS *tls.Config
	// DirectorTag restricts LOOKUP to backends with this tag. "" = the untagged
	// pool, not "any tag" - there is no full-ring mode.
	DirectorTag string
	// BackendPort overrides the port in the LOOKUP result. 0 = use as-is.
	BackendPort int
	// LocalIP is sent in the ME handshake with yarilo-director.
	LocalIP string

	// AuthMasterAddr is the yarilo-auth master-protocol address used to issue
	// SESSION tokens. Required for token issuance.
	AuthMasterAddr string
	// AuthMasterPool, when set, serves the master calls below from shared
	// connections instead of one per LMTP session (#1423). Nil keeps the
	// per-session dial, which is what a standalone or test wiring gets.
	AuthMasterPool *authclient.Pool
	// AuthMasterTLS optionally wraps the auth master dialer with mTLS.
	AuthMasterTLS *tls.Config

	// WardenAddr is the yarilo-warden address for per-recipient CONNECT /
	// DISCONNECT and the optional cluster-wide concurrency gate. Empty
	// disables warden integration; deliveries proceed without concurrency
	// tracking (acceptable for single-pod dev / unit tests).
	WardenAddr string
	// WardenTLS optionally wraps the warden dialer with mTLS.
	WardenTLS *tls.Config

	// ConcurrencyLimit is the maximum number of concurrent in-flight
	// deliveries to the same recipient across the cluster. -1 means
	// unlimited (CONNECT still fires, but no LOOKUP gate). Default: 10.
	ConcurrencyLimit int

	// ReadTimeout / WriteTimeout for the MTA-facing side.
	ReadTimeout  time.Duration
	WriteTimeout time.Duration

	// HAProxy enables PROXY protocol v1/v2 header reading from trusted
	// upstreams so a relay can forward the original SMTP client's IP.
	HAProxy        bool
	HAProxyTimeout time.Duration
	HAProxyNets    []*net.IPNet

	// XClient enables the inbound XCLIENT command so a trusted relay forwards the
	// original client's IP. Honoured only when the socket peer is inside
	// XClientNets (general.xclient.trusted_nets).
	XClient     bool
	XClientNets []*net.IPNet
	// MaxMessageBytes is quota_mail_size: advertised as SIZE and enforced
	// while reading, so an oversized body is refused before it is held.
	MaxMessageBytes int64
	// MaxRecipients is lmtp_max_recipients: advertised as LIMITS RCPTMAX and
	// enforced at RCPT. 0 = unlimited.
	MaxRecipients int
}

// ErrTooManyConcurrent is returned when the cluster-wide delivery count for a
// recipient is already at ConcurrencyLimit.
var ErrTooManyConcurrent = errors.New("lmtplogin: too many concurrent deliveries for user")

// DefaultProxyTimeout applies when Options.ProxyTimeout is zero.
const DefaultProxyTimeout = 125 * time.Second

// Server is an LMTP login proxy.
type Server struct {
	srv  *goSmtp.Server
	opts Options
}

// New builds a Server from opts.
func New(opts Options) *Server {
	s := &Server{opts: opts}
	be := &backend{opts: opts}

	srv := goSmtp.NewServer(be)
	srv.Domain = opts.Hostname
	srv.LMTP = true
	srv.ReadTimeout = opts.ReadTimeout
	srv.WriteTimeout = opts.WriteTimeout
	srv.EnableXCLIENT = opts.XClient
	// ORCPT is taken without offering DSN, as the reference's LMTP does.
	srv.AcceptORCPT = true
	// Listed only to a trusted relay, the same rule as the login listeners.
	srv.XCLIENTAdvertise = func(remote net.Addr) bool {
		host, _, err := net.SplitHostPort(remote.String())
		return err == nil && ipInNets(host, opts.XClientNets)
	}
	srv.MaxMessageBytes = opts.MaxMessageBytes
	srv.MaxRecipients = opts.MaxRecipients

	s.srv = srv
	return s
}

// Serve accepts LMTP connections on ln until it is closed.
func (s *Server) Serve(ln net.Listener) error {
	if s.opts.HAProxy {
		timeout := s.opts.HAProxyTimeout
		ln = &proxyproto.Listener{
			Listener:          ln,
			ConnPolicy:        haProxyPolicy(s.opts.HAProxyNets),
			ReadHeaderTimeout: timeout,
		}
	}
	mode := s.opts.BackendAddr
	if s.opts.DirectorAddr != "" {
		mode = "director:" + s.opts.DirectorAddr
	}
	slog.Info("lmtplogin: listening", "addr", ln.Addr().String(),
		"backend", mode,
		"warden", s.opts.WardenAddr != "",
	)
	return s.srv.Serve(ln)
}

// ---- backend ----------------------------------------------------------------

type backend struct{ opts Options }

func (b *backend) NewSession(c *goSmtp.Conn) (goSmtp.Session, error) {
	peerIP := ""
	if c != nil {
		if raw := c.Conn(); raw != nil {
			if h, _, err := net.SplitHostPort(raw.RemoteAddr().String()); err == nil {
				peerIP = h
			} else {
				peerIP = raw.RemoteAddr().String()
			}
		}
	}
	return &session{opts: b.opts, peerIP: peerIP, socketIP: peerIP}, nil
}

// ---- session ----------------------------------------------------------------

type rcptEntry struct {
	to          string // original RCPT TO value
	username    string // canonical user@domain (no plus-detail)
	wardenID    string // warden session handle (empty if warden skipped)
	token       string // one-time session token from yarilo-auth
	backendAddr string // resolved backend address (per-recipient in director mode)
	timeout     time.Duration
	orcpt       goSmtp.RcptOptions // the relay's ORCPT, passed on as given
}

type session struct {
	opts Options
	// socketIP is the immutable TCP peer (proxyproto-rewritten if HAProxy ran);
	// it is what the XCLIENT trust check is made against. peerIP starts equal
	// and is overridden by a trusted inbound XCLIENT (#742).
	socketIP string
	peerIP   string
	from     string
	rcpts    []rcptEntry

	// wardenConn is dialled lazily on the first RCPT TO that needs it.
	// One connection reused for all RCPTs in this MTA session.
	wardenMu   sync.Mutex
	wardenConn *warden.Conn
	wardenErr  error // sticky dial failure

	// authCl is the yarilo-auth master client, dialled lazily.
	authMu  sync.Mutex
	authCl  *authclient.Client
	authErr error // sticky dial failure

	// dirConn is the session's director connection, dialled on the first RCPT
	// and kept, so one MTA session costs one handshake (#2149).
	dirMu   sync.Mutex
	dirConn *proto.Conn

	// reqID generates the LOOKUP correlation id.
	reqID atomic.Uint64
}

func (s *session) Mail(from string, _ *goSmtp.MailOptions) error {
	s.from = from
	return nil
}

func (s *session) Rcpt(to string, opts *goSmtp.RcptOptions) error {
	username := rcptUsername(to)
	if username == "" {
		return &goSmtp.SMTPError{Code: 501, EnhancedCode: goSmtp.EnhancedCode{5, 1, 3}, Message: "Bad recipient address"}
	}

	// Resolve backend address before reserving any resources.
	start := time.Now()
	userTag, timeout, err := s.userFields(username)
	observeRcptPhase(phaseUserdb, start)
	if err != nil {
		return err
	}
	if timeout <= 0 {
		timeout = s.opts.ProxyTimeout
	}
	backendAddr, err := s.resolveBackend(username, userTag)
	if err != nil {
		slog.Error("lmtplogin: backend lookup failed", "user", username, "err", err)
		return &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 4, 0}, Message: "Backend routing error"}
	}

	// Warden CONNECT: register delivery and optionally gate concurrency.
	wardenID, err := s.wardenConnect(username)
	if errors.Is(err, ErrTooManyConcurrent) {
		return &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 3, 0}, Message: "Too many concurrent deliveries for user"}
	}
	if err != nil {
		slog.Warn("lmtplogin: warden unavailable, accepting without cluster limit", "user", username, "err", err)
	}

	// Issue a session token for this recipient.
	start = time.Now()
	tok, err := s.issueToken(username, wardenID)
	observeRcptPhase(phaseToken, start)
	if err != nil {
		if wardenID != "" {
			s.wardenDisconnect(wardenID, username)
		}
		slog.Error("lmtplogin: session token issue failed", "user", username, "err", err)
		return &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 3, 0}, Message: "Temporary auth error"}
	}

	e := rcptEntry{to: to, username: username, wardenID: wardenID, token: tok, backendAddr: backendAddr, timeout: timeout}
	if opts != nil && opts.OriginalRecipient != "" {
		e.orcpt = goSmtp.RcptOptions{OriginalRecipientType: opts.OriginalRecipientType, OriginalRecipient: opts.OriginalRecipient}
	}
	s.rcpts = append(s.rcpts, e)
	return nil
}

// Data is never called in LMTP mode.
func (s *session) Data(_ io.Reader) error { return nil }

// LMTPData fans out one backend connection per recipient and collects
// per-recipient status for the MTA.
func (s *session) LMTPData(r io.Reader, status goSmtp.StatusCollector) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	type result struct {
		to  string
		err error
	}
	results := make(chan result, len(s.rcpts))
	var wg sync.WaitGroup
	for _, e := range s.rcpts {
		wg.Add(1)
		go func(e rcptEntry) {
			defer wg.Done()
			// The preamble names the client only; the recipient's token
			// rides on its RCPT (#2724).
			pre := loginproto.Preamble{Addr: s.peerIP}
			opts := e.orcpt
			opts.Private = map[string]string{loginproto.RcptTokenParam: e.token}
			rerr := fanOutOne(e.backendAddr, s.opts.Hostname, s.from, e.to, opts, data, pre, e.timeout, s.opts.BackendTLS)
			if rerr == nil {
				slog.Info("lmtplogin: delivered", "rcpt", e.to, "size", len(data))
			} else {
				slog.Error("lmtplogin: delivery failed", "rcpt", e.to, "err", rerr)
			}
			results <- result{to: e.to, err: rerr}
		}(e)
	}
	wg.Wait()
	close(results)

	for res := range results {
		var smtpErr error
		if res.err != nil {
			if smtp, ok := res.err.(*goSmtp.SMTPError); ok {
				smtpErr = smtp
			} else {
				smtpErr = &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 2, 0}, Message: "Delivery failed"}
			}
		}
		status.SetStatus(res.to, smtpErr)
	}

	// Release warden slots for all recipients regardless of outcome.
	for _, e := range s.rcpts {
		if e.wardenID != "" {
			s.wardenDisconnect(e.wardenID, e.username)
		}
	}
	s.rcpts = nil
	return nil
}

func (s *session) Reset() {
	for _, e := range s.rcpts {
		if e.wardenID != "" {
			s.wardenDisconnect(e.wardenID, e.username)
		}
	}
	s.rcpts = nil
	s.from = ""
}

// sessionEnded is a test seam: it runs when the MTA session is torn down.
var sessionEnded = func() {}

func (s *session) Logout() error {
	defer sessionEnded()
	s.Reset()
	s.wardenMu.Lock()
	if s.wardenConn != nil {
		s.wardenConn.Close()
		s.wardenConn = nil
	}
	s.wardenMu.Unlock()
	s.authMu.Lock()
	if s.authCl != nil {
		s.authCl.Close()
		s.authCl = nil
	}
	s.authMu.Unlock()
	s.dirMu.Lock()
	if s.dirConn != nil {
		s.dirConn.Close()
		s.dirConn = nil
	}
	s.dirMu.Unlock()
	return nil
}

// ---- warden helpers ----------------------------------------------------------

func (s *session) wardenConnect(user string) (string, error) {
	if s.opts.WardenAddr == "" {
		return "", nil
	}
	s.wardenMu.Lock()
	defer s.wardenMu.Unlock()
	if s.wardenConn == nil {
		if s.wardenErr != nil {
			return "", s.wardenErr
		}
		start := time.Now()
		c, err := warden.Dial(s.opts.WardenAddr, s.opts.WardenTLS, 5*time.Second)
		observeRcptPhase(phaseWardenDial, start)
		if err != nil {
			s.wardenErr = fmt.Errorf("lmtplogin/warden: dial: %w", err)
			return "", s.wardenErr
		}
		s.wardenConn = c
	}
	limit := s.opts.ConcurrencyLimit
	if limit > 0 {
		start := time.Now()
		count, err := s.wardenConn.Lookup(user, "lmtp")
		observeRcptPhase(phaseWardenLookup, start)
		if err != nil {
			return "", fmt.Errorf("lmtplogin/warden: lookup: %w", err)
		}
		if count >= limit {
			return "", ErrTooManyConcurrent
		}
	}
	id := newSessionID()
	start := time.Now()
	err := s.wardenConn.Connect(id, user, s.peerIP, "lmtp")
	observeRcptPhase(phaseWardenConnect, start)
	if err != nil {
		return "", fmt.Errorf("lmtplogin/warden: connect: %w", err)
	}
	return id, nil
}

func (s *session) wardenDisconnect(id, user string) {
	s.wardenMu.Lock()
	defer s.wardenMu.Unlock()
	if s.wardenConn == nil {
		return
	}
	if err := s.wardenConn.Disconnect(id, user, s.peerIP, "lmtp"); err != nil {
		slog.Debug("lmtplogin/warden: disconnect", "user", user, "err", err)
	}
}

// ---- auth helpers -----------------------------------------------------------

// ensureAuthClient returns the lazily-dialled, session-lifetime yarilo-auth
// master client, dialling it on first use. Caller must hold s.authMu.
func (s *session) ensureAuthClient() (*authclient.Client, error) {
	if s.authCl != nil {
		return s.authCl, nil
	}
	if s.authErr != nil {
		return nil, s.authErr
	}
	c, err := authclient.DialContext(context.Background(), s.opts.AuthMasterAddr, s.opts.AuthMasterTLS)
	if err != nil {
		s.authErr = fmt.Errorf("lmtplogin/auth: dial master: %w", err)
		return nil, s.authErr
	}
	s.authCl = c
	return c, nil
}

func (s *session) issueToken(username, wardenID string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), masterCallTimeout)
	defer cancel()

	if s.opts.AuthMasterPool != nil {
		tok, err := s.opts.AuthMasterPool.IssueSession(ctx, username, wardenID, s.peerIP)
		if err != nil {
			return "", fmt.Errorf("lmtplogin/auth: IssueSession: %w", err)
		}
		return tok, nil
	}

	s.authMu.Lock()
	defer s.authMu.Unlock()
	c, err := s.ensureAuthClient()
	if err != nil {
		return "", err
	}
	tok, err := c.IssueSession(ctx, username, wardenID, s.peerIP)
	if err != nil {
		return "", fmt.Errorf("lmtplogin/auth: IssueSession: %w", err)
	}
	return tok, nil
}

// masterCallTimeout bounds one master call.
//
// It matters more with a pool than without: a per-session dial carried its own
// bound, while a pooled connection to a peer that accepts and then says nothing
// has none, and a delivery would wait for the kernel to give up (#1421 met the
// same thing on the session handshake).
const masterCallTimeout = 5 * time.Second

// userFields looks up the recipient's director_tag and proxy_timeout. A failed
// lookup is 451, an unknown user 550 5.1.1 before any LOOKUP, a bad proxy_timeout 550.
func (s *session) userFields(username string) (string, time.Duration, error) {
	if s.opts.AuthMasterAddr == "" {
		return "", 0, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), masterCallTimeout)
	defer cancel()

	var ui *protocol.UserInfo
	var err error
	if s.opts.AuthMasterPool != nil {
		ui, err = s.opts.AuthMasterPool.UserdbFor(ctx, username, "lmtp")
	} else {
		s.authMu.Lock()
		c, derr := s.ensureAuthClient()
		s.authMu.Unlock()
		if derr != nil {
			err = derr
		} else {
			ui, err = c.UserdbFor(ctx, username, "lmtp")
		}
	}
	if err != nil {
		slog.Error("lmtplogin: userdb lookup failed", "user", username, "err", err)
		return "", 0, &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 3, 0}, Message: "Temporary user lookup failure"}
	}
	if ui == nil {
		return "", 0, &goSmtp.SMTPError{Code: 550, EnhancedCode: goSmtp.EnhancedCode{5, 1, 1}, Message: "No such user here"}
	}
	timeout, err := protocol.ParseProxyTimeout(ui.ProxyTimeout)
	if err != nil {
		slog.Error("lmtplogin: auth service returned an invalid proxy_timeout value",
			"user", username, "value", ui.ProxyTimeout, "err", err)
		return "", 0, &goSmtp.SMTPError{Code: 550, EnhancedCode: goSmtp.EnhancedCode{5, 3, 5}, Message: "Internal user lookup failure"}
	}
	return ui.DirectorTag, timeout, nil
}

// ---- director / backend resolution ------------------------------------------

// resolveBackend returns BackendAddr when set, else the director's LOOKUP in
// userTag's pool (the static DirectorTag when userTag is empty).
func (s *session) resolveBackend(username, userTag string) (string, error) {
	if s.opts.BackendAddr != "" {
		return s.opts.BackendAddr, nil
	}
	if s.opts.DirectorAddr == "" {
		return "", nil
	}
	tag := s.opts.DirectorTag
	if userTag != "" {
		tag = userTag
	}
	return s.directorLookup(username, tag)
}

// directorLookup asks the director over the session's connection, redialling
// once one that failed after reuse; BackendPort overrides the answer's port.
func (s *session) directorLookup(username, tag string) (string, error) {
	s.dirMu.Lock()
	defer s.dirMu.Unlock()
	reused := s.dirConn != nil
	res, err := s.directorLookupOnce(username, tag)
	if err != nil && reused {
		res, err = s.directorLookupOnce(username, tag)
	}
	if err != nil {
		return "", err
	}

	addr := res.Addr
	if s.opts.BackendPort != 0 {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		addr = fmt.Sprintf("%s:%d", host, s.opts.BackendPort)
	}
	return addr, nil
}

// directorLookupOnce dials when no connection is held; any error drops it.
func (s *session) directorLookupOnce(username, tag string) (proto.LookupResult, error) {
	if s.dirConn == nil {
		var err error
		start := time.Now()
		if s.opts.DirectorTLS != nil {
			s.dirConn, err = proto.DialTLS(s.opts.DirectorAddr, s.opts.LocalIP, 0, s.opts.DirectorTLS)
		} else {
			s.dirConn, err = proto.Dial(s.opts.DirectorAddr, s.opts.LocalIP, 0)
		}
		observeRcptPhase(phaseDirectorDial, start)
		if err != nil {
			s.dirConn = nil
			return proto.LookupResult{}, fmt.Errorf("lmtplogin/director: dial: %w", err)
		}
	}

	id := fmt.Sprintf("%d", s.reqID.Add(1))
	start := time.Now()
	res, err := s.dirConn.Lookup(id, username, tag, "lmtp")
	observeRcptPhase(phaseDirectorLookup, start)
	if err != nil {
		s.dirConn.Close()
		s.dirConn = nil
		return proto.LookupResult{}, fmt.Errorf("lmtplogin/director: lookup %s: %w", username, err)
	}
	return res, nil
}

// ---- backend fan-out --------------------------------------------------------

// dialBackend opens the backend fan-out connection, wrapping it in internal
// mTLS when tlsCfg is set.
func dialBackend(addr string, timeout time.Duration, tlsCfg *tls.Config) (net.Conn, error) {
	if tlsCfg != nil {
		conn, err := (&tls.Dialer{NetDialer: &net.Dialer{Timeout: timeout}, Config: tlsCfg}).DialContext(context.Background(), "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("lmtplogin: mtls dial backend %s: %w", addr, err)
		}
		return conn, nil
	}
	conn, err := (&net.Dialer{Timeout: timeout}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("lmtplogin: dial backend %s: %w", addr, err)
	}
	return conn, nil
}

// fanOutOne opens a single backend connection for rcpt, writes the preamble,
// then completes a minimal LMTP transaction: LHLO → MAIL FROM → RCPT TO → DATA.
func fanOutOne(backendAddr, hostname, from, rcpt string, rcptOpts goSmtp.RcptOptions, data []byte, pre loginproto.Preamble, timeout time.Duration, tlsCfg *tls.Config) error {
	// Each phase is observed only once it completed: a phase an error ended
	// says nothing about how long it takes (docs-internal#318).
	start := time.Now()
	conn, err := dialBackend(backendAddr, timeout, tlsCfg)
	if err != nil {
		return err
	}
	defer conn.Close()
	observeBackendPhase(backendPhaseDial, start)
	if tc, ok := conn.(*tls.Conn); ok {
		backendTLSHandshakes.WithLabelValues(strconv.FormatBool(tc.ConnectionState().DidResume)).Inc()
	}
	start = time.Now()
	// Not SetDeadline: the client resets it on every command.
	stop := time.AfterFunc(timeout, func() { conn.Close() })
	defer stop.Stop()

	// Preamble must be written before go-smtp reads the 220 greeting from the
	// backend - the backend's PreambleListener consumes it first.
	if _, err := fmt.Fprint(conn, pre.Format()); err != nil {
		return fmt.Errorf("lmtplogin: write preamble: %w", err)
	}

	c := goSmtp.NewClientLMTP(conn)
	// The backend takes ORCPT without announcing DSN.
	c.ForceORCPT = true
	if err := c.Hello(hostname); err != nil {
		return fmt.Errorf("lmtplogin: LHLO: %w", err)
	}
	if err := c.Mail(from, nil); err != nil {
		return fmt.Errorf("lmtplogin: MAIL FROM: %w", err)
	}
	if err := c.Rcpt(rcpt, &rcptOpts); err != nil {
		return err
	}
	observeBackendPhase(backendPhaseSetup, start)
	start = time.Now()
	wc, err := c.Data()
	if err != nil {
		return fmt.Errorf("lmtplogin: DATA command: %w", err)
	}
	if _, err := wc.Write(data); err != nil {
		wc.Close() //nolint:errcheck
		return fmt.Errorf("lmtplogin: write body: %w", err)
	}
	perRcpt, closeErr := wc.CloseWithLMTPResponse()
	if _, answered := closeErr.(goSmtp.LMTPDataError); closeErr == nil || answered {
		observeBackendPhase(backendPhaseData, start) // the backend answered for the recipient
	}
	if lmtpErr, ok := closeErr.(goSmtp.LMTPDataError); ok {
		if smtpErr, found := lmtpErr[rcpt]; found {
			// Strip the backend's per-recipient "<rcpt> " prefix; this server
			// prepends its own, else it doubles up.
			return lmtpreply.StripRcptPrefix(smtpErr, rcpt)
		}
		return nil
	}
	if closeErr != nil {
		return fmt.Errorf("lmtplogin: data response: %w", closeErr)
	}
	_ = perRcpt
	return nil
}

// ---- helpers ----------------------------------------------------------------

// rcptUsername returns the userdb name of an RCPT path without brackets or
// +detail (user+folder@domain → user@domain); a name without a domain stays so.
func rcptUsername(to string) string {
	to = strings.Trim(strings.TrimSpace(to), "<>")
	local, domain, hasDomain := to, "", false
	if at := strings.LastIndex(to, "@"); at >= 0 {
		local, domain, hasDomain = to[:at], to[at+1:], true
	}
	if plus := strings.Index(local, "+"); plus >= 0 {
		local = local[:plus]
	}
	if !hasDomain {
		return local
	}
	return local + "@" + domain
}

func newSessionID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// XClient receives an inbound XCLIENT command from the go-smtp server. The
// forwarded ADDR is honoured only when the immutable socket peer is inside
// XClientNets. On success the forwarded IP replaces peerIP, flowing into the
// backend preamble ADDR=, the warden CONNECT, and the issued session token.
func (s *session) XClient(a goSmtp.XClientAttrs) {
	if a.Addr == "" {
		return
	}
	if !ipInNets(s.socketIP, s.opts.XClientNets) {
		slog.Warn("lmtplogin: ignoring XCLIENT from untrusted peer", "peer_ip", s.socketIP, "claimed_ip", a.Addr)
		return
	}
	slog.Info("lmtplogin: client ip forwarded", "orig_ip", s.socketIP, "fwd_ip", a.Addr, "fwd_via", "xclient")
	s.peerIP = a.Addr
}

// haProxyPolicy trusts the PROXY header only from peers inside nets. Empty nets
// = ignore every PROXY header. Mirrors internal/login.
func haProxyPolicy(nets []*net.IPNet) proxyproto.ConnPolicyFunc {
	return func(o proxyproto.ConnPolicyOptions) (proxyproto.Policy, error) {
		upstream := o.Upstream
		if len(nets) == 0 {
			return proxyproto.IGNORE, nil
		}
		tcpAddr, ok := upstream.(*net.TCPAddr)
		if !ok {
			return proxyproto.IGNORE, nil
		}
		for _, n := range nets {
			if n.Contains(tcpAddr.IP) {
				return proxyproto.USE, nil
			}
		}
		return proxyproto.IGNORE, nil
	}
}

// ipInNets reports whether the string IP falls inside one of the CIDRs. Empty
// nets = trust nobody.
func ipInNets(ip string, nets []*net.IPNet) bool {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(parsed) {
			return true
		}
	}
	return false
}
