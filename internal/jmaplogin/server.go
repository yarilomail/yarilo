// Package jmaplogin is the JMAP login proxy: client TLS, auth, warden
// accounting, director lookup, then a proxied request. The hop it fronts is
// per-request HTTP rather than a byte pipe, so identity travels in headers and
// nothing is handed over as a file descriptor.
package jmaplogin

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	proxyproto "github.com/pires/go-proxyproto"

	"github.com/yarilomail/yarilo/v2/internal/warden"
	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// service is the name this proxy reports to yarilo-auth and yarilo-warden.
const service = "jmap"

// Options wires the proxy. A nil Auth or Tokens disables that credential type
// rather than failing startup, so a deployment can offer one.
type Options struct {
	Addr string
	// OnListen fires once Addr is bound, with the address it got: a test
	// binds port 0 and reads the port here.
	OnListen func(net.Addr)
	// ExtTLS is the client-facing certificate. Nil serves plain HTTP, which is
	// only sensible behind a TLS-terminating ingress.
	ExtTLS *tls.Config

	Auth   PasswordAuthenticator
	Tokens TokenAuthenticator
	// PasswordToBackend hands a Basic login's password to the backend, under
	// storage.mail_crypt user_key: password only: the backend opens the
	// user's key with it (MAILCRYPT §14.4).
	PasswordToBackend bool
	// DisablePlainAuth refuses Basic and Bearer where login.CleartextRefused says so.
	DisablePlainAuth bool

	// Router resolves a username to its backend address.
	Router Router
	// BackendTLS is the internal mTLS config for the hop to yarilo-jmap. Nil
	// means plain HTTP, which the backend only accepts inside a trusted network.
	BackendTLS *tls.Config

	// Warden accounts connections per user@IP. Nil disables accounting.
	Warden ConnAccountant
	// WardenFailOpen allows the connection when warden is unreachable.
	WardenFailOpen bool

	ProxyProtocol      bool
	HAProxyTrustedNets []*net.IPNet
	// TrustedNets are peers whose connections count as secured for cleartext auth.
	TrustedNets    []*net.IPNet
	HAProxyTimeout time.Duration
	// ClientIPHeader names the header a peer in HAProxyTrustedNets puts the
	// client address in; empty reads none.
	ClientIPHeader string

	// LocalIP is this pod's address, reported to the backend in Forwarded.
	LocalIP string
	// CORSAllowOrigins lists browser origins allowed to call the endpoint.
	// Empty denies every cross-origin request.
	CORSAllowOrigins []string
	// MaxSizeRequest caps a request body, in bytes. It is the same value the
	// session resource advertises as maxSizeRequest, enforced here so an
	// oversized body is refused before it is proxied and before any backend
	// reads it. 0 leaves the body uncapped.
	MaxSizeRequest int64
	// MaxSizeUpload caps an upload body instead, as maxSizeUpload does.
	MaxSizeUpload int64
	// WebSocketTicketKey and WebSocketTicketTTL issue WebSocket tickets; an
	// empty key or a zero TTL issues none.
	WebSocketTicketKey string
	WebSocketTicketTTL time.Duration
	// LimitRetryAfter is the Retry-After, in seconds, on a 429 for a reached
	// connection limit; 0 sends none.
	LimitRetryAfter int
	// Timing is the time and pool settings (TimingFrom).
	Timing Timing
}

// ConnAccountant is warden's per-user@IP connection accounting, narrowed to
// what this proxy calls. Satisfied by *warden.Pool.
type ConnAccountant interface {
	ConnectLimits(id, user, ip, service string, l warden.UserLimits) error
	Disconnect(id, user, ip, service string) error
	// Heartbeat and SessionTTL keep an accounted connection's session alive
	// for as long as the connection lives (#2820).
	Heartbeat(id string) (known bool, err error)
	SessionTTL() time.Duration
}

