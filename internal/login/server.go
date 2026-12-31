// Package login is the mail-protocol login proxy: authenticate, resolve the
// backend, proxy the session. TLS terminates here, never at the backend.
package login

import (
	"bufio"
	"context"
	crand "crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	proxyproto "github.com/pires/go-proxyproto"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/backendsock"
	"github.com/yarilomail/yarilo/v2/internal/cluster/proto"
	"github.com/yarilomail/yarilo/v2/internal/login/leg"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/warden"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/lineio"
)

// Protocol identifies the mail protocol handled by the login pod.
type Protocol string

const (
	ProtocolIMAP        Protocol = "imap"
	ProtocolIMAPS       Protocol = "imaps"
	ProtocolPOP3        Protocol = "pop3"
	ProtocolPOP3S       Protocol = "pop3s"
	ProtocolSubmission  Protocol = "submission"
	ProtocolSubmissions Protocol = "submissions"
	ProtocolManageSieve Protocol = "managesieve"
)

// Base collapses a listener protocol to its backend name (imaps→imap): the
// granularity the director counts sessions at, and sends on LOOKUP.
func (p Protocol) Base() string {
	switch p {
	case ProtocolIMAPS:
		return "imap"
	case ProtocolPOP3S:
		return "pop3"
	case ProtocolSubmissions:
		return "submission"
	default:
		return string(p)
	}
}

// Options configures the login proxy Server.
type Options struct {
	// Protocol is one of the Protocol constants above.
	Protocol Protocol
	// PasswordToBackend sends the login password in the preamble, under
	// storage.mail_crypt user_key: password only: the backend derives the
	// user's key from it (MAILCRYPT §14.4).
	PasswordToBackend bool
	// AuthWaitLimit bounds the connections waiting for the auth service's
	// handshake; 0 derives it from the descriptor limit (authWaitLimit).
	AuthWaitLimit int
	// GreetingTimeout is login_greeting_timeout: how long a connection waits
	// for the auth service's handshake before it is told the service is
	// unavailable.
	GreetingTimeout time.Duration
	// Tag restricts director LOOKUP to backends with this tag.
	// "" means the untagged pool, not "any tag".
	Tag string
	// DirectorAddr is the host:port of yarilo-director (e.g. "yarilo-director:9102").
	// Ignored when BackendAddr is set.
	DirectorAddr string
	// DirectorTLS is the mTLS config for connecting to yarilo-director.
	// Nil means plain TCP.
	DirectorTLS *tls.Config
	// DirectorDialTimeout bounds the dial to yarilo-director.
	DirectorDialTimeout time.Duration
	// BackendAddr routes every session to one fixed address, bypassing the
	// director; DirectorAddr and Tag are then unused.
	BackendAddr string
	// LocalIP is the pod IP used in the ME handshake with the director.
	LocalIP string
	// BackendPort is the containerPort on backend pods.
	BackendPort int
	// BackendTLS is the mTLS config for connecting to backend pods.
	// Nil means plain TCP.
	BackendTLS *tls.Config
	// ExtTLS is the client-facing config for implicit-TLS listeners (993, 995,
	// 465). Nil leaves the listener plain on accept.
	ExtTLS *tls.Config
	// StarttlsTLS is what STARTTLS / STLS upgrades to during the preamble.
	// Nil means the listener does not advertise it.
	StarttlsTLS *tls.Config
	// WardenAddr is the host:port of yarilo-warden for per-user@IP connection
	// limiting (mail_max_userip_connections). Empty = no limit enforcement.
	WardenAddr string
	// WardenTLS is the mTLS config for connecting to yarilo-warden.
	// Nil means plain TCP.
	WardenTLS *tls.Config
	// WardenFailOpen controls what happens when yarilo-warden is unreachable.
	// true = allow the session (fail open); false = reject the session (fail closed).
	WardenFailOpen bool
	// TransientRetries is the extra-attempt budget for transient failures
	// (auth temp-fail, auth dial, backend bring-up). 0 selects the default (3).
	TransientRetries int
	// TransientRetryBackoff is the pause between those attempts
	// (login.transient_retry_backoff_ms).
	TransientRetryBackoff time.Duration
	// TransientReloginCap is how many transient failures one connection may
	// answer with a tagged NO. Independent of AuthMaxAttempts; 0 = 3.
	TransientReloginCap int
	// WardenConns sizes the shared warden pool; 0 takes the default. The
	// protocol has no request id, so one connection serves one command.
	WardenConns int
	// WardenClient is the warden pool's dial timeout, attempts and session TTL.
	WardenClient warden.PoolOptions
	// DialRetries is the number of attempts (with exponential backoff) when
	// dialling external dependencies at startup. 0 or 1 means a single attempt.
	DialRetries int

	// LookupHoldMax / LookupHoldBackoff bound the confirmed-kick retry: their
	// product must exceed the director's worst-case confirm time. 0 = 20/150ms.

	// SessionSyncInterval paces the session list sent to the director. Zero
	// takes the default; negative sends it only on a (re)connect (#1393).
	SessionSyncInterval time.Duration
	LookupHoldMax       int
	LookupHoldBackoff   time.Duration

	// AuthAddr is the host:port of yarilo-auth (e.g. "yarilo-auth:9100").
	// Required: if empty every login attempt is rejected with a temporary error.
	AuthAddr string
	// AuthTLS is the mTLS config for connecting to yarilo-auth.
	// Nil means plain TCP.
	AuthTLS *tls.Config
	// AuthClient sets how the yarilo-auth client waits (auth_client settings).
	AuthClient authclient.Options

	// AuthMaxAttempts is the failed authentications one connection may make
	// before it is closed; 0 = 3. Mirrors auth_max_attempts.
	AuthMaxAttempts int

	// IMAPIDRetain keeps the client's ID pairs for the auth service (client_id).
	IMAPIDRetain bool
	// DisablePlainAuth refuses and hides cleartext mechanisms where
	// CleartextRefused says so.
	DisablePlainAuth bool
	// SSLRequired is ssl_mode required: no authentication before TLS.
	SSLRequired bool
	// SieveExtensions is the space-joined list of supported Sieve extensions
	// advertised in the ManageSieve SIEVE capability line.
	SieveExtensions string
	// SieveMaxInvalidCmds is the number of unrecognised pre-auth commands
	// after which the server disconnects with BYE.
	SieveMaxInvalidCmds int

	// ProxyTimeout bounds reaching a backend and bringing the session up there,
	// re-routes included; a userdb proxy_timeout overrides it. 0 = 30s.
	ProxyTimeout time.Duration

	// BackendUserTimeout bounds a backend that is gone or stops reading on
	// the leg to it (login.backend_user_timeout); 0 leaves the kernel's own.
	BackendUserTimeout time.Duration
	// SieveMaxScriptSize is sieve.sieve_max_script_size: how much of a
	// ManageSieve command in flight is kept to send again after a resume.
	SieveMaxScriptSize int
	// SessionSurvival is the protocol's protocol.<p>.session_survival.enabled:
	// false leaves every session to end with its backend, whatever
	// BackendResumeWindow says.
	SessionSurvival bool
	// BackendResumeWindow is how long an IMAP session whose backend leg broke
	// is kept while it is resumed elsewhere (login.backend_resume_window); 0
	// ends the session at the break.
	BackendResumeWindow time.Duration
	// WindowClock is the clock of BackendResumeWindow; nil is time.Now. A test
	// ends the window by moving it, not by waiting (#3114).
	WindowClock func() time.Time
	// BackendLeaveWait bounds the wait of a session that a backend-removed
	// kick finds with a command in flight (login.backend_leave_wait); 0 waits
	// without a bound.
	BackendLeaveWait time.Duration
	// ResumeHeldCommands bounds the commands held while a resume waits
	// (login.resume_held_commands).
	ResumeHeldCommands int
	// ResumePace is the pause between two resume attempts, and the bound of
	// one (backend_register.readiness_touch_interval).
	ResumePace time.Duration
	// Timing holds the bounds and paces of the login section.
	Timing Timing

	// HAProxy enables PROXY protocol v1/v2 header reading from trusted upstreams.
	HAProxy        bool
	HAProxyTimeout time.Duration
	HAProxyNets    []*net.IPNet

	// XClient enables inbound client-IP forwarding (IMAP ID, XCLIENT). Off
	// means ID replies NIL and XCLIENT is an unknown command.
	XClient bool
	// XClientNets are the CIDRs whose forwarded client IP is trusted: the
	// socket peer must sit inside one. Empty trusts nobody.
	XClientNets []*net.IPNet
	// SubmissionMaxMessageBytes and SubmissionMaxRecipients are yarilo-submission's
	// limits (protocol.submission), stated in EHLO; 0 means none.
	SubmissionMaxMessageBytes int64
	SubmissionMaxRecipients   int

	// CompressDeflate offers the backend the multiplexed stream, through which
	// it hands over COMPRESS (protocol.imap.compress_deflate; IMAP only).
	CompressDeflate bool
	// CompressMemoryGuard is protocol.imap.compress_memory_guard: auto or
	// disabled.
	CompressMemoryGuard string
}

// liveSession tracks one active proxied session for kick support.
type liveSession struct {
	id          string
	user        string
	backendConn net.Conn
	// clientConn is the other leg, and a kick must close both: a client that
	// says nothing for minutes would otherwise keep the proxy alive (#1366).
	clientConn net.Conn
	// backendIP and proto are what the director was told, kept so the session
	// can be announced again when the director that heard it dies (#1393).
	backendIP string
	proto     string
	// kicked says close ended it on purpose: a broken leg is not resumed.
	kicked atomic.Bool
	// leave, set while the resumable proxy carries the session, moves it off
	// a backend the director removed and says whether it goes on (#3043).
	// Under the server's sessMu.
	leave func() bool
}

// watchConn is the persistent director connection. LOOKUP rides it too, the
// reply routed by request id, which spares every login a dial and handshake.
type watchConn struct {
	mu sync.Mutex
	c  *proto.Conn

	pendMu  sync.Mutex
	pending map[string]chan string
	closed  bool // set by failPending; a later lookup must not wait on it
}

// awaitReply registers id and returns the channel its reply will arrive on.
func (w *watchConn) awaitReply(id string) chan string {
	ch := make(chan string, 1)
	w.pendMu.Lock()
	if w.closed {
		w.pendMu.Unlock()
		close(ch)
		return ch
	}
	if w.pending == nil {
		w.pending = make(map[string]chan string)
	}
	w.pending[id] = ch
	w.pendMu.Unlock()
	return ch
}

func (w *watchConn) forgetReply(id string) {
	w.pendMu.Lock()
	delete(w.pending, id)
	w.pendMu.Unlock()
}

