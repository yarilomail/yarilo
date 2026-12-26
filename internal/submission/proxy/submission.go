// Package proxy implements the outbound submission proxy.
// Accepts an authenticated session from an MUA and forwards it to
// the configured upstream MTA - one TCP connection per transaction, fail-closed.
package proxy

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-sasl"
	goSmtp "github.com/emersion/go-smtp"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Submission proxies outbound mail to the configured upstream MTA.
// One connection per transaction, fail-closed (4xx to client) on any transport error.
type Submission struct {
	cfg      config.RelayConfig
	hostname string // EHLO hostname sent to the upstream
}

func New(cfg config.RelayConfig, hostname string) *Submission {
	if hostname == "" {
		hostname = "localhost"
	}
	return &Submission{cfg: cfg, hostname: hostname}
}

// capabilities holds ESMTP extensions advertised by the upstream MTA.
type capabilities struct {
	has8BitMIME bool
	hasDSN      bool
	hasXCLIENT  bool
}

// Send relays one message as login (%u), logging under sid: relay auth is
// 451 4.7.0, SMTP rejections pass through, and a link broken after the
// connection is a *LinkError, which unwraps to 451 4.4.0.
func (s *Submission) Send(from string, rcpts []string, body io.Reader, clientIP net.IP, login, sid string) error {
	c, w, err := s.open(clientIP, login, sid)
	if err != nil {
		return err
	}
	defer c.Close()
	return send(c, w, from, rcpts, body)
}

// send is one transaction on an open client whose connection w watches.
func send(c *goSmtp.Client, w *watchConn, from string, rcpts []string, body io.Reader) error {
	// go-smtp refuses these itself, before a write, with a plain error that
	// would read as a broken link (#3001): they are final, so say so.
	addrs := append([]string{from}, rcpts...)
	for _, a := range addrs {
		if strings.ContainsAny(a, "\r\n") {
			return errAddressLine
		}
	}
	var opts *goSmtp.MailOptions
	if !allASCII(addrs) {
		if ok, _ := c.Extension("SMTPUTF8"); !ok {
			return errNoSMTPUTF8
		}
		opts = &goSmtp.MailOptions{UTF8: true}
	}
	if err := c.Mail(from, opts); err != nil {
		return sendErr(err, "MAIL", false)
	}
	for _, to := range rcpts {
		if err := c.Rcpt(to, nil); err != nil {
			return sendErr(err, "RCPT", false)
		}
	}
	d, err := c.Data()
	if err != nil {
		return sendErr(err, "DATA", false)
	}
	if _, err := io.Copy(d, body); err != nil {
		_ = d.Close()
		return sendErr(err, "DATA", false)
	}
	if err := d.Close(); err != nil {
		// Every write of the end of DATA went out: only the reply is missing.
		return sendErr(err, "end of DATA", !w.failed)
	}
	return nil
}

var (
	errAddressLine = &goSmtp.SMTPError{Code: 501, EnhancedCode: goSmtp.EnhancedCode{5, 1, 3}, Message: "An address contains CR or LF"}
	errNoSMTPUTF8  = &goSmtp.SMTPError{Code: 553, EnhancedCode: goSmtp.EnhancedCode{5, 6, 7}, Message: "An address is not ASCII, and the relay does not support SMTPUTF8"}
)

// LinkError is a link to the relay that broke during Send, at a stage. The
// SMTP reply it stands for is 451 4.4.0.
type LinkError struct {
	stage     string
	afterBody bool
	reply     *goSmtp.SMTPError
}

func (e *LinkError) Error() string { return "submission/proxy: the relay link broke at " + e.stage }
func (e *LinkError) Unwrap() error { return e.reply }

// Stage is the step the link broke at: MAIL, RCPT, DATA or "end of DATA".
func (e *LinkError) Stage() string { return e.stage }

// MayHaveSent says the end of DATA reached the relay and no reply came, so
// the relay may have taken the message.
func (e *LinkError) MayHaveSent() bool { return e.afterBody }

// sendErr is relayErr for Send: an SMTP reply passes through, a broken link is
// a *LinkError.
func sendErr(err error, stage string, afterBody bool) error {
	var smtpErr *goSmtp.SMTPError
	if errors.As(err, &smtpErr) {
		return smtpErr
	}
	reply, _ := relayErr(err, stage).(*goSmtp.SMTPError)
	return &LinkError{stage: stage, afterBody: afterBody, reply: reply}
}

