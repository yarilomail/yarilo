// Package submission implements the submission servers (port 587 / 465). AUTH is
// required; messages are relayed to the configured upstream MTA via
// protocol.submission.relay. No MX inbound - external MTAs deliver to LMTP (port 24).
package submission

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-sasl"
	goSmtp "github.com/emersion/go-smtp"
	proxyproto "github.com/pires/go-proxyproto"

	authrelay "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/oauth2"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/submission/proxy"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Authenticator verifies submission AUTH credentials.
type Authenticator interface {
	AuthPlain(username, password string) error
}

// MasterAuthenticator extends Authenticator with the SASL PLAIN authzid surface
// (master-user impersonation). The session SASL hook type-asserts into it to
// decide whether to honour a distinct authzid; AuthPlain-only adapters are
// unaffected.
type MasterAuthenticator interface {
	AuthPlainMaster(authzid, authid, password string) error
}

// Options configures the submission server.
type Options struct {
	// Mechanisms is auth.mechanisms: nil offers what the session can run, a
	// list cuts it, the same in every protocol (#2830).
	Mechanisms []string
	// Infrastructure (per-listener; set by backend from ServiceConfig).
	HAProxy        bool
	HAProxyTimeout time.Duration
	HAProxyNets    []*net.IPNet
	// AuthAddr is the host:port of yarilo-auth used by the PreambleListener to
	// verify session tokens forwarded by login pods.
	AuthAddr string
	AuthTLS  *tls.Config
	// AuthClient sets how the yarilo-auth client waits (auth_client settings).
	AuthClient  authrelay.Options
	PreambleTLS *tls.Config // internal mTLS on the data path (#824)
	// PreambleReadTimeout bounds the read of the preamble (login.preamble_read_timeout).
	PreambleReadTimeout time.Duration
	DisablePlainAuth    bool
	// TLSConfig enables STARTTLS on plain-text listeners (port 587).
	// For implicit TLS (port 465) the listener is wrapped in Serve(_, tlsCfg).
	TLSConfig *tls.Config
	// Protocol-level settings.
	Config config.SubmissionProtocolConfig
	// AuthRelay carries every credential to yarilo-auth, which runs the
	// mechanism. Required: a session verifies nothing itself (#1733).
	AuthRelay *authrelay.Client
	Proxy     *proxy.Submission

	// FailureDelay delays surfacing an auth failure by this duration, equalising
	// wall-clock across failure causes so timing carries no signal. Zero disables.
	FailureDelay time.Duration

	// OAuth2Enabled advertises and accepts the OAUTHBEARER SASL mechanism. Set
	// when at least one OAuth provider is configured under auth.oauth2.
	OAuth2Enabled bool
}

// Server is the submission server (port 587 / 465).
type Server struct {
	opts        Options
	subSrv      *goSmtp.Server
	workarounds submissionWorkarounds
}

// New creates the submission server. Call Serve to start it.
func New(opts Options) *Server {
	wa, unknown := parseWorkarounds(opts.Config.Workarounds)
	if len(unknown) > 0 {
		slog.Warn("submission: unknown client workarounds ignored",
			"values", unknown, "known", knownWorkarounds())
	}
	s := &Server{opts: opts, workarounds: wa}
	be := &backend{srv: s}
	srv := goSmtp.NewServer(be)
	srv.Domain = opts.Config.Hostname
	srv.MaxMessageBytes = opts.Config.MaxMsgSize
	if r := opts.Config.MaxRecipients; r > 0 {
		srv.MaxRecipients = r
	}
	srv.MaxLineLength = opts.Config.MaxLineLength
	srv.AllowInsecureAuth = !opts.DisablePlainAuth
	// client_idle_timeout also ends the relay transaction the session holds:
	// no relay connection waits longer.
	srv.ReadTimeout = time.Duration(opts.Config.ClientIdleTimeout) * time.Second
	srv.WriteTimeout = time.Duration(opts.Config.WriteTimeout) * time.Second
	srv.TLSConfig = opts.TLSConfig
	s.subSrv = srv
	return s
}