// deliver routes a reply to its waiter. Reports false when nobody is waiting;
// ordinary push lines fall through to the watch handling.
func (w *watchConn) deliver(id, line string) bool {
	w.pendMu.Lock()
	ch, ok := w.pending[id]
	if ok {
		delete(w.pending, id)
	}
	w.pendMu.Unlock()
	if !ok {
		return false
	}
	ch <- line
	return true
}

// failPending wakes every waiter when the connection dies; an in-flight login
// falls back to a fresh dial instead of waiting out its timeout.
func (w *watchConn) failPending() {
	w.pendMu.Lock()
	pending := w.pending
	w.pending = nil
	w.closed = true
	w.pendMu.Unlock()
	for _, ch := range pending {
		close(ch)
	}
}

// lookup performs a LOOKUP over the persistent connection.
func (w *watchConn) lookup(id, username, tag, protoName string, timeout time.Duration) (proto.LookupResult, error) {
	ch := w.awaitReply(id)

	w.mu.Lock()
	err := w.c.WriteLine(proto.LookupRequestLine(id, username, tag, protoName))
	w.mu.Unlock()
	if err != nil {
		w.forgetReply(id)
		return proto.LookupResult{}, fmt.Errorf("director lookup: write: %w", err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case line, ok := <-ch:
		if !ok {
			return proto.LookupResult{}, errWatchClosed
		}
		return proto.ParseLookupReply(line)
	case <-timer.C:
		w.forgetReply(id)
		return proto.LookupResult{}, fmt.Errorf("director lookup: timed out after %s", timeout)
	}
}

// errWatchClosed means the watch connection dropped while a lookup was in
// flight. Safe to retry on a fresh connection: LOOKUP is a read.
var errWatchClosed = errors.New("director watch connection closed")

// Timing is the login section's bounds and paces, as durations.
type Timing struct {
	PreAuth             time.Duration // pre_auth_timeout
	AuthHandshakePoll   time.Duration // auth_handshake_poll_ms
	ClientGoneGrace     time.Duration // client_gone_grace
	DirectorLookup      time.Duration // director_lookup_timeout; a wedged watch falls back to a dial
	DirectorBackoffMin  time.Duration // director_reconnect_backoff_min
	DirectorBackoffMax  time.Duration // director_reconnect_backoff_max
	KickReconnect       time.Duration // kick_reconnect_delay_ms
	CompressGuard       time.Duration // compress_guard_refresh_ms
	CompressQuiet       time.Duration // compress_quiet_ms
	CompressMemoryShare float64       // compress_memory_share
	BackendReroutes     int           // backend_reroutes; a re-LOOKUP naming the same dead pod stops it anyway (#782)
}

// TimingFrom reads the login section.
func TimingFrom(c config.LoginConfig) Timing {
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	return Timing{
		PreAuth:             sec(c.PreAuthTimeout),
		AuthHandshakePoll:   ms(c.AuthHandshakePollMs),
		ClientGoneGrace:     sec(c.ClientGoneGrace),
		DirectorLookup:      sec(c.DirectorLookupTimeout),
		DirectorBackoffMin:  sec(c.DirectorReconnectBackoffMin),
		DirectorBackoffMax:  sec(c.DirectorReconnectBackoffMax),
		KickReconnect:       ms(c.KickReconnectDelayMs),
		CompressGuard:       ms(c.CompressGuardRefreshMs),
		CompressQuiet:       ms(c.CompressQuietMs),
		CompressMemoryShare: c.CompressMemoryShare,
		BackendReroutes:     c.BackendReroutes,
	}
}

func (w *watchConn) sessionOpen(sessID, username, backendIP, protoName string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.c.WriteLine(fmt.Sprintf("SESSION-OPEN\t%s\t%s\t%s\t%s", sessID, proto.TabEscape(username), backendIP, protoName))
}

// Framed START ... END so a truncated list is not mistaken for a complete
// one: applying half of it would erase live sessions.
func (w *watchConn) sessionSyncStart() {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.c.WriteLine("SESSION-SYNC-START")
}

func (w *watchConn) sessionSyncChunk(ids []string) {
	if len(ids) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.c.WriteLine("SESSION-SYNC\t" + strings.Join(ids, "\t"))
}

func (w *watchConn) sessionSyncEnd() {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.c.WriteLine("SESSION-SYNC-END")
}

func (w *watchConn) sessionClose(sessID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.c.WriteLine(fmt.Sprintf("SESSION-CLOSE\t%s", sessID))
}

func (w *watchConn) pong() {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.c.WriteLine("PONG")
}

// sessionIDAlphabet is the 52-character Postfix set. 'z' separates the time
// and sequence parts, so the sequence uses only the first 51.
const sessionIDAlphabet = "0123456789BCDFGHJKLMNPQRSTVWXYZbcdfghjklmnpqrstvwxyz"

// encodeSessionPart encodes n in the given alphabet, left-padding with
// alphabet[0] to at least minLen characters.
func encodeSessionPart(n uint64, alphabet string, minLen int) string {
	base := uint64(len(alphabet))
	var buf [20]byte
	pos := len(buf)
	for n > 0 {
		pos--
		buf[pos] = alphabet[n%base]
		n /= base
	}
	for len(buf)-pos < minLen {
		pos--
		buf[pos] = alphabet[0]
	}
	return string(buf[pos:])
}

// Server is the login proxy server.
type Server struct {
	waitLimitOnce sync.Once
	waitLimit     int64
	opts          Options
	reqID         atomic.Uint64
	sessSeq       atomic.Uint64
	seed          string // 4 base51 chars, random per Server instance

	sessMu sync.RWMutex
	// announceMu orders what the director hears: a list can never be built
	// before a session exists and sent after its SESSION-OPEN (#1393).
	announceMu sync.Mutex
	sessions   map[string][]*liveSession // username → active sessions
	// handshakes are the logins between their LOOKUP and the backend's
	// greeting, for a RING-CHANGE down push to reach (#3049).
	hsMu       sync.Mutex
	handshakes map[*handshake]struct{}

	watchMu sync.RWMutex
	watch   *watchConn // persistent director connection for push notifications

	// Shared auth client: the wire carries a request id, so logins multiplex
	// over one connection. Lazy, since the pod may start before the service.
	authMu sync.Mutex
	authCl *authclient.Client

	// Shared warden pool: every command carries the session id, so a small
	// fixed pool serves them all. Lazy, like the auth client.
	wardenMu   sync.Mutex
	wardenPool *warden.Pool

	// Graceful-drain state: Shutdown closes the listeners and waits; draining
	// turns the resulting Accept error into a clean return.
	drainMu   sync.Mutex
	listeners []net.Listener
	draining  bool
	inflight  sync.WaitGroup

	// guard refuses COMPRESS when memory runs short; nil watches nothing.
	guard *memGuard
}

// authClient returns the shared yarilo-auth client, dialling it on first use.
// A dial failure leaves the field nil so the next login retries.
func (s *Server) authClient() (*authclient.Client, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authCl != nil {
		return s.authCl, nil
	}
	cl, err := authclient.Dial(s.opts.AuthAddr, s.opts.AuthTLS, s.opts.AuthClient)
	if err != nil {
		return nil, err
	}
	s.authCl = cl
	return cl, nil
}

// wardenClient returns the shared warden pool, creating it on first use.
// The pool dials lazily; a dial error surfaces on the first command.
func (s *Server) wardenClient() *warden.Pool {
	s.wardenMu.Lock()
	defer s.wardenMu.Unlock()
	if s.wardenPool == nil {
		s.wardenPool = warden.NewPool(s.opts.WardenAddr, s.opts.WardenTLS, s.opts.WardenConns, s.opts.WardenClient)
	}
	return s.wardenPool
}

func (s *Server) closeWardenPool() {
	s.wardenMu.Lock()
	pool := s.wardenPool
	s.wardenPool = nil
	s.wardenMu.Unlock()
	if pool != nil {
		pool.Close()
	}
}

func (s *Server) closeAuthClient() {
	s.authMu.Lock()
	cl := s.authCl
	s.authCl = nil
	s.authMu.Unlock()
	if cl != nil {
		_ = cl.Close()
	}
}

func (s *Server) transientRetries() int { return max(s.opts.TransientRetries, 0) }

// transientReloginCap is the client-side re-LOGIN budget per connection,
// distinct from transientRetries, the per-hop internal budget.
func (s *Server) transientReloginCap() int { return max(s.opts.TransientReloginCap, 0) }

// newSessionID returns a Postfix-style long queue ID. The per-Server seed
// makes it unique across pods; 'z' stays the unambiguous separator.
func (s *Server) newSessionID() string {
	now := time.Now()
	secs := uint64(now.Unix())
	usec := uint64(now.Nanosecond() / 1000)
	seq := s.sessSeq.Add(1)
	return encodeSessionPart(secs, sessionIDAlphabet, 6) +
		encodeSessionPart(usec, sessionIDAlphabet, 4) +
		"z" +
		s.seed +
		encodeSessionPart(seq, sessionIDAlphabet[:51], 1)
}

// New creates a Server.
func New(opts Options) *Server {
	var b [3]byte
	_, _ = crand.Read(b[:])
	seed := uint64(b[0])<<16 | uint64(b[1])<<8 | uint64(b[2])
	opts.ExtTLS, opts.StarttlsTLS = recordHello(opts.ExtTLS), recordHello(opts.StarttlsTLS)
	srv := &Server{
		opts:     opts,
		seed:     encodeSessionPart(seed, sessionIDAlphabet[:51], 4),
		sessions: make(map[string][]*liveSession),
	}
	if srv.compressOffered() {
		srv.guard = newMemGuard(opts.CompressMemoryGuard, opts.Timing.CompressGuard, opts.Timing.CompressMemoryShare)
	}
	return srv
}

// Serve accepts connections on ln until the listener is closed.
func (s *Server) Serve(ln net.Listener) error {
	if s.opts.HAProxy {
		timeout := s.opts.HAProxyTimeout
		ln = &proxyproto.Listener{
			Listener:          ln,
			ConnPolicy:        haProxyPolicy(s.opts.HAProxyNets),
			ReadHeaderTimeout: timeout,
		}
	}
	s.drainMu.Lock()
	if s.draining {
		s.drainMu.Unlock()
		_ = ln.Close()
		return nil
	}
	s.listeners = append(s.listeners, ln)
	s.drainMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.startKickSubscriber(ctx)
	for {
		conn, err := ln.Accept()
		if err != nil {
			s.drainMu.Lock()
			draining := s.draining
			s.drainMu.Unlock()
			if draining {
				return nil // listener closed by Shutdown - clean stop
			}
			return fmt.Errorf("login: accept: %w", err)
		}
		s.inflight.Add(1)
		go func() {
			defer s.inflight.Done()
			s.handleConn(conn)
		}()
	}
}

// Shutdown stops accepting and waits for in-flight sessions until ctx
// expires; whatever is left goes with the process. Idempotent.
func (s *Server) Shutdown(ctx context.Context) error {
	s.drainMu.Lock()
	if s.draining {
		s.drainMu.Unlock()
		return nil
	}
	s.draining = true
	lns := s.listeners
	s.listeners = nil
	s.drainMu.Unlock()
	for _, ln := range lns {
		_ = ln.Close()
	}
	done := make(chan struct{})
	go func() { s.inflight.Wait(); close(done) }()
	select {
	case <-done:
		s.closeAuthClient()
		s.closeWardenPool()
		return nil
	case <-ctx.Done():
		s.closeAuthClient()
		s.closeWardenPool()
		return ctx.Err() // grace expired with sessions still live
	}
}

// loginOutcome is the result of one login pass: proxy, close, or keep the
// connection open for the client to retry.
type loginOutcome int

const (
	outcomeDone  loginOutcome = iota // authenticated and brought up; proxy it
	outcomeClose                     // fatal (bad-password exhausted, over limit); close
	outcomeRetry                     // transient; a tagged NO is sent, keep the connection for a re-LOGIN
)

// established is what a successful login pass hands back to handleConn to
// proxy and own for the session's lifetime.
type established struct {
	bs *backendSession
	// user is the identity the auth service resolved, not the string typed:
	// everything keyed by identity reads it here, once (#1306).
	user          string
	releaseWarden func() // warden heartbeat-cancel + Disconnect; nil when warden is disabled
	// tag, clientIP and localIP are what a resume asks the director and
	// yarilo-auth with; ticket is the resume ticket of the login.
	tag, clientIP, localIP, ticket string
}

func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close()
	preAuthDeadline := time.Now().Add(s.opts.Timing.PreAuth)
	conn.SetDeadline(preAuthDeadline) //nolint:errcheck

	remoteAddr := conn.RemoteAddr().String()
	// Behind a trusted PROXY header this is the destination it names.
	localIP := loginproto.LocalIP(conn)
	clientIP, remotePort, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		clientIP = remoteAddr
		remotePort = ""
	}

	sessID := s.newSessionID()
	// A peer the proxy trusts to forward addresses is a proxy: its logins are
	// not tarpitted or penalised for the clients behind it.
	peerIP, _ := hostPort(realConn(conn).RemoteAddr())
	noPenalty := ipInNets(peerIP, s.opts.XClientNets)
	defer helloHashes.Delete(conn)
	log := slog.With("sid", sessID, "proto", string(s.opts.Protocol), "remote_ip", clientIP, "remote_port", remotePort)
	log.Info("login: connect")

	// Implicit-TLS upgrade (IMAPS / POP3S / Submissions).
	if s.opts.ExtTLS != nil {
		tlsStart := time.Now()
		tlsConn := tls.Server(conn, s.opts.ExtTLS)
		if err := tlsConn.HandshakeContext(context.Background()); err != nil {
			log.Debug("login: tls handshake", "err", err)
			s.incResult("tls_error")
			return
		}
		s.observePhase(phaseTLSHandshake, tlsStart)
		conn = tlsConn
	}

	// The greeting offers what the auth service announces, and nothing of the
	// proxy's own guess: until a handshake exists the client waits (owner,
	// 2026-12-05; #2830). A connection that never gets one ends on the
	// pre-auth deadline.
	if !s.waitForAuthHandshake(conn, preAuthDeadline, log) {
		s.incResult("auth_unavailable")
		return
	}

	rd := bufio.NewReaderSize(conn, 4096)

	// Extract preamble: speak the protocol pre-auth exchange to collect credentials.
	// authConn/authRd may be TLS-upgraded from the original conn/rd if STARTTLS happened.
	preambleStart := time.Now()
	pre, authConn, authRd, err := extractPreamble(conn, rd, s.opts.Protocol, s.opts.StarttlsTLS, s.opts, relayContext{dial: s.authClient, sessionID: sessID, noPenalty: noPenalty})
	if err != nil {
		log.Debug("login: preamble", "err", err)
		s.incResult("preamble_error")
		return
	}
	s.observePhase(phasePreamble, preambleStart)

	// attempt runs one authenticate→route→bring-up pass, releasing whatever it
	// acquired on a transient failure so the client may LOGIN again.
	var est *established
	attempt := func() (loginOutcome, *established) {
		// committed flips only on a successful bring-up; until then the unwind
		// releases the warden slot, afterwards handleConn owns it.
		committed := false
		var releaseWarden func()
		defer func() {
			if !committed && releaseWarden != nil {
				releaseWarden()
			}
		}()

		// Authenticate via yarilo-auth: passdb chain, brute-force penalty, token issuance.
		if s.opts.AuthAddr == "" {
			// Permanent misconfiguration, not a transient blip: close rather than
			// hold the socket open for the re-login budget.
			log.Error("login: auth_addr not configured")
			// Closing path: announce the close, not a keep-open transient code.
			writeProtoClose(authConn, s.opts.Protocol, "service temporarily unavailable")
			s.incResult("unavailable")
			return outcomeClose, nil
		}
		// Shared multiplexed client - no per-login handshake. The phase metric
		// reads ~0 except on the first login after a pod start or auth reconnect.
		authDialStart := time.Now()
		var authCl *authclient.Client
		for attempt := 0; ; attempt++ {
			var derr error
			authCl, derr = s.authClient()
			if derr == nil {
				break
			}
			if attempt >= s.transientRetries() {
				log.Error("login: yarilo-auth dial", "addr", s.opts.AuthAddr, "attempts", attempt+1, "err", derr)
				writeProtoError(authConn, s.opts.Protocol, pre.cmdTag, imapCodeUnavailable, "service temporarily unavailable")
				// Observed on failure too: a timed-out dial must show in the
				// histogram.
				s.observePhase(phaseAuthDial, authDialStart)
				s.incTransientExhausted(stageAuthDial)
				s.incResult("unavailable")
				return outcomeRetry, nil
			}
			log.Warn("login: yarilo-auth dial failed, retrying", "addr", s.opts.AuthAddr, "attempt", attempt+1, "err", derr)
			s.incTransientRetry(stageAuthDial)
			time.Sleep(s.opts.TransientRetryBackoff)
		}
		s.observePhase(phaseAuthDial, authDialStart)

		// The connection stays open after a bad password, up to maxAuthAttempts;
		// the last one is answered and then announced closed.
		maxAuthAttempts := authAttemptLimit(s.opts)
		var authResult *authclient.AuthResult
		for attempt := 1; ; attempt++ {
			// The one place a forwarded address replaces the socket IP, and only
			// from a trusted peer; at the loop top so a later forward counts.
			if pre.forwardIP != "" && clientIP != pre.forwardIP {
				if ipInNets(clientIP, s.opts.XClientNets) {
					log = log.With("orig_ip", clientIP, "fwd_ip", pre.forwardIP, "fwd_port", pre.forwardPort, "fwd_via", pre.forwardSource)
					log.Info("login: client ip forwarded")
					clientIP = pre.forwardIP
				} else if pre.forwardSource == "xclient" {
					// An untrusted peer claiming to be a proxy is an anomaly.
					log.Warn("login: ignoring XCLIENT from untrusted peer", "peer_ip", clientIP, "claimed_ip", pre.forwardIP)
					pre.forwardIP = ""
				} else {
					// Bare IMAP ID with x-originating-ip is routine MUA chatter;
					// Debug to avoid log spam.
					log.Debug("login: ignoring forwarded ID from untrusted peer", "peer_ip", clientIP, "claimed_ip", pre.forwardIP)
					pre.forwardIP = ""
				}
			}

			var aerr error
			// A relayed exchange already proved the identity and has no password
			// to re-send: a second call would be a second verdict (#1733).
			if pre.authResult != nil {
				authResult = pre.authResult
			}
			// Retry temp-fails here rather than surfacing a passdb blip. Safe to
			// repeat: internal failures do not touch the auth-penalty counter.
			for tfAttempt := 0; pre.authResult == nil; tfAttempt++ {
				authStart := time.Now()
				authResult, aerr = authCl.AuthenticateAs(pre.authzid, pre.username, pre.password, wardenService(s.opts.Protocol), clientIP, localIP, sessID,
					authOrigin(authConn, pre.clientID, noPenalty, forwardedPort(clientIP, pre))...)
				// One observation per attempt: each is its own round-trip.
				s.observePhase(phaseAuth, authStart)
				if !errors.Is(aerr, authclient.ErrTempFail) {
					break
				}
				if tfAttempt >= s.transientRetries() {
					log.Warn("login: auth temp fail", "user", pre.username, "attempts", tfAttempt+1, "result", "fail")
					writeProtoError(authConn, s.opts.Protocol, pre.cmdTag, imapCodeUnavailable, "service temporarily unavailable")
					s.incTransientExhausted(stageAuth)
					s.incResult("unavailable")
					return outcomeRetry, nil
				}
				log.Warn("login: auth temp fail, retrying", "user", pre.username, "attempt", tfAttempt+1)
				s.incTransientRetry(stageAuth)
				time.Sleep(s.opts.TransientRetryBackoff)
			}

			authFailed := aerr != nil
			if aerr == nil {
				if authResult.Nologin {
					log.Info("login: auth", "user", pre.username, "result", "fail", "reason", "nologin", "attempt", attempt)
					authFailed = true
				} else if authResult.AllowNets != "" && !checkAllowNets(clientIP, authResult.AllowNets) {
					log.Info("login: auth", "user", pre.username, "result", "fail", "reason", "ip_not_in_allow_nets", "attempt", attempt)
					authFailed = true
				}
			} else {
				log.Info("login: auth", "user", pre.username, "result", "fail", "attempt", attempt)
			}

			if !authFailed {
				log.Info("login: auth", "user", pre.username, "result", "ok", "attempt", attempt)
				// The backend's preamble verifies this token: dialling without
				// one blames the backend for the auth service's answer (#1733).
				if authResult != nil && authResult.Token == "" {
					log.Error("login: auth returned no session token; refusing before the backend",
						"user", pre.username, "result", "fail")
					writeProtoError(authConn, s.opts.Protocol, pre.cmdTag, imapCodeUnavailable, "service temporarily unavailable")
					s.incResult("unavailable")
					return outcomeClose, nil
				}
				break
			}

			// The service's reason, a policy server's message, is for the client.
			reason := authclient.RefusalReason(aerr)
			if attempt >= maxAuthAttempts || !isRetriableProtocol(s.opts.Protocol) {
				// Tagged NO [AUTHENTICATIONFAILED] then * BYE: the last LOGIN must
				// get a tagged reply before the close announcement.
				writeProtoError(authConn, s.opts.Protocol, pre.cmdTag, imapCodeAuthenticationFail, orDefault(reason, "Too many failed authentications"))
				writeProtoClose(authConn, s.opts.Protocol, "closing")
				return outcomeClose, nil
			}
			writeProtoError(authConn, s.opts.Protocol, pre.cmdTag, imapCodeAuthenticationFail, orDefault(reason, "Authentication failed."))

			var retryExtTLS *tls.Config
			if _, ok := authConn.(*tls.Conn); !ok {
				retryExtTLS = s.opts.StarttlsTLS
			}
			pre, authConn, authRd, err = continueAuth(authConn, authRd, retryExtTLS, s.opts.Protocol, s.opts, relayContext{dial: s.authClient, sessionID: sessID, noPenalty: noPenalty})
			if err != nil {
				log.Debug("login: preamble retry", "err", err)
				return outcomeClose, nil
			}
			log.Info("login: auth retry", "user", pre.username, "attempt", attempt+1)
		}

		// The session belongs to the resolved identity, not the typed string:
		// they differ for a master login, and the backend's VERIFY knows it.
		authUser := resolvedIdentity(authResult, pre.username)
		if authUser != pre.username {
			log.Info("login: acting as the resolved identity",
				"claimed", pre.username, "user", authUser)
		}

		proxyTimeout, perr := s.proxyTimeout(authResult)
		if perr != nil {
			log.Error("login: auth service returned an invalid proxy_timeout value",
				"user", authUser, "value", authResult.Userdb.ProxyTimeout, "err", perr)
			writeProtoError(authConn, s.opts.Protocol, pre.cmdTag, imapCodeUnavailable, "backend unavailable")
			s.incResult("unavailable")
			return outcomeRetry, nil
		}

		// From before the LOOKUP: a removal that comes after its answer must
		// still reach this login (#3049).
		hs := s.beginHandshake()
		defer s.endHandshake(hs)
		// Find backend address: fixed addr (standalone) or director LOOKUP.
		// tag is hoisted so the fast-fail re-route below can re-LOOKUP with it.
		var backendAddr, tag string
		if s.opts.BackendAddr != "" {
			backendAddr = s.opts.BackendAddr
		} else {
			// Per-user director_tag from passdb/userdb wins over the static Tag
			// config, so a shared login fleet can route users to different pools.
			tag = s.opts.Tag
			if authResult.DirectorTag != "" {
				tag = authResult.DirectorTag
			}
			var err error
			lookupStart := time.Now()
			backendAddr, err = s.directorLookupWithHold(authUser, tag, log)
			s.observePhase(phaseDirectorLookup, lookupStart)
			if err != nil {
				log.Warn("login: director lookup failed", "user", pre.username, "err", err)
				writeProtoError(authConn, s.opts.Protocol, pre.cmdTag, imapCodeUnavailable, "backend unavailable")
				s.incResult("unavailable")
				return outcomeRetry, nil
			}
		}

		// Warden connection limit check over the shared pool (no per-session
		// dial); the phase metric measures one round trip.
		if s.opts.WardenAddr != "" {
			wardenStart := time.Now()
			ap := s.wardenClient()
			svc := wardenService(s.opts.Protocol)
			limits := warden.UserLimits{UserIP: authResult.MaxUserIPConnections, User: authResult.MaxUserConnections}
			cerr := ap.ConnectLimits(sessID, authUser, clientIP, svc, limits)
			s.observePhase(phaseWardenConnect, wardenStart)
			switch {
			case errors.Is(cerr, warden.ErrTooManyConns):
				log.Warn("login: warden", "user", pre.username, "result", "fail", "reason", "too_many_connections")
				// The code, then the announcement: a close is said with a BYE,
				// not by dropping the socket after the tagged NO (#928).
				writeProtoError(authConn, s.opts.Protocol, pre.cmdTag, imapCodeLimit, "too many connections")
				writeProtoClose(authConn, s.opts.Protocol, "closing")
				return outcomeClose, nil
			case cerr != nil:
				log.Error("login: warden connect failed", "addr", s.opts.WardenAddr, "err", cerr)
				if !s.opts.WardenFailOpen {
					writeProtoError(authConn, s.opts.Protocol, pre.cmdTag, imapCodeUnavailable, "service temporarily unavailable")
					s.incResult("unavailable")
					return outcomeRetry, nil
				}
			default:
				log.Info("login: warden", "user", pre.username, "result", "ok")
				// #814: record the routed backend in warden so `who` can scope to the
				// local backend. Best-effort.
				if beIP, _, splitErr := net.SplitHostPort(backendAddr); splitErr == nil {
					if berr := ap.Backend(sessID, beIP); berr != nil {
						log.Debug("login: warden backend push", "err", berr)
					}
				}
			}
			// Renewed whether or not the CONNECT got through: a session let in
			// while the warden was unreachable is registered by its first
			// renewal after the warden is back (#2820).
			renewal := warden.Renew(ap.SessionTTL(),
				func() (bool, error) { return ap.Heartbeat(sessID) },
				func() error { return ap.ConnectLimits(sessID, authUser, clientIP, svc, limits) })
			// Only the registration is released; the pool outlives it. Held in
			// a closure so either owner can run it exactly once (#896).
			releaseWarden = func() {
				renewal.Stop()
				if err := ap.Disconnect(sessID, authUser, clientIP, svc); err != nil {
					log.Debug("login: warden disconnect", "err", err)
				}
			}
		}

		// Dial, preamble and greeting retry as one unit: a failed greeting
		// leaves the connection unusable, and the next try may reroute (#896).
		backendDialStart := time.Now()
		var bs *backendSession
		retries := s.transientRetries()
		// One deadline over every attempt, pauses included (#926, #927).
		deadline := backendDialStart.Add(proxyTimeout)
		for attempt := 0; ; attempt++ {
			var berr error
			// A re-route answers for the next attempt and the log too (#2255).
			bs, backendAddr, berr = s.openRoutedSession(hs, pre, authResult, authUser, tag, backendAddr, clientIP, sessID, deadline, log)
			if berr == nil {
				break
			}
			if attempt >= retries || time.Until(deadline) <= s.opts.TransientRetryBackoff {
				log.Error("login: backend session failed", "addr", backendAddr, "attempts", attempt+1, "err", berr)
				s.observePhase(phaseBackendDial, backendDialStart)
				s.incTransientExhausted(stageBackendSession)
				writeProtoError(authConn, s.opts.Protocol, pre.cmdTag, imapCodeUnavailable, "backend unavailable")
				s.incResult("unavailable")
				return outcomeRetry, nil
			}
			log.Warn("login: backend session failed, retrying", "addr", backendAddr, "attempt", attempt+1, "err", berr)
			s.incTransientRetry(stageBackendSession)
			time.Sleep(s.opts.TransientRetryBackoff)
		}
		s.observePhase(phaseBackendDial, backendDialStart)

		committed = true
		return outcomeDone, &established{bs: bs, user: authUser, releaseWarden: releaseWarden,
			tag: tag, clientIP: clientIP, localIP: localIP, ticket: authResult.ResumeTicket}
	}

	// A transient failure returns to the pre-auth loop on the same connection,
	// sparing a handshake; capped so a wedged backend cannot pile up (#896).
	for reloginCount := 0; ; {
		outcome, e := attempt()
		if outcome == outcomeDone {
			est = e
			break
		}
		if outcome == outcomeClose {
			return
		}
		// outcomeRetry.
		reloginCount++
		if reloginCount >= s.transientReloginCap() {
			// The budget is spent: announce the close rather than drop the
			// socket after a NO that said the connection stays (#928).
			writeProtoClose(authConn, s.opts.Protocol, "too many transient failures, closing")
			return
		}
		var retryExtTLS *tls.Config
		if _, ok := authConn.(*tls.Conn); !ok {
			retryExtTLS = s.opts.StarttlsTLS
		}
		var cerr error
		pre, authConn, authRd, cerr = continueAuth(authConn, authRd, retryExtTLS, s.opts.Protocol, s.opts, relayContext{dial: s.authClient, sessionID: sessID, noPenalty: noPenalty})
		if cerr != nil {
			log.Debug("login: transient re-login: client did not retry", "err", cerr)
			return
		}
		log.Info("login: transient re-login", "attempt", reloginCount+1)
	}

	backendConn, backendRd, backendAddr, backendCaps := est.bs.conn, est.bs.rd, est.bs.addr, est.bs.caps
	defer backendConn.Close()
	if est.releaseWarden != nil {
		defer est.releaseWarden()
	}

	// Before the session is registered, announced or counted: a declined one is
	// not up, and one session carries one result (#1776).
	if est.bs.refusal != "" {
		// Counted before the client is told: the reply is what a watcher waits
		// on, and a counter raised after it cannot be waited on (#1826).
		s.incResult("backend_declined")
		io.WriteString(authConn, est.bs.refusal) //nolint:errcheck
		log.Info("login: backend declined the session", "user", pre.username,
			"backend", backendAddr, "result", "backend_declined")
		return
	}

	// Registered once it is up, under the identity it acts as: a master session
	// filed under the typed string is invisible to every kick (#1306).
	backendIP, _, _ := net.SplitHostPort(backendAddr)
	sess := &liveSession{
		id: sessID, user: est.user, backendConn: backendConn, clientConn: authConn,
		backendIP: backendIP, proto: s.opts.Protocol.Base(),
	}
	s.announceMu.Lock()
	s.sessMu.Lock()
	s.sessions[est.user] = append(s.sessions[est.user], sess)
	s.sessMu.Unlock()
	defer func() {
		s.sessMu.Lock()
		list := s.sessions[est.user]
		for i, v := range list {
			if v == sess {
				s.sessions[est.user] = append(list[:i], list[i+1:]...)
				break
			}
		}
		s.sessMu.Unlock()
	}()

	s.announceSessionLocked(sess)
	s.announceMu.Unlock()
	// Closed through whichever watch connection is current then: a captured one
	// is dead after a reconnect, and the close would be lost (#1393).
	defer s.announceSessionClose(sessID)

	log.Info("login: session routed", "user", pre.username, "backend", backendAddr, "result", "ok")
	s.incResult("ok")

	// Auth is confirmed - tell the client before entering proxy mode.
	writeProtoAuthOK(authConn, s.opts.Protocol, pre.cmdTag, backendCaps)

	authConn.SetDeadline(time.Time{})    //nolint:errcheck
	backendConn.SetDeadline(time.Time{}) //nolint:errcheck

	proto := string(s.opts.Protocol)
	sessionsGauge.WithLabelValues(proto).Inc()
	if s.resumeOn() && (est.bs.demux == nil || est.ticket == "") {
		why := "no_ticket"
		if est.bs.demux == nil {
			why = "no_mux"
		}
		sessionsUnresumable.WithLabelValues(proto, why).Inc()
		log.Debug("login: session is not resumable", "user", est.user, "session", sess.id, "reason", why)
	}
	switch {
	case est.bs.demux != nil && s.resumeOn() && est.ticket != "" && s.opts.Protocol == ProtocolManageSieve:
		s.proxySieveResumable(authRd, authConn, est.bs, sess, est, log)
	case est.bs.demux != nil && s.resumeOn() && est.ticket != "" && s.isPOP3():
		s.proxyPOP3Resumable(authRd, authConn, est.bs, sess, est, log)
	case est.bs.demux != nil && s.resumeOn() && est.ticket != "":
		s.proxyResumable(authRd, authConn, est.bs, sess, est, log)
	case est.bs.demux != nil:
		s.proxyMux(authRd, authConn, est.bs, pre.username)
	default:
		biProxy(s.opts.Timing.ClientGoneGrace, authRd, authConn, backendRd, backendConn, func() { backendConn.Close() })
	}
	sessionsGauge.WithLabelValues(proto).Dec()
	log.Info("login: disconnect", "user", pre.username)
}