// watchConn records a failed write, so Send knows whether the end of DATA left.
type watchConn struct {
	net.Conn
	failed bool
}

func (w *watchConn) Write(b []byte) (int, error) {
	n, err := w.Conn.Write(b)
	if err != nil {
		w.failed = true
	}
	return n, err
}

func allASCII(ss []string) bool {
	for _, s := range ss {
		for i := 0; i < len(s); i++ {
			if s[i] >= 0x80 {
				return false
			}
		}
	}
	return true
}

// Transaction is one relay transaction kept open from MAIL FROM to the end of
// DATA, so each command reaches the relay when the client sends it.
type Transaction struct {
	c *goSmtp.Client
}

// Begin opens the relay connection and sends MAIL FROM; errors as Send's.
func (s *Submission) Begin(from string, clientIP net.IP, login, sid string) (*Transaction, error) {
	c, _, err := s.open(clientIP, login, sid)
	if err != nil {
		return nil, err
	}
	if err := c.Mail(from, nil); err != nil {
		c.Close()
		return nil, relayErr(err, "MAIL")
	}
	return &Transaction{c: c}, nil
}

// Rcpt relays one RCPT TO; the relay's refusal is the client's reply.
func (t *Transaction) Rcpt(to string) error {
	return relayErr(t.c.Rcpt(to, nil), "RCPT")
}

// Data relays the message and ends the transaction and the connection.
func (t *Transaction) Data(body io.Reader) error {
	defer t.close()
	w, err := t.c.Data()
	if err != nil {
		return relayErr(err, "DATA")
	}
	if _, err := io.Copy(w, body); err != nil {
		_ = w.Close()
		return relayErr(err, "DATA")
	}
	return relayErr(w.Close(), "DATA")
}

// Abort ends an unfinished transaction and closes the relay connection.
func (t *Transaction) Abort() {
	t.close()
}

func (t *Transaction) close() {
	_ = t.c.Quit()
	_ = t.c.Close()
}

// relayErr passes a relay's SMTP reply through as it is; a transport failure
// becomes 451 4.4.0.
func relayErr(err error, stage string) error {
	if err == nil {
		return nil
	}
	var smtpErr *goSmtp.SMTPError
	if errors.As(err, &smtpErr) {
		return smtpErr
	}
	slog.Error("submission/proxy: send failed", "stage", stage, "err", err)
	return &goSmtp.SMTPError{
		Code:         451,
		EnhancedCode: goSmtp.EnhancedCode{4, 4, 0},
		Message:      "Upstream send error",
	}
}

// open connects and logs in to the relay as login (%u), logging under sid.
func (s *Submission) open(clientIP net.IP, login, sid string) (*goSmtp.Client, *watchConn, error) {
	if s.cfg.Host == "" {
		return nil, nil, &goSmtp.SMTPError{
			Code:         451,
			EnhancedCode: goSmtp.EnhancedCode{4, 3, 0},
			Message:      "Upstream MTA not configured",
		}
	}
	if login == "" && s.needsLogin() {
		slog.Error("submission/proxy: the relay names the sender, and the session has no user", "sid", sid)
		return nil, nil, errRelayAuth
	}

	c, w, err := s.dial()
	if err != nil {
		slog.Error("submission/proxy: connect failed", "host", s.cfg.Host, "err", err)
		return nil, nil, &goSmtp.SMTPError{
			Code:         451,
			EnhancedCode: goSmtp.EnhancedCode{4, 4, 0},
			Message:      "Failed to connect to upstream MTA",
		}
	}

	if err := c.Hello(s.hostname); err != nil {
		c.Close()
		slog.Error("submission/proxy: EHLO failed", "err", err)
		return nil, nil, &goSmtp.SMTPError{
			Code:         451,
			EnhancedCode: goSmtp.EnhancedCode{4, 4, 0},
			Message:      "Upstream EHLO failed",
		}
	}

	caps := s.probeCapabilities(c)
	slog.Debug("submission/proxy: upstream capabilities",
		"host", s.cfg.Host,
		"8bitmime", caps.has8BitMIME,
		"dsn", caps.hasDSN,
		"xclient", caps.hasXCLIENT,
	)

	if s.cfg.Trusted && caps.hasXCLIENT && clientIP != nil {
		if err := c.XClient(goSmtp.XClientData{Addr: clientIP}); err != nil {
			slog.Warn("submission/proxy: XCLIENT failed", "err", err)
		}
	}

	if authcid, authzid := s.relayAuth(login); authcid != "" {
		auth := sasl.NewPlainClient(authzid, authcid, s.cfg.Password)
		if err := c.Auth(auth); err != nil {
			c.Close()
			slog.Error("submission/proxy: relay auth failed", "sid", sid, "user", authcid, "for", authzid, "err", err)
			return nil, nil, errRelayAuth
		}
	}
	return c, w, nil
}