// Router resolves a user to the backend that owns their state.
type Router interface {
	// Backend returns the "host:port" serving username. sessionID is passed
	// through to the director so a held LOOKUP can be correlated.
	Backend(username, sessionID string) (string, error)
}

// PasswordAuthenticator verifies a username and password, returning the
// resolved username. Satisfied by the yarilo-auth client.
type PasswordAuthenticator interface {
	Authenticate(username, password, service, remoteIP, localIP, sessionID string) (Login, error)
}

// Login is who a request authenticated as, and the user's own connection
// limits from the userdb (#2460).
type Login struct {
	User   string
	Limits warden.UserLimits
	// Password is the Basic login's password, kept for the backend under
	// user_key: password only (Options.PasswordToBackend).
	Password []byte
}

// TokenAuthenticator verifies a Bearer token in the auth service, returning the
// user it names. Satisfied by AuthService.
type TokenAuthenticator interface {
	AuthenticateToken(token, service, remoteIP, localIP, sessionID string) (Login, error)
	// OffersTokens reports whether Bearer can succeed now, so it is offered
	// only then.
	OffersTokens() bool
}

// connState is the per-TCP-connection warden accounting. HTTP has no session
// bound to a connection, so the connection is the unit that can be counted and,
// later, kicked; a request is not.
type connState struct {
	mu sync.Mutex
	// id is this connection's warden session id, allocated once.
	id string
	// ip is the address the connection is accounted under; peer is the
	// address it came from, after the PROXY header and before any header.
	ip   string
	peer string
	// badHeader is set once ClientIPHeader carried a non-address here, so it
	// is logged once per connection.
	badHeader atomic.Bool
	// user is who the connection is currently accounted as. Empty means it has
	// never authenticated, and such a connection is never accounted: brute
	// force on it is yarilo-auth's penalty to handle, not a connection count.
	user string
	// renewal keeps the session of user alive; nil while nothing is accounted.
	renewal *warden.Renewal
	// loggedAs is the user and address of the last login logged here, so a
	// keep-alive request does not log it again.
	loggedAs string
	// conn is what a kick closes.
	conn net.Conn
}

type ctxKey struct{}

// Server is the JMAP login proxy.
type Server struct {
	opts    Options
	mux     *http.ServeMux
	proxy   *backendProxy
	cors    cors
	tickets *tickets

	// conns maps a live connection to its accounting state so its close can
	// release it; ConnContext cannot see the close.
	conns sync.Map // net.Conn -> *connState
}

// New builds the proxy.
func New(opts Options) *Server {
	s := &Server{opts: opts, mux: http.NewServeMux(), cors: newCORS(opts.CORSAllowOrigins, opts.Timing.CORSMaxAge),
		tickets: newTickets(opts.WebSocketTicketKey, opts.WebSocketTicketTTL)}
	s.proxy = newBackendProxy(opts)
	s.proxy.tickets = s.tickets != nil
	s.mux.HandleFunc("/", s.handle)
	return s
}

// Handler exposes the routes for tests without binding a port.
func (s *Server) Handler() http.Handler { return s.mux }