// directorLookup dials yarilo-director, issues a LOOKUP restricted to tag,
// and returns the backend address.
func (s *Server) directorLookup(username, tag string) (string, error) {
	id := fmt.Sprintf("%d", s.reqID.Add(1))

	// The persistent connection when there is one; otherwise dial, so a login
	// never waits on the watch being up (#878).
	s.watchMu.RLock()
	wc := s.watch
	s.watchMu.RUnlock()
	if wc != nil {
		result, lerr := wc.lookup(id, username, tag, s.opts.Protocol.Base(), s.opts.Timing.DirectorLookup)
		if lerr == nil {
			return s.applyBackendPort(result.Addr), nil
		}
		// A dead connection or a hold is not a reason to skip the fallback path
		// for the former; a hold must propagate unchanged so the caller retries.
		if !errors.Is(lerr, errWatchClosed) {
			return "", lerr
		}
	}

	return s.directorLookupDial(id, username, tag)
}

// applyBackendPort overrides the ring port the director returns with the
// component's configured backend port.
func (s *Server) applyBackendPort(addr string) string {
	if s.opts.BackendPort <= 0 {
		return addr
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return net.JoinHostPort(host, fmt.Sprintf("%d", s.opts.BackendPort))
}

// directorLookupDial is the fallback: one connection for one lookup.
func (s *Server) directorLookupDial(id, username, tag string) (string, error) {
	var c *proto.Conn
	var err error
	if s.opts.DirectorTLS != nil {
		c, err = proto.DialTLS(s.opts.DirectorAddr, s.opts.LocalIP, 0, s.opts.DirectorTLS, s.opts.DirectorDialTimeout)
	} else {
		c, err = proto.Dial(s.opts.DirectorAddr, s.opts.LocalIP, 0, s.opts.DirectorDialTimeout)
	}
	if err != nil {
		return "", fmt.Errorf("director dial: %w", err)
	}
	defer c.Close()

	result, err := c.Lookup(id, username, tag, s.opts.Protocol.Base())
	if err != nil {
		return "", fmt.Errorf("director lookup: %w", err)
	}
	return s.applyBackendPort(result.Addr), nil
}

func (s *Server) maxLookupHolds() int { return max(s.opts.LookupHoldMax, 0) }

func (s *Server) lookupHoldBackoff() time.Duration { return max(s.opts.LookupHoldBackoff, 0) }

// directorLookupWithHold retries a LOOKUP held by a confirmed kick, bounded;
// anything else returns at once (#847).
func (s *Server) directorLookupWithHold(username, tag string, log *slog.Logger) (string, error) {
	maxHolds, backoff := s.maxLookupHolds(), s.lookupHoldBackoff()
	for attempt := 0; ; attempt++ {
		addr, err := s.directorLookup(username, tag)
		if err == nil || !errors.Is(err, proto.ErrLookupHold) {
			return addr, err
		}
		if attempt >= maxHolds {
			return "", err
		}
		log.Debug("login: director holding lookup (user kill in progress), retrying", "user", username, "attempt", attempt+1)
		time.Sleep(backoff)
	}
}

// backendSession is a backend connection that completed the preamble handshake
// and, for submission, its EHLO exchange.
type backendSession struct {
	conn net.Conn
	rd   *bufio.Reader
	addr string
	caps string
	// refusal is the backend's own answer when it declined the session; the
	// client gets it as the reply to PASS/AUTH.
	refusal string
	// demux reads the backend's stream when it took the multiplexed one.
	demux *loginproto.Demux
	// canResume says the backend sends snapshots and takes RESUME; noSnap is
	// a NOSNAP it sent at the start.
	canResume bool
	noSnap    string
	// listing is the POP3 listing the backend sent before its greeting.
	listing []byte
}

// openBackendSession brings a session up to the point the client may be told
// it succeeded; every failure closes the connection, so a caller may retry.

// proxyTimeout is the user's proxy_timeout, else the configured one; an
// unreadable user value is an error, not the global one.
func (s *Server) proxyTimeout(res *authclient.AuthResult) (time.Duration, error) {
	if res != nil && res.Userdb != nil {
		d, err := protocol.ParseProxyTimeout(res.Userdb.ProxyTimeout)
		if err != nil {
			return 0, err
		}
		if d > 0 {
			return d, nil
		}
	}
	return s.opts.ProxyTimeout, nil
}

// resolvedIdentity is what the service resolved, or the login string when it
// named nobody -- never an empty name claimed to the backend.
func resolvedIdentity(res *authclient.AuthResult, claimed string) string {
	if res != nil && res.Username != "" {
		return res.Username
	}
	return claimed
}

// openRoutedSession opens the backend session, and when the director removes
// the backend during the handshake, looks up again and tries the next one:
// at most login.backend_reroutes times, all under the one deadline (#3049).
func (s *Server) openRoutedSession(hs *handshake, pre *preamble, authResult *authclient.AuthResult, authUser, tag, addr, clientIP, sessID string, deadline time.Time, log *slog.Logger) (*backendSession, string, error) {
	for reroute := 0; ; reroute++ {
		bs, at, err := s.openBackendSession(hs, pre, authResult, authUser, tag, addr, clientIP, sessID, deadline, log)
		if !errors.Is(err, errBackendRemoved) {
			return bs, at, err
		}
		handshakesRemoved.WithLabelValues(string(s.opts.Protocol)).Inc()
		log.Debug("login: the director removed the backend during the handshake", "addr", at, "reroute", reroute)
		if s.opts.BackendAddr != "" || reroute >= s.opts.Timing.BackendReroutes || !time.Now().Before(deadline) {
			return nil, at, err
		}
		next, lerr := s.directorLookup(authUser, tag)
		if lerr != nil {
			return nil, at, fmt.Errorf("re-lookup after a removed backend: %w", lerr)
		}
		addr = next
	}
}

func (s *Server) openBackendSession(hs *handshake, pre *preamble, authResult *authclient.AuthResult, authUser, tag, addr, clientIP, sessID string, deadline time.Time, log *slog.Logger) (_ *backendSession, _ string, err error) {
	if hs.wasRemoved(addr) {
		return nil, addr, fmt.Errorf("%w: %s", errBackendRemoved, addr)
	}
	// A re-route re-LOOKUPs, so it takes the resolved identity (#782, #1306).
	conn, addr, err := s.dialBackendWithReroute(authUser, tag, addr, deadline, log)
	if err != nil {
		return nil, addr, fmt.Errorf("dial backend %s: %w", addr, err)
	}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	attached := hs.attach(conn, addr)
	defer hs.detach()
	if !attached {
		return nil, addr, fmt.Errorf("%w: %s", errBackendRemoved, addr)
	}
	// A removal that closes the connection fails the steps below; it is told
	// apart from a backend that failed them.
	defer func() {
		if !ok && !errors.Is(err, errBackendRemoved) && hs.wasRemoved(addr) {
			err = fmt.Errorf("%w: %s: %v", errBackendRemoved, addr, err)
		}
	}()

	conn.SetDeadline(deadline) //nolint:errcheck

	rd := bufio.NewReaderSize(conn, 4096)

	// Without a ticket the session cannot be resumed, so its snapshots would be
	// work for nothing. ManageSieve resumes without one.
	resume := s.resumeOn() && authResult.ResumeTicket != ""
	snap := resume && (s.isIMAP() || s.isPOP3())
	// The backend's PreambleListener reads this line and calls yarilo-auth VERIFY.
	pre2 := loginproto.Preamble{
		Addr:      clientIP,
		SessionID: sessID,
		// The identity the token was issued for: the backend's VERIFY compares
		// the two, and a name that merely resembles it fails (#1306).
		User:  authUser,
		Token: authResult.Token,
		Helo:  heloDomain(pre.ehloLine),
		Mux:   s.compressOffered() || resume,
		Snap:  snap,
	}
	// Only the user's own password opens the user's key: a master login
	// carries the master's, and a relayed mechanism none. A master login by
	// separator ("user*master") brings no authzid, so the auth answer says it.
	if s.opts.PasswordToBackend && pre.authzid == "" && pre.authResult == nil && pre.password != "" &&
		!masterLogin(authResult) {
		pre2.Password = []byte(pre.password)
	}
	if _, werr := io.WriteString(conn, pre2.Format()); werr != nil {
		return nil, addr, fmt.Errorf("send preamble: %w", werr)
	}

	// The greeting carries IMAP's post-auth capabilities; a backend that closes
	// here instead is reported, not dropped in silence.
	greetingStart := time.Now()
	var demux *loginproto.Demux
	var caps, refusal, noSnap string
	var canResume bool
	var listing []byte
	var gerr error
	switch {
	case pre2.Mux && s.isPOP3():
		var st *leg.Start
		if st, gerr = leg.ReadPOP3Start(rd, lineio.MaxClient); gerr == nil {
			demux, canResume, noSnap, listing = st.Demux, st.CanResume, st.NoSnap, st.Snap
			if strings.HasPrefix(st.Greeting, "-ERR") {
				refusal = st.Greeting
			}
		}
	case pre2.Mux && s.opts.Protocol == ProtocolManageSieve:
		var st *leg.Start
		if st, gerr = leg.ReadReplyStart(rd, lineio.MaxClient); gerr == nil {
			demux, canResume = st.Demux, st.CanResume
		}
	case pre2.Mux:
		demux, caps, canResume, noSnap, gerr = readMuxGreeting(rd)
	default:
		caps, refusal, gerr = readBackendGreeting(rd, s.opts.Protocol)
	}
	s.observePhase(phaseBackendPreamble, greetingStart)
	if gerr != nil {
		s.incResult("backend_rejected")
		return nil, addr, fmt.Errorf("backend rejected session: %w", gerr)
	}

	// SMTP submission: send EHLO so the backend has a HELO domain before the
	// client sends MAIL FROM through the proxy.
	if isSubmission(s.opts.Protocol) {
		ehlo := pre.ehloLine
		if ehlo == "" {
			ehlo = "EHLO yarilo-submission-login\r\n"
		}
		if _, werr := io.WriteString(conn, ehlo); werr != nil {
			return nil, addr, fmt.Errorf("smtp ehlo send: %w", werr)
		}
		for {
			line, rerr := lineio.ReadLine(rd, lineio.MaxClient)
			if rerr != nil {
				return nil, addr, fmt.Errorf("smtp ehlo response: %w", rerr)
			}
			if len(line) >= 4 && line[3] == '-' {
				continue
			}
			// Anything but 250 is a reply to something else; passing it as the
			// EHLO reply leaks the real one to the client, a reply behind (#2271).
			if !strings.HasPrefix(line, "250") {
				return nil, addr, fmt.Errorf("smtp ehlo response: %q", strings.TrimRight(line, "\r\n"))
			}
			break
		}
	}

	// Established: clear the bring-up deadline so the proxied session is not
	// bounded by it (handleConn clears deadlines again before proxying anyway).
	conn.SetDeadline(time.Time{}) //nolint:errcheck
	ok = true
	return &backendSession{conn: conn, rd: rd, addr: addr, caps: caps, refusal: refusal, demux: demux,
		canResume: canResume, noSnap: noSnap, listing: listing}, addr, nil
}

// dialBackendWithReroute reports a dead backend and re-LOOKUPs once. The same
// address back means the ring has not dropped it yet, so it stops (#782).
func (s *Server) dialBackendWithReroute(username, tag, addr string, deadline time.Time, log *slog.Logger) (net.Conn, string, error) {
	conn, err := dialBackendFn(addr, s.opts.BackendTLS, shareOf(deadline, s.opts.Timing.BackendReroutes+1), s.opts.BackendUserTimeout)
	if err == nil {
		return conn, addr, nil
	}
	// Standalone mode (fixed backend) has no director to re-route through.
	if s.opts.BackendAddr != "" {
		return nil, addr, err
	}
	for attempt := 0; attempt < s.opts.Timing.BackendReroutes; attempt++ {
		log.Warn("login: backend dial failed - reporting unreachable and re-looking-up", "addr", addr, "err", err)
		s.reportUnreachable(addr)
		newAddr, lerr := s.directorLookup(username, tag)
		if lerr != nil {
			return nil, addr, fmt.Errorf("re-lookup after unreachable: %w", lerr)
		}
		if newAddr == addr {
			return nil, addr, fmt.Errorf("re-lookup returned the same unreachable backend %s", addr)
		}
		addr = newAddr
		conn, err = dialBackendFn(addr, s.opts.BackendTLS, shareOf(deadline, s.opts.Timing.BackendReroutes-attempt), s.opts.BackendUserTimeout)
		if err == nil {
			return conn, addr, nil
		}
	}
	return nil, addr, fmt.Errorf("backend unreachable after re-route: %w", err)
}

// shareOf is the deadline for one of the attempts left under the one deadline
// (#2124): a pod address that drops packets cannot use up the re-route's (#2255).
func shareOf(deadline time.Time, attemptsLeft int) time.Time {
	share := time.Now().Add(time.Until(deadline) / time.Duration(attemptsLeft))
	if share.After(deadline) {
		return deadline
	}
	return share
}

// dialBackendFn is the dial the re-route makes; a test stands in a pod address
// that drops packets.
var dialBackendFn = dialBackend

// reportUnreachable tells the director a dial failed. Best-effort: the report
// accelerates eviction, the TTL lease is the backstop (#782).
func (s *Server) reportUnreachable(backendAddr string) {
	ip, _, err := net.SplitHostPort(backendAddr)
	if err != nil {
		ip = backendAddr
	}
	var c *proto.Conn
	if s.opts.DirectorTLS != nil {
		c, err = proto.DialTLS(s.opts.DirectorAddr, s.opts.LocalIP, 0, s.opts.DirectorTLS, s.opts.DirectorDialTimeout)
	} else {
		c, err = proto.Dial(s.opts.DirectorAddr, s.opts.LocalIP, 0, s.opts.DirectorDialTimeout)
	}
	if err != nil {
		return
	}
	defer c.Close()
	_ = c.Unreachable(ip)
}

// Watch holds the director connection that carries USER-KICKED pushes to this
// pod's sessions. One goroutine per Server; a no-op without a director (#736).
func (s *Server) Watch(ctx context.Context) {
	if s.opts.DirectorAddr == "" {
		return
	}
	backoff := s.opts.Timing.DirectorBackoffMin
	for {
		s.runWatch(ctx)
		if ctx.Err() != nil {
			return
		}
		slog.Warn("login: director watch disconnected, reconnecting", "backoff", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, s.opts.Timing.DirectorBackoffMax)
	}
}

func (s *Server) runWatch(ctx context.Context) {
	var c *proto.Conn
	var err error
	if s.opts.DirectorTLS != nil {
		c, err = proto.DialTLS(s.opts.DirectorAddr, s.opts.LocalIP, 0, s.opts.DirectorTLS, s.opts.DirectorDialTimeout)
	} else {
		c, err = proto.Dial(s.opts.DirectorAddr, s.opts.LocalIP, 0, s.opts.DirectorDialTimeout)
	}
	if err != nil {
		slog.Warn("login: director watch dial failed", "err", err)
		return
	}
	defer c.Close()

	wc := &watchConn{c: c}
	s.watchMu.Lock()
	s.watch = wc
	s.watchMu.Unlock()
	defer func() {
		s.watchMu.Lock()
		if s.watch == wc {
			s.watch = nil
		}
		s.watchMu.Unlock()
	}()

	slog.Info("login: director watch connected", "addr", s.opts.DirectorAddr)
	s.reannounceSessions()
	// Adding what it does not know is only half: the list below is what
	// removes what it knows and we do not.
	s.syncSessions()

	readErr := make(chan error, 1)
	go func() {
		err := s.watchReadLoop(c, wc)
		wc.failPending()
		readErr <- err
	}()

	// Reconciling while the connection holds covers a close lost any way at
	// all, which is the point of reconciling rather than patching one path.
	syncStop := make(chan struct{})
	defer close(syncStop)
	if every := s.sessionSyncInterval(); every > 0 {
		go func() {
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-syncStop:
					return
				case <-t.C:
					s.syncSessions()
				}
			}
		}()
	}

	select {
	case <-ctx.Done():
		c.Close()
		if err := <-readErr; err != nil {
			slog.Debug("login: director watch reader stopped", "err", err)
		}
	case err := <-readErr:
		if err != nil {
			slog.Warn("login: director watch read error", "err", err)
		}
	}
}