func (s *Submission) probeCapabilities(c *goSmtp.Client) capabilities {
	has8bit, _ := c.Extension("8BITMIME")
	hasDSN, _ := c.Extension("DSN")
	hasXCLIENT, _ := c.Extension("XCLIENT")
	return capabilities{
		has8BitMIME: has8bit,
		hasDSN:      hasDSN,
		hasXCLIENT:  hasXCLIENT,
	}
}

func (s *Submission) dial() (*goSmtp.Client, *watchConn, error) {
	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	ct := s.connectTimeout()

	var tc *tls.Config
	if s.cfg.SSL == "smtps" || s.cfg.SSL == "starttls" {
		var err error
		if tc, err = s.tlsConfig(); err != nil {
			return nil, nil, err
		}
	}
	raw, err := (&net.Dialer{Timeout: ct}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	w := &watchConn{Conn: raw}

	var c *goSmtp.Client
	switch s.cfg.SSL {
	case "smtps":
		conn := tls.Client(w, tc)
		ctx, cancel := context.Background(), context.CancelFunc(func() {})
		if ct > 0 {
			ctx, cancel = context.WithTimeout(ctx, ct)
		}
		err := conn.HandshakeContext(ctx)
		cancel()
		if err != nil {
			raw.Close()
			return nil, nil, err
		}
		c = goSmtp.NewClient(conn)
	case "starttls":
		var startErr error
		c, startErr = goSmtp.NewClientStartTLS(w, tc)
		if startErr != nil {
			raw.Close()
			return nil, nil, startErr
		}
	default: // "no"
		c = goSmtp.NewClient(w)
	}

	cmd := s.commandTimeout()
	c.CommandTimeout = cmd
	c.SubmissionTimeout = cmd + 2*time.Minute
	return c, w, nil
}

// tlsConfig verifies the relay against submission_relay_ssl_ca when set, the
// system roots otherwise.
func (s *Submission) tlsConfig() (*tls.Config, error) {
	tc := &tls.Config{
		ServerName:         s.cfg.Host,
		InsecureSkipVerify: !s.cfg.SSLVerify, //nolint:gosec
	}
	if s.cfg.SSLCA == "" {
		return tc, nil
	}
	pem, err := os.ReadFile(s.cfg.SSLCA)
	if err != nil {
		return nil, fmt.Errorf("submission/proxy: relay CA: %w", err)
	}
	tc.RootCAs = x509.NewCertPool()
	if !tc.RootCAs.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("submission/proxy: relay CA %s holds no certificate", s.cfg.SSLCA)
	}
	return tc, nil
}

func (s *Submission) connectTimeout() time.Duration {
	return time.Duration(s.cfg.ConnectTimeout) * time.Second
}

func (s *Submission) commandTimeout() time.Duration {
	return time.Duration(s.cfg.CommandTimeout) * time.Second
}

// relayAuth is the PLAIN identity the relay is given: the relay user, or with a
// master user that master acting for the relay user, as the reference does.
func (s *Submission) relayAuth(login string) (authcid, authzid string) {
	user := strings.NewReplacer("%{user}", login, "%u", login).Replace(s.cfg.User)
	if s.cfg.MasterUser != "" {
		return s.cfg.MasterUser, cmp.Or(user, login)
	}
	return user, ""
}

// needsLogin: a relay user built from %u, or a master acting for nobody named,
// cannot be given without the session's user.
func (s *Submission) needsLogin() bool {
	return (s.cfg.MasterUser != "" && s.cfg.User == "") ||
		strings.Contains(s.cfg.User, "%u") || strings.Contains(s.cfg.User, "%{user}")
}

// errRelayAuth is what the client is told when the relay cannot be logged in
// to; the reason goes to the log with the session id.
var errRelayAuth = &goSmtp.SMTPError{
	Code:         451,
	EnhancedCode: goSmtp.EnhancedCode{4, 7, 0},
	Message:      "Temporary authentication failure, try again later",
}
