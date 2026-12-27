package loginproto

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	masterclient "github.com/yarilomail/yarilo/v2/pkg/authclient"
)

// PreambleConn wraps a net.Conn after the YARILO preamble has been read
// and the session token has been verified. It exposes preamble fields plus
// the userdb-resolved storage information, and overrides RemoteAddr with
// the real client IP forwarded by the login pod.
//
// Read is proxied through the buffered reader that was used to read the
// preamble so no bytes are lost.
type PreambleConn struct {
	net.Conn
	Username  string
	SessionID string
	Service   string
	Helo      string
	// Home is the user's mail home directory from userdb.
	Home string
	// MailLoc is the mail_location override from userdb (empty = use global default).
	MailLoc string
	// Groups are the supplementary group names from userdb (used for ACL resolution).
	Groups []string
	// QuotaRules are the per-user quota rules from userdb.
	QuotaRules []string
	// QuotaOverFlag is the userdb quota_over_flag value (quota_over_status).
	QuotaOverFlag string
	// VolatileDir is the VOLATILEDIR modifier from userdb (empty = use global default).
	VolatileDir string
	// IndexDir is the INDEX= modifier from userdb (empty = co-located with mailbox).
	IndexDir string
	// ControlDir is the CONTROL= modifier from userdb (empty = co-located with mailbox).
	ControlDir string
	// AltDir is the ALT= modifier from userdb (empty = single-tier storage).
	AltDir string
	// MailPath is the base mail storage path from userdb (empty = use Home).
	MailPath string
	// InboxPath overrides INBOX location (empty = use MailPath).
	InboxPath string
	// MailboxFormat is the per-user storage driver from userdb (mail_driver /
	// mailbox_format); empty uses the driver from MailLoc, then the global one.
	MailboxFormat string
	realAddr      net.Addr
	br            *bufio.Reader
	consume       func()
	consumeOnce   sync.Once

	// rcpt is set on a listener with RecipientTokens: the connection proved
	// nothing at the preamble, and each recipient brings its own token.
	rcpt *PreambleListener
	// readsEnded makes every later Read report EOF; see EndReads.
	readsEnded atomic.Bool

	// password is the login password from the preamble, under user_key:
	// password only; TakePassword hands it over once.
	pwMu     sync.Mutex
	password []byte

	// mux frames every write when the login pod offered the multiplexed
	// stream; nil writes plain.
	mux *muxWriter

	// Snap says the login pod asks for session snapshots; Resume is the
	// snapshot to open the session from, and Cont the FETCH to continue, when
	// the login pod resumes a session that broke on another backend.
	Snap   bool
	Resume []byte
	Cont   *FetchCont
}

// DiscardData drops every data byte the session writes until SkipData or
// DiscardData(false): what a FETCH continued from a resume writes before the
// message whose reply broke.
func (c *PreambleConn) DiscardData(on bool) {
	if c.mux != nil {
		c.mux.discard(on)
	}
}

// Unread puts b in front of what the session reads next: a FETCH to continue
// from a resume runs as the client's first command.
func (c *PreambleConn) Unread(b []byte) {
	c.br = bufio.NewReader(io.MultiReader(bytes.NewReader(b), c.br))
}

// SkipData drops the next n bytes of data the session writes, so a FETCH
// reply that is written again starts where the client's copy stopped. Plain
// streams only drop when muxed: a resume runs on the multiplexed stream only.
func (c *PreambleConn) SkipData(n int64) {
	if c.mux != nil {
		c.mux.skip(n)
	}
}

// TakePassword hands the preamble's password over once and forgets it: the
// session derives the user's key from it and drops it (MAILCRYPT §14.4). Nil
// when the preamble carried none or it was taken.
func (c *PreambleConn) TakePassword() []byte {
	c.pwMu.Lock()
	defer c.pwMu.Unlock()
	pw := c.password
	c.password = nil
	return pw
}