func (s *Server) watchReadLoop(c *proto.Conn, wc *watchConn) error {
	for {
		line, err := c.ReadLine()
		if err != nil {
			return err
		}
		switch {
		case strings.HasPrefix(line, "HOST\t"), strings.HasPrefix(line, "FAIL\t"):
			// Routed by id; an unclaimed one is a reply whose caller already
			// timed out, and is dropped.
			if fields := strings.Split(line, "\t"); len(fields) >= 2 {
				wc.deliver(fields[1], line)
			}
		case strings.HasPrefix(line, "USER-KICKED\t"):
			user, reason, backend, ok := kickedUser(line)
			if !ok {
				// Arity checked, not trimmed: ignoring the extra fields let a ring
				// field travel into the username and kick nobody (#1363).
				slog.Warn("login: malformed USER-KICKED push, ignored", "line", line)
				break
			}
			s.kickUser(user, reason, backend)
		case strings.HasPrefix(line, "RING-CHANGE\t"):
			if ip, ok := ringDownIP(line); ok {
				if n := s.backendRemoved(ip); n > 0 {
					slog.Debug("login: backend removed, handshakes with it closed", "backend", ip, "closed", n)
				}
			}
		case line == "PING":
			wc.pong()
		}
		// OK and other push lines silently ignored.
	}
}