// Serve starts the submission listener. tlsCfg non-nil = implicit TLS (port
// 465); STARTTLS is handled by go-smtp when TLSConfig is set on the server.
func (s *Server) Serve(ln net.Listener, tlsCfg *tls.Config) error {
	slog.Info("submission: listening", "addr", ln.Addr().String())
	if tlsCfg != nil {
		ln = tls.NewListener(ln, tlsCfg)
	}
	if s.opts.HAProxy {
		ln = &proxyproto.Listener{
			Listener:          ln,
			ConnPolicy:        proxyPolicy(s.opts.HAProxyNets),
			ReadHeaderTimeout: s.haproxyTimeout(),
		}
	}
	// PreambleListener terminates internal mTLS (#824). The workaround wrapper
	// line-scans through its own bufio.Reader, so it MUST sit above TLS on the
	// decrypted SMTP stream; under TLS it mangled the ClientHello (#826).
	// proxyproto stays below (PROXY header is pre-TLS).
	if s.opts.AuthAddr != "" {
		ln = &loginproto.PreambleListener{Listener: ln, AuthAddr: s.opts.AuthAddr, AuthTLS: s.opts.AuthTLS, AuthClient: s.opts.AuthClient, ExpectedService: "submission", TLSConfig: s.opts.PreambleTLS, ReadTimeout: s.opts.PreambleReadTimeout}
	}
	if s.workarounds != 0 {
		ln = &workaroundListener{Listener: ln, workarounds: s.workarounds}
	}
	return s.subSrv.Serve(ln)
}

func (s *Server) haproxyTimeout() time.Duration { return s.opts.HAProxyTimeout }