// RecipientTokens reports whether this connection's recipients each carry
// their own token (RcptTokenParam) instead of the preamble carrying one.
func (c *PreambleConn) RecipientTokens() bool { return c.rcpt != nil }

// RecipientService is the service a delivery names to the userdb.
const RecipientService = "lmtp"

// VerifyRecipient checks a recipient's token with yarilo-auth and returns the
// token's user's userdb record from the same exchange. The token must be live,
// issued to user (after auth_username_format, applied by yarilo-auth), and for
// the listener's service. Neither the token nor its value reaches the error.
//
// The token is checked first: an error wrapping authclient.ErrAuthFailed or
// naming a service mismatch is the token's fault. After it held,
// authclient.ErrUserNotFound says the userdb does not know the user, an
// *authclient.UserdbError that it could not answer, and
// authclient.ErrNoUserdbRecord that yarilo-auth answered without the record.
func (c *PreambleConn) VerifyRecipient(token, user string) (*authclient.Verified, error) {
	if c.rcpt == nil {
		return nil, errors.New("loginproto: connection does not take recipient tokens")
	}
	cl, err := c.rcpt.authClient()
	if err != nil {
		return nil, fmt.Errorf("auth dial: %w", err)
	}
	v, err := cl.VerifyUserdb(token, user, RecipientService)
	if err != nil {
		return nil, fmt.Errorf("token verify: %w", err)
	}
	if !c.rcpt.serviceAccepted(v.Service) {
		return nil, fmt.Errorf("token verify: %w: service mismatch: got %q want %q", ErrRecipientService, v.Service, c.rcpt.ExpectedService)
	}
	return v, nil
}

// ErrRecipientService says a recipient's token was issued for another service.
var ErrRecipientService = errors.New("token for another service")

// RetireRecipient retires a recipient's token, so it admits nothing again.
func (c *PreambleConn) RetireRecipient(token string) error {
	if c.rcpt == nil {
		return nil
	}
	cl, err := c.rcpt.authClient()
	if err != nil {
		return fmt.Errorf("auth dial: %w", err)
	}
	return cl.Consume(token)
}

// RetireRecipients retires toks in one request and returns the positions of
// those already gone.
func (c *PreambleConn) RetireRecipients(toks []string) ([]int, error) {
	if c.rcpt == nil {
		return nil, nil
	}
	cl, err := c.rcpt.authClient()
	if err != nil {
		return nil, fmt.Errorf("auth dial: %w", err)
	}
	return cl.ConsumeAll(toks)
}

// EndReads makes every later Read report EOF, so a server that has just
// written its reply ends the session at its next read, the reply delivered.
func (c *PreambleConn) EndReads() { c.readsEnded.Store(true) }