// ringDownIP takes the backend of a RING-CHANGE down push, with or without
// the removal's seq; up, flush, vhosts and any other shape are not a removal.
func ringDownIP(line string) (string, bool) {
	f := strings.Split(line, "\t")
	if (len(f) != 4 && len(f) != 5) || f[2] != "down" || f[1] == "" {
		return "", false
	}
	return f[1], true
}

// kickedUser takes the username, the reason and the removed backend from a
// USER-KICKED push: the user, then reason=<r> (#2263) or the evacuation form
// an older director sends; a backend-removed reason can name the backend,
// reason=backend-removed backend=<ip> (#3043).
func kickedUser(line string) (user, reason, backend string, ok bool) {
	fields := strings.Split(line, "\t")
	if len(fields) < 2 || len(fields) > 3 || fields[1] == "" {
		return "", "", "", false
	}
	if len(fields) == 3 {
		if r, has := strings.CutPrefix(fields[2], proto.KickReasonField); has {
			reason = r
		}
	}
	if r, b, has := strings.Cut(reason, proto.KickBackendField); has {
		if r != proto.KickBackendRemoved || b == "" {
			return "", "", "", false
		}
		reason, backend = r, b
	}
	return fields[1], reason, backend, true
}

// sessionSyncIDsPerLine keeps a line inside the director's 4 KiB read buffer:
// a longer one would not truncate, it would break the connection.
const sessionSyncIDsPerLine = 100