// Serve runs until ctx is cancelled, then drains in-flight requests.
func (s *Server) Serve(ctx context.Context) error {
	var fresh sync.Map // connections that have sent no request yet
	srv := &http.Server{
		Addr:              s.opts.Addr,
		Handler:           s.mux,
		TLSConfig:         s.opts.ExtTLS,
		ReadHeaderTimeout: s.opts.Timing.ReadHeaderTimeout,
		ReadTimeout:       s.opts.Timing.Timeout,
		WriteTimeout:      s.opts.Timing.Timeout,
		IdleTimeout:       s.opts.Timing.IdleTimeout,
		ConnState: func(c net.Conn, st http.ConnState) {
			if st == http.StateNew {
				fresh.Store(c, struct{}{})
			} else {
				fresh.Delete(c)
			}
		},
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			peer := hostOnly(c.RemoteAddr().String())
			st := &connState{ip: peer, peer: peer, conn: c}
			s.conns.Store(c, st)
			// Released on close, which a hijacked connection (a WebSocket
			// upgrade) reports only through its trackedConn.
			if tc := trackedOf(c); tc != nil {
				f := func() { s.forget(c) }
				tc.onClose.Store(&f)
			}
			return context.WithValue(ctx, ctxKey{}, st)
		},
	}

	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", s.opts.Addr)
	if err != nil {
		return fmt.Errorf("jmap-login: listen %s: %w", s.opts.Addr, err)
	}
	if s.opts.OnListen != nil {
		s.opts.OnListen(ln.Addr())
	}
	// The PROXY header precedes TLS, so this wrapper is innermost.
	if s.opts.ProxyProtocol {
		timeout := s.opts.HAProxyTimeout
		ln = &proxyproto.Listener{
			Listener:          ln,
			ReadHeaderTimeout: timeout,
			ConnPolicy:        proxyPolicy(s.opts.HAProxyTrustedNets),
		}
	}

	ln = trackListener{ln}

	errCh := make(chan error, 1)
	go func() {
		if s.opts.ExtTLS != nil {
			errCh <- srv.ServeTLS(ln, "", "")
			return
		}
		errCh <- srv.Serve(ln)
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), s.opts.Timing.ShutdownTimeout)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- srv.Shutdown(shutdownCtx) }()
		// net/http waits 5 s on a connection that has sent no request, such as
		// the spare one a client's pool dials; it has nothing in flight (#2462).
		for {
			fresh.Range(func(c, _ any) bool {
				c.(net.Conn).Close() //nolint:errcheck
				return true
			})
			select {
			case err := <-done:
				return err
			case <-time.After(s.opts.Timing.ShutdownPoll):
			}
		}
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// handle authenticates, accounts and proxies one request.
func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	// A preflight carries no credentials by definition, so it is answered
	// before authentication or the browser never gets to send the real request.
	if r.Method == http.MethodOptions && r.Header.Get("Origin") != "" {
		s.cors.preflight(w, r)
		return
	}
	st, _ := r.Context().Value(ctxKey{}).(*connState)
	clientIP, peer := s.clientAddr(r, st)
	if origin := r.Header.Get("Origin"); origin != "" {
		if !s.cors.allows(origin) {
			w.Header().Add("Vary", "Origin")
			jmapcore.WriteProblem(w, http.StatusForbidden, "Origin not allowed")
			return
		}
		s.cors.apply(w, origin)
	}
	// A path no route serves is 404 before authentication: a client probing
	// discovery (webfinger, OIDC) reads 401 as a failure, not as an absence.
	if !servedPath(r.URL.Path) {
		jmapcore.WriteProblem(w, http.StatusNotFound, "Not found")
		return
	}

	if r.URL.Path == jmapcore.WebSocketTicketPath {
		s.handleTicket(w, r, st, clientIP, peer)
		return
	}

	var login Login
	var err error
	mech := "ticket"
	if ticket := s.wsTicket(r); ticket != "" {
		// A ticket was issued to an authenticated request and is checked
		// here; the auth service has no part in it.
		login, err = s.tickets.check(ticket, clientIP)
		dropTicket(r)
	} else {
		// Without a live auth service there is nothing to challenge with:
		// 503, and no WWW-Authenticate composed from a guess (#2830).
		if !s.authAnswered() {
			jmapcore.WriteProblem(w, http.StatusServiceUnavailable, "Authentication temporarily unavailable")
			return
		}
		login, err = s.authenticate(r, clientIP, peer, sessionOf(st))
		mech = authMech(r)
	}
	username := login.User
	if err != nil {
		if errors.Is(err, errTemporary) {
			jmapcore.WriteProblem(w, http.StatusServiceUnavailable, "Authentication temporarily unavailable")
			return
		}
		// The reason is logged, never sent: telling a caller whether the user
		// exists turns this endpoint into an account oracle.
		s.challenge(w, errors.Is(err, errBadToken))
		jmapcore.WriteProblem(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	s.logAuth(st, username, clientIP, peer, mech)
	if err := s.account(st, login, clientIP); err != nil {
		// The limit is the client's doing (RFC 6585 §4); 503 would tell
		// monitoring the server is down, which only an unreachable warden is.
		if errors.Is(err, warden.ErrTooManyConns) {
			if s.opts.LimitRetryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(s.opts.LimitRetryAfter))
			}
			jmapcore.WriteProblem(w, http.StatusTooManyRequests, "Connection limit reached")
			return
		}
		jmapcore.WriteProblem(w, http.StatusServiceUnavailable, "Connection accounting temporarily unavailable")
		return
	}

	if !s.capBody(w, r) {
		return
	}

	backend, err := s.opts.Router.Backend(username, sessionOf(st))
	if err != nil {
		slog.Warn("jmap-login: backend lookup failed", "user", username, "err", err)
		jmapcore.WriteProblem(w, http.StatusBadGateway, "No backend for this user")
		return
	}
	l := leg{r: r, backend: backend, username: username, sessionID: sessionOf(st), clientIP: clientIP, password: login.Password}
	switch {
	case strings.HasPrefix(r.URL.Path, eventSourcePath):
		// A push stream outlives the write timeout by design; a kick ends it.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		s.proxy.serveEventSource(w, r, l)
	case r.URL.Path == jmapcore.WebSocketPath && isUpgrade(r):
		s.proxy.serveWebSocket(w, r, l)
	default:
		s.proxy.serve(w, r, l)
	}
}