// UnwrapPreambleConn walks a net.Conn wrapper chain (each wrapper exposing
// Unwrap() net.Conn) to the underlying *PreambleConn, or nil if none. Servers
// use it to recover the pre-authenticated session state when listener wrappers
// (line-length/greeting/TLS) sit above the PreambleListener; a direct type
// assertion misses those.
func UnwrapPreambleConn(c net.Conn) *PreambleConn {
	type unwrapper interface{ Unwrap() net.Conn }
	for c != nil {
		if pc, ok := c.(*PreambleConn); ok {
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

// RemoteAddr returns the real client IP forwarded in the preamble.
func (c *PreambleConn) RemoteAddr() net.Addr { return c.realAddr }

// Read reads from the buffered reader (preserving any bytes already buffered
// after the preamble line).
func (c *PreambleConn) Read(b []byte) (int, error) {
	if c.readsEnded.Load() {
		return 0, io.EOF
	}
	return c.br.Read(b)
}

// Write retires the session's token once the first bytes reach the login: the
// session is open, so the token may open no other (#2259).
func (c *PreambleConn) Write(b []byte) (int, error) {
	var n int
	var err error
	if c.mux != nil {
		n, err = c.mux.data(b)
	} else {
		n, err = c.Conn.Write(b)
	}
	if n > 0 && c.consume != nil {
		c.consumeOnce.Do(func() { go c.consume() })
	}
	return n, err
}

// Muxed reports whether the login pod took the multiplexed stream.
func (c *PreambleConn) Muxed() bool { return c.mux != nil }

// Control writes a side-channel message on a multiplexed stream, in order
// with the data written before it.
func (c *PreambleConn) Control(msg string) error {
	if c.mux == nil {
		return errors.New("loginproto: control message on a plain stream")
	}
	return c.mux.control(msg)
}

// PreambleListener wraps a net.Listener. Each accepted TCP connection is
// handed to a goroutine that reads the YARILO preamble, verifies the session
// token with yarilo-auth, and optionally performs a userdb lookup via the
// master socket. Completed handshakes are delivered through a buffered channel
// so that multiple handshakes proceed in parallel and Accept never blocks on
// network I/O.
//
// When ExpectedService is non-empty, the service returned by VERIFY must match
// it exactly; mismatches prevent LMTP tokens from being replayed on IMAP and
// vice-versa.
type PreambleListener struct {
	net.Listener
	// AuthAddr is the yarilo-auth login-protocol address for VERIFY.
	AuthAddr string
	AuthTLS  *tls.Config
	// AuthClient sets how the yarilo-auth client waits (auth_client settings).
	AuthClient authclient.Options
	// MasterAddr is the yarilo-auth master-protocol address for userdb lookup.
	MasterAddr string
	MasterTLS  *tls.Config
	// MasterClient sets how the master client connects (auth_client settings).
	MasterClient masterclient.Settings
	// MasterPool, when set, serves the userdb lookup below from a shared
	// connection instead of dialling one per session.
	//
	// The dial was measured at 2.6ms against a 0.3ms lookup, paid on every
	// session handshake -- the loudest consumer of the master listener, and
	// invisible in the connection counts until the sockets were tied to their
	// process, because it lives about a millisecond (#1419).
	//
	// Nil keeps the per-session dial, which is what a standalone or test
	// wiring without a pool gets.
	MasterPool *masterclient.Pool
	// MasterLookupTimeout bounds the userdb lookup below. Zero selects
	// defaultMasterLookupTimeout.
	MasterLookupTimeout time.Duration
	// ReadTimeout bounds the read of the preamble (login.preamble_read_timeout).
	ReadTimeout time.Duration

	// depMu guards the throttle for the dependency-unreachable log line.
	depMu           sync.Mutex
	depLast         time.Time
	misdirectedLast time.Time
	// ExpectedService, when non-empty, must match the service in the VERIFY response.
	ExpectedService string
	// TLSConfig, when set, terminates internal mTLS on each accepted connection
	// BEFORE the YARILO preamble is read. The login pods wrap the backend
	// session dial in mTLS, so the backend must terminate it here; otherwise the
	// TLS ClientHello bytes are read as a preamble and every login fails.
	TLSConfig *tls.Config
	// RecipientTokens takes a preamble without USER and TOKEN: each recipient
	// brings its own token on its RCPT (RcptTokenParam), checked with
	// PreambleConn.VerifyRecipient. A preamble that still carries a token is
	// refused, as is a userdb lookup at the preamble.
	RecipientTokens bool

	startOnce sync.Once
	ready     chan acceptResult
	ctx       context.Context
	cancel    context.CancelFunc

	// authMu guards the shared yarilo-auth client used for token VERIFY. One
	// multiplexed connection serves every session on the pod; the VERIFY wire
	// protocol carries a request id, so requests interleave safely.
	authMu sync.Mutex
	authCl *authclient.Client
}

type acceptResult struct {
	conn net.Conn
	err  error
}

// preambleChanBuf is the number of completed handshakes that can queue before
// Accept drains them. Sized to absorb a burst of concurrent logins without
// blocking the handshake goroutines.
const preambleChanBuf = 64

func (l *PreambleListener) init() {
	l.ctx, l.cancel = context.WithCancel(context.Background())
	l.ready = make(chan acceptResult, preambleChanBuf)
	go l.acceptLoop()
}

// acceptLoop runs the underlying listener's Accept in a dedicated goroutine
// and fans each raw connection out to a per-connection handshake goroutine.
func (l *PreambleListener) acceptLoop() {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			select {
			case l.ready <- acceptResult{err: err}:
			case <-l.ctx.Done():
			}
			return
		}
		go l.doHandshake(c)
	}
}

func (l *PreambleListener) doHandshake(c net.Conn) {
	pc, err := l.handshake(c)
	if err != nil {
		l.noteHandshakeFailure(c, err)
		c.Close()
		return
	}
	select {
	case l.ready <- acceptResult{conn: pc}:
	case <-l.ctx.Done():
		pc.Close()
	}
}

// Accept returns the next successfully handshaked connection. It never blocks
// on network I/O - handshakes proceed in parallel goroutines.
func (l *PreambleListener) Accept() (net.Conn, error) {
	l.startOnce.Do(l.init)
	select {
	case r := <-l.ready:
		return r.conn, r.err
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	}
}

// Close cancels the context (causing any blocked Accept to return) and closes
// the underlying listener, which unblocks the internal acceptLoop.
func (l *PreambleListener) Close() error {
	l.cancel()
	l.authMu.Lock()
	cl := l.authCl
	l.authCl = nil
	l.authMu.Unlock()
	if cl != nil {
		_ = cl.Close()
	}
	return l.Listener.Close()
}

// authClient returns the shared VERIFY client, dialling it on first use. A dial
// failure leaves the field nil so the next session retries - the backend does
// not need yarilo-auth reachable at start.
func (l *PreambleListener) authClient() (*authclient.Client, error) {
	l.authMu.Lock()
	defer l.authMu.Unlock()
	if l.authCl != nil {
		return l.authCl, nil
	}
	cl, err := authclient.Dial(l.AuthAddr, l.AuthTLS, l.AuthClient)
	if err != nil {
		return nil, err
	}
	l.authCl = cl
	return cl, nil
}

// dependencyFailureLogEvery bounds the loud line to one per interval. An
// unreachable dependency refuses every session that arrives, and a line per
// session would bury the rest of the log exactly when it is being read. The
// same shape as the ring's unknown-event throttle (#1390).
const dependencyFailureLogEvery = time.Minute

// noteHandshakeFailure reports a failed handshake at the level its cause
// deserves.
//
// Most of them are debug for good reason: a peer that sent something we could
// not parse, or a token that had expired, is routine, and at info it would be
// noise nobody acts on. One of them is not routine -- the dependency behind us
// being unreachable refuses every session on this backend, and at info the
// operator saw sessions failing with nothing on this side to connect them to
// (#1427).
//
// The two are told apart by the marker the auth client already carries for
// exactly this distinction (#1408).
func (l *PreambleListener) noteHandshakeFailure(c net.Conn, err error) {
	reason := refusalReason(err)
	preambleRejected.WithLabelValues(reason).Inc()
	if reason == "no-preamble" {
		// Not routine: a sender pointed at the wrong port has every session
		// refused, so this one is said out loud, rate-limited.
		l.noteMisdirected(c, err)
		return
	}
	if !errors.Is(err, masterclient.ErrUnavailable) {
		slog.Debug("loginproto: preamble handshake failed",
			"remote", c.RemoteAddr(), "reason", reason, "err", err)
		return
	}
	l.depMu.Lock()
	now := time.Now()
	if !l.depLast.IsZero() && now.Sub(l.depLast) < dependencyFailureLogEvery {
		l.depMu.Unlock()
		// Still logged, so a debug run keeps every occurrence.
		slog.Debug("loginproto: preamble handshake failed", "remote", c.RemoteAddr(), "err", err)
		return
	}
	l.depLast = now
	l.depMu.Unlock()
	// No "service" attribute here: pkg/logging attaches one to every record of
	// the process, and a second copy in the same object is a duplicate JSON key
	// -- legal to write, undefined to read. encoding/json keeps the last, strict
	// parsers reject the object, and log pipelines index whichever they saw
	// first (#1429).
	slog.Warn("loginproto: refusing sessions, a dependency is unreachable",
		"remote", c.RemoteAddr(), "err", err,
		"hint", "sessions on this backend are refused with UNAVAILABLE until it answers")
}

// noteMisdirected reports a peer speaking the bare protocol here, once per
// interval: the sender sees only a failure code, so the reason lives here.
func (l *PreambleListener) noteMisdirected(c net.Conn, err error) {
	l.depMu.Lock()
	now := time.Now()
	quiet := !l.misdirectedLast.IsZero() && now.Sub(l.misdirectedLast) < dependencyFailureLogEvery
	if !quiet {
		l.misdirectedLast = now
	}
	l.depMu.Unlock()
	if quiet {
		slog.Debug("loginproto: preamble handshake failed",
			"remote", c.RemoteAddr(), "reason", "no-preamble", "err", err)
		return
	}
	slog.Warn("loginproto: a peer spoke the bare protocol where the internal preamble is required",
		"remote", c.RemoteAddr(), "reason", "no-preamble", "err", err,
		"hint", "point the sender at the login service for this protocol; every session it opens here is refused")
}

// defaultMasterLookupTimeout bounds the session's userdb lookup.
//
// It exists because the connection is now long-lived. A per-session dial
// carried its own bound: a peer that had gone away failed the dial, and the
// dial had a timeout. A pooled connection to a peer that accepts and then says
// nothing -- a node that vanished, a Service with no endpoints -- has no bound
// at all, and the handshake would wait for the kernel to give up. That is
// minutes, on every session landing on this backend (#1419, the same surface
// as #1410 seen from the other side).
//
// Sized with login.preamble_read_timeout: both bound one step of the same handshake,
// and a client waiting on a session setup would rather be refused than held.
const defaultMasterLookupTimeout = 5 * time.Second

// masterUserdb resolves the session's storage identity, through the pool when
// there is one.
func (l *PreambleListener) masterUserdb(username string) (*protocol.UserInfo, error) {
	timeout := l.MasterLookupTimeout
	if timeout <= 0 {
		timeout = defaultMasterLookupTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if l.MasterPool != nil {
		ui, err := l.MasterPool.Userdb(ctx, username)
		if err != nil {
			return nil, fmt.Errorf("userdb lookup: %w", err)
		}
		return ui, nil
	}
	masterCl, err := masterclient.Dial(l.MasterAddr, l.MasterTLS, l.MasterClient)
	if err != nil {
		return nil, fmt.Errorf("master dial: %w", err)
	}
	defer masterCl.Close() //nolint:errcheck
	ui, err := masterCl.Userdb(ctx, username)
	if err != nil {
		return nil, fmt.Errorf("userdb lookup: %w", err)
	}
	return ui, nil
}

func (l *PreambleListener) handshake(c net.Conn) (*PreambleConn, error) {
	c.SetDeadline(time.Now().Add(l.ReadTimeout)) //nolint:errcheck

	// Terminate internal mTLS first: the login dialled us over mTLS, so the
	// preamble arrives inside the TLS session. The read deadline above also
	// bounds the handshake.
	if l.TLSConfig != nil {
		tconn := tls.Server(c, l.TLSConfig)
		if err := tconn.HandshakeContext(context.Background()); err != nil {
			return nil, fmt.Errorf("internal mtls handshake: %w", err)
		}
		c = tconn
	}

	br := bufio.NewReader(c)
	pre, err := Parse(br)
	if err != nil {
		return nil, fmt.Errorf("preamble read: %w", err)
	}

	c.SetDeadline(time.Time{}) //nolint:errcheck

	if l.RecipientTokens {
		if pre.Token != "" || pre.User != "" {
			return nil, errors.New("preamble carries a user on a listener that takes recipient tokens")
		}
		var realAddr net.Addr = c.RemoteAddr()
		if ip := net.ParseIP(pre.Addr); ip != nil {
			realAddr = &net.TCPAddr{IP: ip}
		}
		return &PreambleConn{Conn: c, SessionID: pre.SessionID, Service: l.ExpectedService, realAddr: realAddr, br: br, rcpt: l}, nil
	}

	authCl, err := l.authClient()
	if err != nil {
		return nil, fmt.Errorf("auth dial: %w", err)
	}

	username, sessionID, service, err := authCl.Verify(pre.Token, pre.User, pre.SessionID)
	if err != nil {
		return nil, fmt.Errorf("token verify: %w", err)
	}
	if username == "" {
		return nil, fmt.Errorf("token verify: empty username")
	}
	if !l.serviceAccepted(service) {
		return nil, fmt.Errorf("token verify: service mismatch: got %q want %q", service, l.ExpectedService)
	}

	var home, mailLoc, volatileDir, indexDir, controlDir, altDir, mailPath, inboxPath, mailboxFormat string
	var quotaOverFlag string
	var groups, quotaRules []string
	if l.MasterAddr != "" {
		ui, merr := l.masterUserdb(username)
		if merr != nil {
			return nil, merr
		}
		if ui == nil {
			return nil, fmt.Errorf("userdb lookup: user not found: %s", username)
		}
		home = ui.Home
		mailLoc = ui.MailLocation
		groups = ui.Groups
		quotaRules = ui.QuotaRules
		quotaOverFlag = ui.QuotaOverFlag
		volatileDir = ui.VolatileDir
		indexDir = ui.IndexDir
		controlDir = ui.ControlDir
		altDir = ui.AltDir
		mailPath = ui.MailPath
		inboxPath = ui.InboxPath
		mailboxFormat = ui.MailboxFormat
	}

	var realAddr net.Addr = c.RemoteAddr()
	if pre.Addr != "" {
		if ip := net.ParseIP(pre.Addr); ip != nil {
			realAddr = &net.TCPAddr{IP: ip}
		}
	}

	pc := &PreambleConn{
		Conn:          c,
		Username:      username,
		SessionID:     sessionID,
		Service:       service,
		Helo:          pre.Helo,
		password:      pre.Password,
		Home:          home,
		MailLoc:       mailLoc,
		Groups:        groups,
		QuotaRules:    quotaRules,
		QuotaOverFlag: quotaOverFlag,
		VolatileDir:   volatileDir,
		IndexDir:      indexDir,
		ControlDir:    controlDir,
		AltDir:        altDir,
		MailPath:      mailPath,
		InboxPath:     inboxPath,
		MailboxFormat: mailboxFormat,
		realAddr:      realAddr,
		br:            br,
		consume: func() {
			if err := authCl.Consume(pre.Token); err != nil {
				slog.Warn("loginproto: session token not retired", "user", username, "session", sessionID, "err", err)
			}
		},
	}
	if pre.Mux {
		pc.mux = &muxWriter{w: c}
		pc.Snap, pc.Resume, pc.Cont = pre.Snap, pre.Resume, pre.Cont
	}
	return pc, nil
}

// LocalIP is the address the client connected to, for a query's %l (#2227);
// empty for a connection a login proxy handed over, whose socket is the proxy's.
func LocalIP(c net.Conn) string {
	if c == nil {
		return ""
	}
	if _, ok := c.(*PreambleConn); ok {
		return ""
	}
	if tcp, ok := c.LocalAddr().(*net.TCPAddr); ok {
		return tcp.IP.String()
	}
	return ""
}

// serviceAccepted says whether a token verified for service may open this
// listener's sessions.
func (l *PreambleListener) serviceAccepted(service string) bool {
	return l.ExpectedService == "" || service == l.ExpectedService
}