func (s *Server) sessionSyncInterval() time.Duration { return s.opts.SessionSyncInterval }

// syncSessions sends the whole list: opens and closes alone leave a lost event
// wrong forever. Snapshot and write hold announceMu, or a new one is erased.
func (s *Server) syncSessions() {
	s.announceMu.Lock()
	defer s.announceMu.Unlock()

	s.watchMu.RLock()
	wc := s.watch
	s.watchMu.RUnlock()
	if wc == nil {
		return
	}

	s.sessMu.RLock()
	ids := make([]string, 0, len(s.sessions))
	for _, list := range s.sessions {
		for _, sess := range list {
			ids = append(ids, sess.id)
		}
	}
	s.sessMu.RUnlock()

	wc.sessionSyncStart()
	for i := 0; i < len(ids); i += sessionSyncIDsPerLine {
		end := i + sessionSyncIDsPerLine
		if end > len(ids) {
			end = len(ids)
		}
		wc.sessionSyncChunk(ids[i:end])
	}
	wc.sessionSyncEnd()
}

// announceSessionLocked writes SESSION-OPEN under announceMu: interleaved with
// a reconciliation, this session would be erased by an older list.
func (s *Server) announceSessionLocked(sess *liveSession) {
	s.watchMu.RLock()
	wc := s.watch
	s.watchMu.RUnlock()
	if wc == nil {
		return
	}
	wc.sessionOpen(sess.id, sess.user, sess.backendIP, sess.proto)
}