func proxyPolicy(nets []*net.IPNet) proxyproto.ConnPolicyFunc {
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

// ---- backend / session --------------------------------------------------

type backend struct{ srv *Server }

func (b *backend) NewSession(c *goSmtp.Conn) (goSmtp.Session, error) {
	remoteIP := connRemoteIP(c)
	username := ""
	sid := ""
	if pc := loginproto.UnwrapPreambleConn(c.Conn()); pc != nil {
		username = pc.Username
		sid = pc.SessionID
	}
	return &session{srv: b.srv, conn: c, remoteIP: remoteIP, username: username, sid: sid}, nil
}

type session struct {
	srv      *Server
	conn     *goSmtp.Conn
	remoteIP net.IP
	// liveRelay is a relayed SASL exchange this session started; cancelled on
	// teardown so an aborted AUTH frees the service's half at once.
	liveRelay *authrelay.RelayServer
	username  string // set from preamble for pre-authenticated sessions
	sid       string // cross-service correlation ID from login-proxy
	from      string
	rcpts     []string // recipients the relay accepted
	// relay is the open relay transaction, from MAIL FROM to the end of DATA.
	relay *proxy.Transaction
}

// Reset runs on RSET and after every DATA.
func (s *session) Reset() {
	slog.Debug("submission: command", "sid", s.sid, "cmd", "RSET")
	s.abortRelay()
	s.from = ""
	s.rcpts = nil
}

// Logout runs on QUIT, a dropped connection and the idle timeout.
func (s *session) Logout() error {
	slog.Debug("submission: command", "sid", s.sid, "cmd", "QUIT")
	s.abortRelay()
	s.cancelRelay()
	return nil
}

func (s *session) abortRelay() {
	if s.relay != nil {
		s.relay.Abort()
		s.relay = nil
	}
}

// Mail opens the relay transaction: each command reaches the relay as the
// client sends it, and the relay's reply is the client's.
func (s *session) Mail(from string, _ *goSmtp.MailOptions) error {
	slog.Debug("submission: command", "sid", s.sid, "cmd", "MAIL", "from", from)
	s.abortRelay()
	p := s.srv.opts.Proxy
	if p == nil {
		return &goSmtp.SMTPError{
			Code:         451,
			EnhancedCode: goSmtp.EnhancedCode{4, 3, 0},
			Message:      "Upstream MTA not configured",
		}
	}
	t, err := p.Begin(from, s.remoteIP, s.username, s.sid)
	if err != nil {
		slog.Info("submission: proxy rejected", "sid", s.sid, "from", from, "cmd", "MAIL", "err", err, "result", "fail")
		return err
	}
	s.from, s.relay = from, t
	return nil
}

func (s *session) Rcpt(to string, _ *goSmtp.RcptOptions) error {
	slog.Debug("submission: command", "sid", s.sid, "cmd", "RCPT", "to", to)
	if s.relay == nil {
		return &goSmtp.SMTPError{Code: 503, EnhancedCode: goSmtp.EnhancedCode{5, 5, 1}, Message: "Missing MAIL FROM command."}
	}
	if err := s.relay.Rcpt(to); err != nil {
		slog.Info("submission: proxy rejected", "sid", s.sid, "from", s.from, "cmd", "RCPT", "to", to, "err", err, "result", "fail")
		return err
	}
	s.rcpts = append(s.rcpts, to)
	return nil
}

func (s *session) Data(r io.Reader) error {
	t := s.relay
	s.relay = nil
	if t == nil {
		return &goSmtp.SMTPError{Code: 503, EnhancedCode: goSmtp.EnhancedCode{5, 5, 1}, Message: "Missing MAIL FROM command."}
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Abort()
		return fmt.Errorf("submission/data: read: %w", err)
	}
	body := data
	if s.srv.opts.Config.AddReceivedHeader {
		body = append([]byte(s.receivedHeader()), data...)
	}
	if err := t.Data(bytes.NewReader(body)); err != nil {
		slog.Info("submission: proxy rejected", "sid", s.sid, "from", s.from, "cmd", "DATA", "err", err, "result", "fail")
		return err
	}
	slog.Info("submission: proxied", "sid", s.sid, "from", s.from, "rcpts", s.rcpts, "size", len(body), "result", "ok")
	return nil
}

func (s *session) receivedHeader() string {
	helo := ""
	tlsActive := false
	if s.conn != nil {
		helo = s.conn.Hostname()
		_, tlsActive = s.conn.TLSConnectionState()
	}
	with := "ESMTPA"
	if tlsActive {
		with = "ESMTPSA"
	}
	hostname := s.srv.opts.Config.Hostname
	if hostname == "" {
		hostname = "yarilo"
	}
	client := s.remoteIP.String()
	if helo == "" {
		helo = client
	}
	return fmt.Sprintf("Received: from %s ([%s])\r\n\tby %s with %s;\r\n\t%s\r\n",
		helo, client, hostname, with, time.Now().UTC().Format(time.RFC1123Z))
}

// AuthMechanisms advertises supported SASL mechanisms. PLAIN is single-line
// base64 of \0user\0pass (RFC 4616); LOGIN is two interactive prompts (legacy);
// OAUTHBEARER (RFC 7628) only when an OAuth provider is configured.
func (s *session) AuthMechanisms() []string {
	out := []string{sasl.Plain, sasl.Login}
	if s.srv.opts.OAuth2Enabled {
		out = append(out, sasl.OAuthBearer)
		out = append(out, sasl.XOAuth2)
	}
	for _, mech := range s.scramMechanisms() {
		if strings.HasSuffix(mech, "-PLUS") && s.tlsExporter() == nil {
			continue
		}
		out = append(out, mech)
	}
	// auth.mechanisms decides, as in the auth service and the proxies (#2830).
	return slices.DeleteFunc(out, func(m string) bool { return !protocol.Allowed(s.srv.opts.Mechanisms, m) })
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

// scramMechanisms names the SCRAM the auth service announced; the session holds
// no verifier of its own (#1733).
func (s *session) scramMechanisms() []string {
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

// scramServer runs the mechanism through the service when a relay is set.
func (s *session) scramServer(mech string) (sasl.Server, error) {
	var cb []byte
	if strings.HasSuffix(mech, "-PLUS") {
		if cb = s.tlsExporter(); cb == nil {
			return nil, goSmtp.ErrAuthUnknownMechanism
		}
	}
	relay := s.srv.opts.AuthRelay
	if relay == nil {
		return nil, goSmtp.ErrAuthUnknownMechanism
	}
	// Held so an AUTH the client aborts frees the service's half at once,
	// rather than waiting out its deadline there (#1733).
	s.cancelRelay()
	srv := authrelay.NewRelayServer(relay, mech, "submission", s.remoteIP.String(), loginproto.LocalIP(s.conn.Conn()), s.sid, cb)
	srv.OnSuccess = func(res *authrelay.AuthResult) error { return s.completeSCRAMLogin(res.Username) }
	s.liveRelay = srv
	return srv, nil
}

// authPlain runs a password login in the auth service. authzid is the
// impersonation target: empty for an ordinary login, the master's target else.
func (s *session) authPlain(authzid, authid, password string) error {
	relay := s.srv.opts.AuthRelay
	if relay == nil {
		return errNoAuthService
	}
	res, err := relay.AuthenticateAs(authzid, authid, password, "submission", s.remoteIP.String(), loginproto.LocalIP(s.conn.Conn()), s.sid)
	if err != nil {
		return goSmtp.ErrAuthFailed
	}
	s.username = res.Username
	return nil
}

// errNoAuthService is what a session answers when no auth service is wired: a
// startup check refuses that config, so reaching it is a bug, not a state.
var errNoAuthService = errors.New("submission: no auth service configured")

// completeSCRAMLogin is the OnSuccess hook for the session's SCRAM adapter: the
// credential is verified, and the user is the one the relay is told.
func (s *session) completeSCRAMLogin(username string) error {
	s.username = username
	return nil
}

// tlsExporter returns the 32-byte RFC 9266 channel-binding material from the
// underlying TLS conn, or nil when the connection is not TLS 1.3+.
func (s *session) tlsExporter() []byte {
	if s.conn == nil {
		return nil
	}
	state, ok := s.conn.TLSConnectionState()
	if !ok {
		return nil
	}
	if state.Version < tls.VersionTLS13 {
		return nil
	}
	out, err := state.ExportKeyingMaterial("EXPORTER-Channel-Binding", nil, 32)
	if err != nil {
		return nil
	}
	return out
}

// Auth returns a sasl.Server for the requested mechanism. PLAIN honours authzid
// via MasterAuthenticator when supported; LOGIN has no authzid surface so it
// dispatches to plain AuthPlain; OAUTHBEARER routes the bearer token through
// AuthPlain (the OAuth passdb reads it from req.Password).
func (s *session) Auth(mech string) (sasl.Server, error) {
	if !protocol.Allowed(s.srv.opts.Mechanisms, mech) {
		return nil, goSmtp.ErrAuthUnknownMechanism
	}
	switch mech {
	case sasl.Plain:
		return sasl.NewPlainServer(s.authPlainSASL), nil
	case sasl.Login:
		return sasl.NewLoginServer(func(username, password string) error {
			return s.authPlain("", username, password)
		}), nil
	case sasl.OAuthBearer:
		if !s.srv.opts.OAuth2Enabled {
			return nil, goSmtp.ErrAuthUnknownMechanism
		}
		return oauth2.NewOAuthBearerSASLServer(s.authOAuthBearerSASL), nil
	case sasl.XOAuth2:
		if !s.srv.opts.OAuth2Enabled {
			return nil, goSmtp.ErrAuthUnknownMechanism
		}
		return oauth2.NewXOAuth2SASLServer(s.authXOAuth2SASL), nil
	case sasl.ScramSha256, sasl.ScramSha256Plus, sasl.ScramSha1, sasl.ScramSha1Plus:
		return s.scramServer(mech)
	}
	return nil, goSmtp.ErrAuthUnknownMechanism
}

// authOAuthBearerSASL is the OAuthBearerAuthenticator callback. go-sasl has
// parsed the GS2 envelope; it maps (Username, Token) onto AuthPlain
// (token-as-password) so the OAuth passdb sees it.
func (s *session) authOAuthBearerSASL(opts sasl.OAuthBearerOptions) *sasl.OAuthBearerError {
	if err := s.authPlain("", opts.Username, opts.Token); err != nil {
		if d := s.srv.opts.FailureDelay; d > 0 {
			time.Sleep(d)
		}
		slog.Info("submission: auth failed",
			"sid", s.sid,
			"user", opts.Username,
			"mech", "OAUTHBEARER",
			"remoteIP", connRemoteIP(s.conn).String(),
			"result", "fail",
		)
		return &sasl.OAuthBearerError{
			Status:  "invalid_token",
			Schemes: "bearer",
		}
	}
	slog.Info("submission: login",
		"sid", s.sid,
		"user", opts.Username,
		"mech", "OAUTHBEARER",
		"remoteIP", connRemoteIP(s.conn).String(),
		"result", "ok",
	)
	return nil
}

// authXOAuth2SASL mirrors authOAuthBearerSASL for the XOAUTH2 wire format; only
// the struct type carrying (Username, Token) differs.
func (s *session) authXOAuth2SASL(opts sasl.XOAuth2Options) *sasl.OAuthBearerError {
	if err := s.authPlain("", opts.Username, opts.Token); err != nil {
		if d := s.srv.opts.FailureDelay; d > 0 {
			time.Sleep(d)
		}
		slog.Info("submission: auth failed",
			"sid", s.sid,
			"user", opts.Username,
			"mech", "XOAUTH2",
			"remoteIP", connRemoteIP(s.conn).String(),
			"result", "fail",
		)
		return &sasl.OAuthBearerError{
			Status:  "invalid_token",
			Schemes: "bearer",
		}
	}
	slog.Info("submission: login",
		"sid", s.sid,
		"user", opts.Username,
		"mech", "XOAUTH2",
		"remoteIP", connRemoteIP(s.conn).String(),
		"result", "ok",
	)
	return nil
}

// authPlainSASL is the PlainAuthenticator callback for SMTP AUTH PLAIN. Empty
// authzid (or authzid == authid) takes the regular path; a distinct authzid
// routes through MasterAuthenticator when supported, else fails opaquely. On
// success master_user is empty for a regular login, set on impersonation.
func (s *session) authPlainSASL(authzid, authid, password string) error {
	target := authid
	master := ""
	var err error
	if authzid == "" || authzid == authid {
		err = s.authPlain("", authid, password)
	} else {
		err = s.authPlain(authzid, authid, password)
		if err == nil {
			target = authzid
			master = authid
		}
	}
	if err != nil {
		// Timing-leak mitigation: same wall-clock for every failure cause.
		if d := s.srv.opts.FailureDelay; d > 0 {
			time.Sleep(d)
		}
		slog.Info("submission: auth failed",
			"sid", s.sid,
			"user", authid,
			"remoteIP", connRemoteIP(s.conn).String(),
			"result", "fail",
		)
		return err
	}
	slog.Info("submission: login",
		"sid", s.sid,
		"user", target,
		"master_user", master,
		"remoteIP", connRemoteIP(s.conn).String(),
		"result", "ok",
	)
	return nil
}

// ---- helpers ------------------------------------------------------------

func connRemoteIP(c *goSmtp.Conn) net.IP {
	addr := c.Conn().RemoteAddr()
	if tcp, ok := addr.(*net.TCPAddr); ok {
		return tcp.IP
	}
	return net.IPv4zero
}