// challenge names the schemes that can succeed (RFC 7235 §4.1); a refused
// token is invalid_token (RFC 6750 §3).
func (s *Server) challenge(w http.ResponseWriter, badToken bool) {
	// Basic is a password login, offered only with PLAIN listed; Bearer is
	// OAUTHBEARER (auth.mechanisms, #2830).
	if s.opts.Auth != nil && s.offersBasic() {
		w.Header().Add("WWW-Authenticate", `Basic realm="jmap"`)
	}
	if s.opts.Tokens != nil && s.opts.Tokens.OffersTokens() {
		bearer := `Bearer realm="jmap"`
		if badToken {
			bearer += `, error="invalid_token"`
		}
		w.Header().Add("WWW-Authenticate", bearer)
	}
}

// capBody enforces maxSizeRequest at the edge and reports whether the request
// may continue. The refusal is the JMAP limit problem naming the bound, not a
// bare 413: a client that cannot parse the answer cannot back off correctly.
// The backend keeps its own cap, but a body refused here never reaches it.
func (s *Server) capBody(w http.ResponseWriter, r *http.Request) bool {
	limit, name := s.opts.MaxSizeRequest, "maxSizeRequest"
	if strings.HasPrefix(r.URL.Path, jmapcore.UploadPath) {
		limit, name = s.opts.MaxSizeUpload, "maxSizeUpload"
	}
	if limit <= 0 || r.Body == nil {
		return true
	}
	if r.ContentLength > limit {
		writeLimitProblem(w, name)
		return false
	}
	// A body with no declared length, or one that lies, is capped as it is read
	// during proxying: the reader errors past the limit rather than streaming
	// the excess on.
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	return true
}

// writeLimitProblem emits the RFC 8620 §3.6.1 limit problem. The limit member
// is required: "too big" is useless without naming the bound that was hit.
func writeLimitProblem(w http.ResponseWriter, limit string) {
	(&jmapcore.RequestError{
		Type:   jmapcore.ProblemLimit,
		Status: http.StatusRequestEntityTooLarge,
		Limit:  limit,
		Detail: "The request body exceeds " + limit + ".",
	}).Write(w)
}