func (s *Server) announceSessionClose(sessID string) {
	s.announceMu.Lock()
	defer s.announceMu.Unlock()
	s.watchMu.RLock()
	wc := s.watch
	s.watchMu.RUnlock()
	if wc == nil {
		// Counted, not swallowed: phantoms disappearing while this stays zero
		// would mean the reconciliation covers some other path (#1393).
		metricSessionCloseDropped.Inc()
		return
	}
	wc.sessionClose(sessID)
}

// reannounceSessions re-sends SESSION-OPEN after a reconnect: the director
// that heard the first one may be gone, leaving the count low (#1393).
func (s *Server) reannounceSessions() {
	s.sessMu.RLock()
	live := make([]*liveSession, 0, len(s.sessions))
	for _, list := range s.sessions {
		live = append(live, list...)
	}
	s.sessMu.RUnlock()
	if len(live) == 0 {
		return
	}
	s.announceMu.Lock()
	for _, sess := range live {
		s.announceSessionLocked(sess)
	}
	s.announceMu.Unlock()
	slog.Info("login: re-announced live sessions to the director", "count", len(live))
}

// kickUser closes all active backend connections for the given username,
// causing biProxy to terminate and those sessions to be dropped.
func (s *Server) kickUser(username, reason, backend string) {
	type kicked struct {
		sess      *liveSession
		backendIP string
		leave     func() bool
	}
	s.sessMu.RLock()
	sessions := make([]kicked, 0, len(s.sessions[username]))
	for _, sess := range s.sessions[username] {
		sessions = append(sessions, kicked{sess, sess.backendIP, sess.leave})
	}
	s.sessMu.RUnlock()

	// Logged with the count, zero included: a kick that matched nothing must
	// not read like a kick that never arrived (#1363).
	slog.Info("login: user kick received", "user", username,
		"proto", string(s.opts.Protocol), "sessions", len(sessions))
	if reason == "" {
		reason = "not given"
	}
	for _, k := range sessions {
		if reason == proto.KickBackendRemoved {
			// A late kick of a backend the session already left breaks nothing.
			if backend != "" && k.backendIP != backend {
				slog.Debug("login: backend-removed kick for another backend, ignored", "user", username,
					"session", k.sess.id, "backend", k.backendIP, "removed", backend)
				continue
			}
			if k.leave != nil && k.leave() {
				continue
			}
		}
		k.sess.close("kicked: " + reason)
	}
}

// close tears down both legs. The reason is logged, not sent: a notice
// injected mid-literal would corrupt the stream the client is parsing.
func (sess *liveSession) close(reason string) {
	slog.Info("login: kicking session", "user", sess.user, "session", sess.id, "reason", reason)
	sess.kicked.Store(true)
	sess.backendConn.Close()
	if sess.clientConn != nil {
		sess.clientConn.Close()
	}
}

// kickSession closes the session with this id, whoever owns it, and says
// whether it found one: the event is broadcast and only the owner reacts.
func (s *Server) kickSession(id string) bool {
	s.sessMu.RLock()
	var target *liveSession
findLoop:
	for _, list := range s.sessions {
		for _, sess := range list {
			if sess.id == id {
				target = sess
				break findLoop
			}
		}
	}
	s.sessMu.RUnlock()
	if target == nil {
		return false
	}
	target.close("kicked by session id")
	return true
}

// kickChannel is this pod's warden channel, keyed per protocol so a binary
// wakes only for its own events. The payload is the session id.
func (s *Server) kickChannel() string {
	return "kick:" + string(s.opts.Protocol)
}

// startKickSubscriber spawns the per-protocol subscriber, or nothing when no
// warden is configured. It runs until ctx is cancelled.
func (s *Server) startKickSubscriber(ctx context.Context) {
	if s.opts.WardenAddr == "" {
		return
	}
	go s.kickSubscribeLoop(ctx, s.kickChannel())
}

// kickSubscribeLoop re-subscribes whenever the connection drops: one warden
// restart would otherwise deafen this pod to kicks for good (#908).
func (s *Server) kickSubscribeLoop(ctx context.Context, channel string) {
	for {
		if ctx.Err() != nil {
			return
		}
		ac, err := warden.Dial(s.opts.WardenAddr, s.opts.WardenTLS, s.opts.WardenClient.DialTimeout)
		if err != nil {
			slog.Warn("login: kick subscribe dial failed, retrying", "addr", s.opts.WardenAddr, "err", err)
			if !sleepCtx(ctx, s.opts.Timing.KickReconnect) {
				return
			}
			continue
		}
		ch, err := ac.Subscribe(ctx, channel)
		if err != nil {
			ac.Close()
			slog.Warn("login: kick subscribe failed, retrying", "channel", channel, "err", err)
			if !sleepCtx(ctx, s.opts.Timing.KickReconnect) {
				return
			}
			continue
		}
		slog.Info("login: kick subscriber connected", "channel", channel)
		for sessID := range ch {
			if !s.kickSession(sessID) {
				slog.Debug("login: kick event ignored (no match)", "session", sessID)
			}
		}
		ac.Close()
		// ch closed: either ctx cancel (exit) or a transport drop (reconnect).
		if ctx.Err() != nil {
			return
		}
		slog.Warn("login: kick subscription dropped, reconnecting", "channel", channel)
		if !sleepCtx(ctx, s.opts.Timing.KickReconnect) {
			return
		}
	}
}

// sleepCtx sleeps for d unless ctx is cancelled first; returns false if ctx was
// cancelled (caller should stop).
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// dialBackend dials a backend by deadline; userTimeout bounds a backend that
// is gone or stops reading on the leg that results (login.backend_user_timeout).
func dialBackend(addr string, tlsCfg *tls.Config, deadline time.Time, userTimeout time.Duration) (net.Conn, error) {
	d := backendsock.Dialer(userTimeout)
	d.Deadline = deadline
	if tlsCfg != nil {
		conn, err := (&tls.Dialer{NetDialer: d, Config: tlsCfg}).DialContext(context.Background(), "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("mtls dial %s: %w", addr, err)
		}
		return conn, nil
	}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	return conn, nil
}

// readBackendGreeting returns IMAP's post-auth capabilities for the tagged OK,
// and the backend's own words when it declined the session (#1776).
func readBackendGreeting(rd *bufio.Reader, p Protocol) (caps, refusal string, err error) {
	switch p {
	case ProtocolIMAP, ProtocolIMAPS:
		line, err := lineio.ReadLine(rd, lineio.MaxClient)
		if err != nil {
			return "", "", err
		}
		return greetingCaps(line), "", nil
	case ProtocolPOP3, ProtocolPOP3S:
		line, err := lineio.ReadLine(rd, lineio.MaxClient)
		if err != nil {
			return "", "", err
		}
		if strings.HasPrefix(line, "-ERR") {
			return "", line, nil
		}
		return "", "", nil
	case ProtocolSubmission, ProtocolSubmissions:
		for {
			line, err := lineio.ReadLine(rd, lineio.MaxClient)
			if err != nil {
				return "", "", err
			}
			if len(line) < 4 || line[3] != '-' {
				return "", "", nil
			}
		}
	case ProtocolManageSieve:
		// Consume the backend's pre-auth greeting (capability lines + OK).
		for {
			line, err := lineio.ReadLine(rd, lineio.MaxClient)
			if err != nil {
				return "", "", err
			}
			if strings.HasPrefix(line, "OK") {
				return "", "", nil
			}
		}
	}
	return "", "", nil
}

// greetingCaps is the content of an IMAP greeting's [CAPABILITY ...], if any.
func greetingCaps(line string) string {
	if start := strings.Index(line, "[CAPABILITY "); start >= 0 {
		start += len("[CAPABILITY ")
		if end := strings.Index(line[start:], "]"); end >= 0 {
			return line[start : start+end]
		}
	}
	return ""
}

// readMuxGreeting reads an IMAP backend's greeting where the multiplexed
// stream was offered: a backend that took it frames everything, one that does
// not know it answers plain, starting with '*'.
func readMuxGreeting(rd *bufio.Reader) (*loginproto.Demux, string, bool, string, error) {
	b, err := rd.Peek(1)
	if err != nil {
		return nil, "", false, "", err
	}
	if !loginproto.IsMuxed(b[0]) {
		line, err := lineio.ReadLine(rd, lineio.MaxClient)
		if err != nil {
			return nil, "", false, "", err
		}
		return nil, greetingCaps(line), false, "", nil
	}
	st, err := leg.ReadStart(rd, lineio.MaxClient)
	if err != nil {
		return nil, "", false, "", err
	}
	return st.Demux, greetingCaps(st.Greeting), st.CanResume, st.NoSnap, nil
}

