package jmaplogin

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"syscall"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// firstHopTTL is the X-Proxy-TTL this proxy always emits. The login layer is
// by definition the first hop, so the budget starts at LOGIN_PROXY_TTL minus
// this one; the client's own value is never read, or a caller could widen its
// own loop budget.
const firstHopTTL = "4"

// Headers of the login to backend contract. Identity travels in them because
// there is no session bound to the connection to hand over.
const (
	hdrForwarded = "Forwarded"
	hdrSessionID = "X-Session-ID"
	hdrProxyTTL  = "X-Proxy-TTL"
	hdrUser      = "X-Yarilo-User"
	// hdrTickets says this proxy issues WebSocket tickets, so the backend
	// offers them only where a ticket can be had (#2479).
	hdrTickets = "X-Yarilo-WebSocket-Tickets"
)

// yariloPrefix covers every header the backend treats as coming from this
// proxy, including the open-ended X-Yarilo-Forward-<key> family. Stripping by
// prefix rather than by list means a header added to the contract later cannot
// be forgotten here and become a way in.
const yariloPrefix = "X-Yarilo-"

// hopHeaders are the fixed names stripped from the client's request before
// proxying. A client must not be able to name itself; the backend's trust rule
// is the second line of defence, not the first.
var hopHeaders = []string{hdrForwarded, hdrSessionID, hdrProxyTTL,
	"X-Forwarded-For", "X-Forwarded-Port", "X-Forwarded-Proto"}

// stripClientIdentity removes everything the backend would otherwise read as
// this proxy's word, and the client's credentials, which stay at the proxy.
func stripClientIdentity(h http.Header) {
	h.Del("Authorization")
	for _, name := range hopHeaders {
		h.Del(name)
	}
	for name := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), yariloPrefix) {
			h.Del(name)
		}
	}
}

// backendProxy forwards one request to the pod that owns the user's state.
type backendProxy struct {
	scheme    string
	localIP   string
	tickets   bool
	transport http.RoundTripper
	timing    Timing
	router    Router
	// password says whether the backend gets the user's password, which a
	// push stream is never reconnected with (docs-internal#550).
	password bool
	// maxSizeRequest caps one client WebSocket message, as a request body.
	maxSizeRequest int64
	clock          clock
}

func newBackendProxy(opts Options) *backendProxy {
	scheme := "http"
	tr := &http.Transport{
		MaxIdleConnsPerHost:   opts.Timing.BackendIdleConns,
		IdleConnTimeout:       opts.Timing.BackendIdleConnTimeout,
		ResponseHeaderTimeout: opts.Timing.BackendResponseHeaderTimeout,
		// A request body goes only after the backend's 100 Continue, which is
		// what lets a failed attempt be repeated (retryTransport).
		ExpectContinueTimeout: opts.Timing.BackendResponseHeaderTimeout,
	}
	dial := backendDialer{timeout: opts.Timing.BackendDialTimeout, userTimeout: opts.Timing.BackendUserTimeout, tls: opts.BackendTLS}
	tr.DialContext = dial.plain
	if opts.BackendTLS != nil {
		scheme = "https"
		tr.TLSClientConfig = opts.BackendTLS
		tr.DialTLSContext = dial.withTLS
	}
	return &backendProxy{scheme: scheme, localIP: opts.LocalIP, transport: tr, timing: opts.Timing,
		router: opts.Router, password: opts.PasswordToBackend, maxSizeRequest: opts.MaxSizeRequest, clock: realClock{}}
}

// leg is one client request's route and identity, which every attempt and
// every reconnect to a backend carries.
type leg struct {
	r                             *http.Request
	backend                       string
	username, sessionID, clientIP string
	password                      []byte
}

// setHeaders writes the login to backend contract on an outgoing request.
func (p *backendProxy) setHeaders(h http.Header, l leg) {
	stripClientIdentity(h)
	h.Set(hdrForwarded, forwardedValue(l.r, l.clientIP, p.localIP))
	h.Set(hdrSessionID, l.sessionID)
	h.Set(hdrProxyTTL, firstHopTTL)
	h.Set(hdrUser, l.username)
	if p.tickets {
		h.Set(hdrTickets, "1")
	}
	if len(l.password) > 0 {
		h.Set(jmapcore.HdrPassword, base64.StdEncoding.EncodeToString(l.password))
	}
}

func (p *backendProxy) serve(w http.ResponseWriter, r *http.Request, l leg) {
	rp := &httputil.ReverseProxy{
		Transport: &retryTransport{p: p, l: l},
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = p.scheme
			pr.Out.URL.Host = l.backend
			pr.Out.Host = l.backend
			p.setHeaders(pr.Out.Header, l)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeBackendError(w, l, err)
		},
	}
	rp.ServeHTTP(w, r)
}

// forwardedValue renders RFC 7239. It is the HTTP equivalent of XCLIENT and the
// only client-origin header the backend reads, so it carries the address, the
// port and whether the client's leg was TLS.
func forwardedValue(r *http.Request, clientIP, localIP string) string {
	var b strings.Builder
	b.WriteString(`for="`)
	b.WriteString(net.JoinHostPort(clientIP, clientPort(r)))
	b.WriteString(`"`)
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	b.WriteString(";proto=" + proto)
	if localIP != "" {
		b.WriteString(`;by="` + localIP + `"`)
	}
	return b.String()
}

func clientPort(r *http.Request) string {
	_, port, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return "0"
	}
	return port
}

// backendDialer bounds a connection to a backend, the TLS handshake included,
// by one timeout: a crashed pod leaves an address nothing answers on, and the
// retry starts only when an attempt fails.
type backendDialer struct {
	timeout     time.Duration
	userTimeout time.Duration
	tls         *tls.Config
}

// dialer bounds a backend that is gone or stops reading: unacknowledged or
// untaken data past userTimeout drops the connection, and keepalive at the
// same pace finds one gone while it is waited on (#2988).
func (d backendDialer) dialer() *net.Dialer {
	if d.userTimeout <= 0 {
		return &net.Dialer{}
	}
	ut := d.userTimeout
	return &net.Dialer{
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: ut, Interval: ut},
		Control: func(_, _ string, rc syscall.RawConn) error {
			var serr error
			if err := rc.Control(func(fd uintptr) { serr = setUserTimeout(fd, ut) }); err != nil {
				return err
			}
			return serr
		},
	}
}

func (d backendDialer) plain(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	return d.dialer().DialContext(ctx, network, addr)
}

func (d backendDialer) withTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	raw, err := d.dialer().DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	cfg := d.tls.Clone()
	if cfg.ServerName == "" {
		if host, _, err := net.SplitHostPort(addr); err == nil {
			cfg.ServerName = host
		}
	}
	c := tls.Client(raw, cfg)
	if err := c.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return c, nil
}