// account keeps warden's per-user@IP view in step with this connection. A
// connection that authenticates as a different user, which HTTP permits on a
// keep-alive, is re-accounted rather than refused or counted twice; so is one
// whose client address changed, as a proxy's pooled connection does.
func (s *Server) account(st *connState, login Login, ip string) error {
	username := login.User
	if s.opts.Warden == nil || st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.user == username && st.ip == ip {
		return nil
	}
	if st.id == "" {
		st.id = newSessionID()
	}
	if st.user != "" {
		st.renewal.Stop()
		st.renewal = nil
		if err := s.opts.Warden.Disconnect(st.id, st.user, st.ip, service); err != nil {
			slog.Warn("jmap-login: warden disconnect failed", "user", st.user, "err", err)
		}
		st.user = ""
	}
	err := s.opts.Warden.ConnectLimits(st.id, username, ip, service, login.Limits)
	switch {
	case errors.Is(err, warden.ErrTooManyConns):
		// Fail-open covers an unreachable warden, never a reached limit.
		slog.Warn("jmap-login: warden connect refused", "user", username, "ip", ip, "reason", "too_many_connections")
		return err
	case err != nil && !s.opts.WardenFailOpen:
		slog.Error("jmap-login: warden connect failed", "user", username, "ip", ip, "err", err)
		return err
	case err != nil:
		// A warden blip must not lock everyone out; the count is approximate
		// until it recovers, when the renewal finds the session unknown and
		// registers it.
		slog.Warn("jmap-login: warden unreachable, allowing", "user", username, "err", err)
	}
	id, w := st.id, s.opts.Warden
	st.renewal = warden.Renew(w.SessionTTL(),
		func() (bool, error) { return w.Heartbeat(id) },
		func() error { return w.ConnectLimits(id, username, ip, service, login.Limits) })
	st.user = username
	st.ip = ip
	return nil
}

// authMech is the request's Authorization scheme, lower case.
func authMech(r *http.Request) string {
	scheme, _, _ := parseAuthorization(r.Header.Get("Authorization"))
	return strings.ToLower(scheme)
}

// logAuth logs a login as the other login proxies log theirs, once per
// connection and user and client address.
func (s *Server) logAuth(st *connState, user, ip, peer, mech string) {
	if st != nil {
		st.mu.Lock()
		key := user + "\x00" + ip
		seen := st.loggedAs == key
		st.loggedAs = key
		st.mu.Unlock()
		if seen {
			return
		}
	}
	slog.Info("login: auth", "sid", sessionOf(st), "remote_ip", ip, "peer", peer,
		"user", user, "mech", mech, "result", "ok")
}

// releaseConn drops the connection's warden accounting. A connection that never
// authenticated holds none.
// servedPath reports whether the backend serves path: the session resource
// and everything under /jmap/.
func servedPath(path string) bool {
	return path == jmapcore.SessionPath || strings.HasPrefix(path, "/jmap/")
}

// forget ends c's accounting, once.
func (s *Server) forget(c net.Conn) {
	v, loaded := s.conns.LoadAndDelete(c)
	if !loaded {
		return
	}
	if st, ok := v.(*connState); ok {
		s.releaseConn(st)
	}
}

// trackListener wraps every accepted connection in a trackedConn.
type trackListener struct{ net.Listener }

func (l trackListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &trackedConn{Conn: c}, nil
}

// trackedConn runs onClose on its first Close, which the HTTP server no
// longer reports once a handler has hijacked the connection.
type trackedConn struct {
	net.Conn
	once    sync.Once
	onClose atomic.Pointer[func()]
}

// NetConn exposes the connection under the accounting wrapper.
func (c *trackedConn) NetConn() net.Conn { return c.Conn }

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		if f := c.onClose.Load(); f != nil {
			(*f)()
		}
	})
	return err
}