// checkAllowNets reports whether clientIP is contained in any of the comma-separated
// CIDR ranges from the allow_nets= field returned by yarilo-auth.
func checkAllowNets(clientIP, allowNets string) bool {
	ip := net.ParseIP(clientIP)
	if ip == nil {
		return false
	}
	for _, cidr := range strings.Split(allowNets, ",") {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			continue
		}
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// writeProtoAuthOK tells the client it is in, carrying the backend's post-auth
// capabilities so it skips a CAPABILITY round trip.
func writeProtoAuthOK(conn net.Conn, p Protocol, tag, caps string) {
	switch p {
	case ProtocolIMAP, ProtocolIMAPS:
		if caps != "" {
			fmt.Fprintf(conn, "%s OK [CAPABILITY %s] Logged in\r\n", tag, caps) //nolint:errcheck
		} else {
			fmt.Fprintf(conn, "%s OK Logged in\r\n", tag) //nolint:errcheck
		}
	case ProtocolPOP3, ProtocolPOP3S:
		fmt.Fprintf(conn, "+OK Logged in\r\n") //nolint:errcheck
	case ProtocolSubmission, ProtocolSubmissions:
		fmt.Fprintf(conn, "235 2.7.0 Authentication successful\r\n") //nolint:errcheck
	case ProtocolManageSieve:
		fmt.Fprintf(conn, "OK \"Logged in.\"\r\n") //nolint:errcheck
	}
}

// biProxy returns when the session is over, the client being gone included: a
// leg with no read timeout hung, outliving the pod in every director (#1404).
// grace is how long the backend may still deliver after the client left: a
// reply in flight, never a new conversation.
func biProxy(grace time.Duration, clientRd io.Reader, clientW io.Writer, backendRd io.Reader, backendW io.Writer, closeBackend func()) {
	biProxyWith(grace, func() {
		io.Copy(clientW, backendRd) //nolint:errcheck
		halfClose(clientW)
	}, clientRd, backendW, closeBackend)
}

// biProxyWith is biProxy with the backend-to-client leg given as toClient.
func biProxyWith(grace time.Duration, toClient func(), clientRd io.Reader, backendW io.Writer, closeBackend func()) {
	backendDone := make(chan struct{})
	go func() {
		defer close(backendDone)
		toClient()
	}()

	io.Copy(backendW, clientRd) //nolint:errcheck
	halfClose(backendW)

	// The client is gone: wait briefly for what the backend still owes, then
	// take the leg down rather than hold a conversation nobody can continue.
	select {
	case <-backendDone:
		return
	case <-time.After(grace):
	}
	if closeBackend != nil {
		closeBackend()
	}
	<-backendDone
}

func halfClose(w io.Writer) {
	type halfCloser interface{ CloseWrite() error }
	if hc, ok := w.(halfCloser); ok {
		hc.CloseWrite() //nolint:errcheck
	}
}

// IMAP response codes (RFC 5530) used in NO responses.
const (
	imapCodeUnavailable        = "UNAVAILABLE"
	imapCodeAuthenticationFail = "AUTHENTICATIONFAILED"
	imapCodeLimit              = "LIMIT"
)

func writeProtoError(conn net.Conn, p Protocol, tag, imapCode, msg string) {
	switch p {
	case ProtocolIMAP, ProtocolIMAPS:
		if tag != "" {
			fmt.Fprintf(conn, "%s NO [%s] %s\r\n", tag, imapCode, msg) //nolint:errcheck
		} else {
			fmt.Fprintf(conn, "* BYE %s\r\n", msg) //nolint:errcheck
		}
	case ProtocolPOP3, ProtocolPOP3S:
		// RFC 3206: map error class to [AUTH] / [SYS/TEMP] response codes.
		switch imapCode {
		case imapCodeAuthenticationFail:
			fmt.Fprintf(conn, "-ERR [AUTH] %s\r\n", msg) //nolint:errcheck
		case imapCodeUnavailable:
			fmt.Fprintf(conn, "-ERR [SYS/TEMP] %s\r\n", msg) //nolint:errcheck
		default:
			fmt.Fprintf(conn, "-ERR %s\r\n", msg) //nolint:errcheck
		}
	case ProtocolSubmission, ProtocolSubmissions:
		// A transient failure keeps the connection, so it must not say 421,
		// which means "closing" and makes a compliant client hang up (#896).
		switch imapCode {
		case imapCodeUnavailable:
			fmt.Fprintf(conn, "454 4.7.0 %s\r\n", msg) //nolint:errcheck
		default:
			fmt.Fprintf(conn, "421 4.3.0 %s\r\n", msg) //nolint:errcheck
		}
	case ProtocolManageSieve:
		// BYE announces a close too, so a transient failure answers NO instead:
		// a client that hears BYE hangs up, defeating the keep-open (#896).
		switch imapCode {
		case imapCodeAuthenticationFail:
			fmt.Fprintf(conn, "NO (AUTHENTICATIONFAILED) %q\r\n", msg) //nolint:errcheck
		case imapCodeUnavailable:
			fmt.Fprintf(conn, "NO (TRYLATER) %q\r\n", msg) //nolint:errcheck
		default:
			fmt.Fprintf(conn, "NO %q\r\n", msg) //nolint:errcheck
		}
	}
}

// writeProtoClose announces a close; writeProtoError keeps the connection. The
// two must stay apart, or a retry is told goodbye and a close is silent (#928).
func writeProtoClose(conn net.Conn, p Protocol, msg string) {
	switch p {
	case ProtocolIMAP, ProtocolIMAPS:
		fmt.Fprintf(conn, "* BYE %s\r\n", msg) //nolint:errcheck
	case ProtocolPOP3, ProtocolPOP3S:
		fmt.Fprintf(conn, "-ERR [SYS/TEMP] %s\r\n", msg) //nolint:errcheck
	case ProtocolSubmission, ProtocolSubmissions:
		fmt.Fprintf(conn, "421 4.3.0 %s\r\n", msg) //nolint:errcheck
	case ProtocolManageSieve:
		fmt.Fprintf(conn, "BYE %q\r\n", msg) //nolint:errcheck
	}
}

func isSubmission(p Protocol) bool {
	return p == ProtocolSubmission || p == ProtocolSubmissions
}

// isRetriableProtocol reports whether the protocol keeps the connection open
// after a failed authentication attempt (IMAP and POP3 do; SMTP closes).
func isRetriableProtocol(p Protocol) bool {
	return p == ProtocolIMAP || p == ProtocolIMAPS ||
		p == ProtocolPOP3 || p == ProtocolPOP3S ||
		p == ProtocolManageSieve
}

// wardenService maps a login Protocol to the service name used in the warden protocol.
func wardenService(p Protocol) string {
	switch p {
	case ProtocolPOP3, ProtocolPOP3S:
		return "pop3"
	case ProtocolSubmission, ProtocolSubmissions:
		// smtp is Postfix's over the SASL login, as in the reference (#2239).
		return "submission"
	case ProtocolManageSieve:
		return "managesieve"
	default:
		return "imap"
	}
}

// remoteHost is the peer's address without its port, as handleConn reads it.
func remoteHost(conn net.Conn) string {
	host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
	if err != nil {
		return conn.RemoteAddr().String()
	}
	return host
}

// ipInNets gates XCLIENT/ID forwarding on the trusted nets; empty trusts
// nobody (#742).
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

// heloDomain is the domain of a client's EHLO or HELO line.
func heloDomain(line string) string {
	if f := strings.Fields(line); len(f) > 1 {
		return f[1]
	}
	return ""
}

// forwardedPort is the port a trusted forwarder named, once its address took
// the socket's place.
func forwardedPort(clientIP string, pre *preamble) string {
	if pre.forwardIP != "" && clientIP == pre.forwardIP {
		return pre.forwardPort
	}
	return ""
}

// masterLogin reports whether the auth service resolved the login through a
// master user, whatever form it took: an authzid, or a separator in the name.
func masterLogin(r *authclient.AuthResult) bool {
	if r == nil || r.Userdb == nil {
		return false
	}
	return protocol.Impersonated(r.Userdb.Fields)
}

// waitForAuthHandshake holds the greeting until the auth service has
// announced its mechanisms, for at most login_greeting_timeout. Past it, or
// past the bound on waiting connections, the client is told the service is
// unavailable, in its protocol's words, and the connection ends (owner,
// 2026-12-05; #2830).
func (s *Server) waitForAuthHandshake(conn net.Conn, deadline time.Time, log *slog.Logger) bool {
	if cl, err := s.authClient(); err == nil && len(cl.Mechanisms()) > 0 {
		return true
	}
	// A bounded number wait: under a steady arrival rate an outage holds
	// rate x login_greeting_timeout connections, which a burst can still push
	// to the process's descriptor limit.
	if n := authWaitingTotal.Add(1); n > s.authWaitLimit() {
		authWaitingTotal.Add(-1)
		metricAuthWaitRefused.WithLabelValues(string(s.opts.Protocol), "bound").Inc()
		writeAuthUnavailable(conn, s.opts.Protocol)
		return false
	}
	defer authWaitingTotal.Add(-1)
	start := time.Now()
	if t := s.greetingTimeout(); start.Add(t).Before(deadline) {
		deadline = start.Add(t)
	}
	for {
		if cl, err := s.authClient(); err == nil && len(cl.Mechanisms()) > 0 {
			return true
		}
		if time.Now().Add(s.opts.Timing.AuthHandshakePoll).After(deadline) {
			metricAuthWaitRefused.WithLabelValues(string(s.opts.Protocol), "timeout").Inc()
			log.Info("login: no greeting, the auth service did not answer in time",
				"waited", time.Since(start).Round(time.Millisecond), "auth_addr", s.opts.AuthAddr)
			writeAuthUnavailable(conn, s.opts.Protocol)
			return false
		}
		time.Sleep(s.opts.Timing.AuthHandshakePoll)
	}
}

// greetingTimeout is login_greeting_timeout.
func (s *Server) greetingTimeout() time.Duration { return s.opts.GreetingTimeout }

// authWaitLimit bounds the connections waiting for the auth handshake (see
// waitLimitFrom). Options.AuthWaitLimit overrides it, for tests.
func (s *Server) authWaitLimit() int64 {
	if s.opts.AuthWaitLimit > 0 {
		return int64(s.opts.AuthWaitLimit)
	}
	s.waitLimitOnce.Do(func() {
		var nofile uint64
		var r syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r); err == nil && r.Cur > 0 {
			nofile = uint64(r.Cur) //nolint:unconvert,gosec // int64 on FreeBSD, positive here
		}
		s.waitLimit = waitLimitFrom(nofile, debug.SetMemoryLimit(-1))
	})
	return s.waitLimit
}

// waitingConnBytes is what one connection waiting for the auth handshake
// costs: 18 KiB measured after an implicit-TLS handshake (10 KiB heap, 8 KiB
// goroutine stack; 11 KiB without TLS), doubled for the collector's headroom.
const waitingConnBytes = 32 << 10

// waitLimitFrom is the lower of two bounds, never under 64 (64 when neither
// limit is known): a quarter of the
// descriptor limit (a waiting connection holds one, a proxied session two),
// and an eighth of the memory limit at waitingConnBytes each. GOMEMLIMIT is
// 90 % of the container's limit in the chart; unset, only descriptors count.
func waitLimitFrom(nofile uint64, memLimit int64) int64 {
	limit := int64(math.MaxInt64)
	if nofile > 0 && nofile < 1<<40 {
		limit = int64(nofile / 4)
	}
	if memLimit > 0 && memLimit < math.MaxInt64 {
		limit = min(limit, memLimit/8/waitingConnBytes)
	}
	if limit == math.MaxInt64 {
		return 64 // neither limit known
	}
	return max(limit, 64)
}

// writeAuthUnavailable tells a client turned away while the auth service is
// unreachable to come back, as each protocol says it before a greeting.
func writeAuthUnavailable(conn net.Conn, p Protocol) {
	const why = "authentication is unavailable, try again later"
	switch p {
	case ProtocolIMAP, ProtocolIMAPS:
		fmt.Fprintf(conn, "* BYE [UNAVAILABLE] %s\r\n", why) //nolint:errcheck
	case ProtocolPOP3, ProtocolPOP3S:
		fmt.Fprintf(conn, "-ERR [SYS/TEMP] %s\r\n", why) //nolint:errcheck
	case ProtocolManageSieve:
		fmt.Fprintf(conn, "BYE (TRYLATER) %q\r\n", why) //nolint:errcheck
	default:
		fmt.Fprintf(conn, "421 4.3.2 %s\r\n", why) //nolint:errcheck
	}
}

// authWaitingTotal counts the connections of this process waiting for the
// auth handshake, over every listener: the descriptor limit is the process's.
var authWaitingTotal atomic.Int64