// trackedOf finds the trackedConn under c, which TLS wraps.
func trackedOf(c net.Conn) *trackedConn {
	if t, ok := c.(*tls.Conn); ok {
		c = t.NetConn()
	}
	tc, _ := c.(*trackedConn)
	return tc
}

func (s *Server) releaseConn(st *connState) {
	if s.opts.Warden == nil {
		return
	}
	st.mu.Lock()
	user, id, ip, renewal := st.user, st.id, st.ip, st.renewal
	st.user, st.renewal = "", nil
	st.mu.Unlock()
	// No renewal may follow the DISCONNECT, or it would outlive the session.
	renewal.Stop()
	if user == "" {
		return
	}
	if err := s.opts.Warden.Disconnect(id, user, ip, service); err != nil {
		slog.Warn("jmap-login: warden disconnect failed", "user", user, "err", err)
	}
}

func sessionOf(st *connState) string {
	if st == nil {
		return ""
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.id == "" {
		st.id = newSessionID()
	}
	return st.id
}

func newSessionID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// A duplicate id only blurs correlation in logs; refusing the
		// connection over it would be worse.
		return "0000000000000000"
	}
	return hex.EncodeToString(b[:])
}

// clientAddr is the address the passdb, warden and limits see, and the peer
// the request came from. The PROXY header has already rewritten the peer at the
// listener; ClientIPHeader is read only from a peer in HAProxyTrustedNets,
// since a client choosing its own source address defeats allow_nets (#2512).
func (s *Server) clientAddr(r *http.Request, st *connState) (client, peer string) {
	peer = hostOnly(r.RemoteAddr)
	if st != nil && st.peer != "" {
		peer = st.peer
	}
	ip, bad := s.headerAddr(r, peer)
	if bad != "" && (st == nil || !st.badHeader.Swap(true)) {
		if len(bad) > 64 {
			bad = bad[:64]
		}
		slog.Warn("jmap-login: client address header is not an address", "header", s.opts.ClientIPHeader, "value", bad, "peer", peer)
	}
	if ip != "" {
		return ip, peer
	}
	return peer, peer
}

// headerAddr is the address ClientIPHeader carries from a trusted peer: the
// last of a list, the one the trusted hop appended. Anything but a bare IPv4
// or IPv6 address is returned as bad and never used.
func (s *Server) headerAddr(r *http.Request, peer string) (ip, bad string) {
	if s.opts.ClientIPHeader == "" || !inNets(peer, s.opts.HAProxyTrustedNets) {
		return "", ""
	}
	values := r.Header.Values(s.opts.ClientIPHeader)
	if len(values) == 0 {
		return "", ""
	}
	last := values[len(values)-1]
	if i := strings.LastIndexByte(last, ','); i >= 0 {
		last = last[i+1:]
	}
	last = strings.TrimSpace(last)
	addr, err := netip.ParseAddr(last)
	if err != nil || addr.Zone() != "" {
		return "", last
	}
	return addr.Unmap().String(), ""
}

func inNets(addr string, nets []*net.IPNet) bool {
	ip := net.ParseIP(addr)
	for _, n := range nets {
		if ip != nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

func hostOnly(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

// proxyPolicy trusts a PROXY header only from a configured upstream. An empty
// list trusts nobody rather than everybody.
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

// offersBasic reports whether the auth service runs PLAIN, which Basic is;
// an authenticator that cannot say offers it, as tests' fakes do.
func (s *Server) offersBasic() bool {
	if o, ok := s.opts.Auth.(interface{ OffersPasswords() bool }); ok {
		return o.OffersPasswords()
	}
	return true
}

// authAnswered reports whether the auth service has announced its
// mechanisms; an authenticator that cannot say has.
func (s *Server) authAnswered() bool {
	if a, ok := s.opts.Auth.(interface{ Answered() bool }); ok {
		return a.Answered()
	}
	return true
}
