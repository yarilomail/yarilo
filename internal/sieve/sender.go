package sieve

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/textproto"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/emersion/go-sasl"
	goSmtp "github.com/emersion/go-smtp"
	"github.com/foxcpp/go-sieve/interp"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Sender dispatches outbound mail for Sieve redirect and vacation actions
// using a configured upstream MTA (submission_host).
type Sender struct {
	cfg config.SieveConfig
	// send replaces submit in tests.
	send func(ctx context.Context, from string, to []string, body *bytes.Reader) error
	// limit is sieve_send_rate_limit, shared with the engine's redirects.
	limit *sendLimit
}

func newSender(cfg config.SieveConfig) *Sender {
	return &Sender{cfg: cfg}
}

// sendRedirect forwards the original message to addr with the original envelope-from.
func (s *Sender) sendRedirect(ctx context.Context, envFrom, addr string, raw []byte) error {
	send := s.send
	if send == nil {
		send = s.submit
	}
	return send(ctx, envFrom, []string{addr}, bytes.NewReader(raw))
}

func (s *Sender) submit(ctx context.Context, from string, to []string, body *bytes.Reader) error {
	c, err := s.dial(ctx)
	if err != nil {
		return fmt.Errorf("sieve/sender: dial %s: %w", s.cfg.SubmissionHost, err)
	}
	defer c.Close()

	if err := c.Hello("localhost"); err != nil {
		return fmt.Errorf("sieve/sender: EHLO: %w", err)
	}

	if user := os.Getenv("YARILO_SIEVE_SUBMISSION_USER"); user != "" {
		auth := sasl.NewPlainClient("", user, os.Getenv("YARILO_SIEVE_SUBMISSION_PASSWORD"))
		if err := c.Auth(auth); err != nil {
			return fmt.Errorf("sieve/sender: AUTH: %w", err)
		}
	}

	if err := c.SendMail(from, to, body); err != nil {
		return fmt.Errorf("sieve/sender: DATA: %w", err)
	}
	return nil
}

func (s *Sender) dial(ctx context.Context) (*goSmtp.Client, error) {
	host, port, err := net.SplitHostPort(s.cfg.SubmissionHost)
	if err != nil {
		// No port - use default 25.
		host = s.cfg.SubmissionHost
		port = "25"
	}
	addr := net.JoinHostPort(host, port)
	nd := &net.Dialer{Timeout: s.connectTimeout()}

	var c *goSmtp.Client
	mode := strings.ToLower(s.cfg.SubmissionSSL)
	var tc *tls.Config
	if mode != "no" && mode != "" {
		if tc, err = s.tlsConfig(host); err != nil {
			return nil, err
		}
	}
	switch mode {
	case "smtps", "submissions":
		d := &tls.Dialer{
			NetDialer: nd,
			Config:    tc,
		}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		c = goSmtp.NewClient(conn)
	case "starttls":
		conn, err := nd.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		c, err = goSmtp.NewClientStartTLS(conn, tc)
		if err != nil {
			conn.Close()
			return nil, err
		}
	default:
		conn, err := nd.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		c = goSmtp.NewClient(conn)
	}

	cmd := s.commandTimeout()
	c.CommandTimeout = cmd
	c.SubmissionTimeout = cmd + 2*time.Minute
	return c, nil
}

// tlsConfig verifies the MTA against sieve_submission_ssl_ca when set, the
// system roots otherwise.
func (s *Sender) tlsConfig(host string) (*tls.Config, error) {
	tc := &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: !s.cfg.SubmissionSSLVerify, //nolint:gosec
	}
	if s.cfg.SubmissionSSLCA == "" {
		return tc, nil
	}
	pem, err := os.ReadFile(s.cfg.SubmissionSSLCA)
	if err != nil {
		return nil, fmt.Errorf("sieve/sender: MTA CA: %w", err)
	}
	tc.RootCAs = x509.NewCertPool()
	if !tc.RootCAs.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("sieve/sender: MTA CA %s holds no certificate", s.cfg.SubmissionSSLCA)
	}
	return tc, nil
}

func (s *Sender) connectTimeout() time.Duration {
	return time.Duration(s.cfg.SubmissionTimeout) * time.Second
}

func (s *Sender) commandTimeout() time.Duration {
	return time.Duration(s.cfg.SubmissionTimeout) * time.Second
}

// isAutoSubmitted reports whether the message was automatically generated
// (Auto-Submitted header present and not "no").
func isAutoSubmitted(hdr textproto.MIMEHeader) bool {
	v := strings.ToLower(strings.TrimSpace(hdr.Get("Auto-Submitted")))
	return v != "" && v != "no"
}

// sendNotify dispatches an RFC 5435 enotify action.
// Only the mailto: method is sent via SMTP; other methods are logged and dropped.
func (s *Sender) sendNotify(ctx context.Context, opts FilterOptions, hdr textproto.MIMEHeader, n interp.ActionNotify) error {
	// RFC 5435 §2.7: do not send notifications for auto-submitted messages.
	if isAutoSubmitted(hdr) {
		return nil
	}
	if !strings.HasPrefix(strings.ToLower(n.Method), "mailto:") {
		slog.Warn("sieve/sender: unsupported notify method, dropped", "method", n.Method, "user", opts.Username)
		return nil
	}

	u, err := url.Parse(n.Method)
	if err != nil {
		return fmt.Errorf("sieve/sender: parse mailto URI %q: %w", n.Method, err)
	}
	recipient := u.Opaque
	if recipient == "" {
		return fmt.Errorf("sieve/sender: mailto URI has no recipient: %q", n.Method)
	}

	q := u.Query()
	subject := q.Get("subject")
	if subject == "" {
		subject = "Notification"
	}
	body := n.Message
	if body == "" {
		body = q.Get("body")
	}

	// Envelope-from: use original sender (default behavior).
	// Falls back to <> if original message had null sender.
	envelopeFrom := opts.EnvFrom

	var from string
	if opts.EnvTo != "" {
		from = s.generatedFrom(opts, opts.EnvTo, "notify_default")
	} else if from = ownFrom(opts, n.From, "notify"); from == "" {
		from = opts.Username
	}

	// Every address of the mailto: counts against the send limit.
	var allowed []string
	for _, a := range strings.Split(recipient, ",") {
		if a = strings.TrimSpace(a); a != "" && s.limit.allow(ctx, opts.Username, opts.HomeDir, "notify") {
			allowed = append(allowed, a)
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	recipient = strings.Join(allowed, ",")
	msg := buildNotifyMessage(from, recipient, subject, body, opts.Username)
	send := s.send
	if send == nil {
		send = s.submit
	}
	if err := send(ctx, envelopeFrom, allowed, bytes.NewReader(msg)); err != nil {
		return fmt.Errorf("sieve/sender: notify send to %s: %w", recipient, err)
	}
	// Breadcrumb (#625): confirm the enotify fired. Only the destination address
	// and user - never the notify method's options (may carry credentials) or body.
	slog.Debug("sieve/sender: notification sent", "user", opts.Username, "recipient", recipient)
	return nil
}

// sendReport dispatches an ARF (RFC 5965) feedback report about the current
// message to the target address (vnd.yarilo.report). The report is sent From the
// reporting mailbox; envelope-from is the reporting mailbox so a bounce returns
// to it rather than looping to the original sender.
func (s *Sender) sendReport(ctx context.Context, opts FilterOptions, r interp.ActionReport) error {
	if r.Target == "" {
		return fmt.Errorf("sieve/sender: report has no target")
	}
	from := s.generatedFrom(opts, opts.EnvTo, "report_default")
	ua := s.cfg.ReportUserAgent
	if ua == "" {
		ua = "yarilo"
	}
	msg := buildReportMessage(from, r.Target, ua, opts.EnvFrom, opts.EnvTo, r, opts.MsgRaw)
	send := s.send
	if send == nil {
		send = s.submit
	}
	if err := send(ctx, from, []string{r.Target}, bytes.NewReader(msg)); err != nil {
		return fmt.Errorf("sieve/sender: report send to %s: %w", r.Target, err)
	}
	return nil
}

// buildReportMessage constructs an RFC 5965 multipart/report feedback message:
// a human-readable part, a machine-readable message/feedback-report part, and
// the reported message (full, or headers-only when requested).
func buildReportMessage(from, to, userAgent, origMailFrom, origRcptTo string, r interp.ActionReport, orig []byte) []byte {
	boundary := fmt.Sprintf("yarilo-report-%d", time.Now().UnixNano())
	now := time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 +0000")

	var b bytes.Buffer
	b.WriteString("X-Sieve: yarilo\r\n")
	fmt.Fprintf(&b, "Message-ID: <%d.sieve-report@yarilo>\r\n", time.Now().UnixNano())
	fmt.Fprintf(&b, "Date: %s\r\n", now)
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Subject: %s report\r\n", r.FeedbackType)
	b.WriteString("Auto-Submitted: auto-generated (report)\r\n")
	// Not in the reference: kept, so Exchange sends no auto-reply back.
	b.WriteString("X-Auto-Response-Suppress: All\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	fmt.Fprintf(&b, "Content-Type: multipart/report; report-type=feedback-report; boundary=\"%s\"\r\n", boundary)
	b.WriteString("\r\n")

	// Part 1: human-readable explanation.
	fmt.Fprintf(&b, "--%s\r\n", boundary)
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n\r\n")
	b.WriteString(r.Message)
	b.WriteString("\r\n\r\n")

	// Part 2: machine-readable feedback report (RFC 5965 §3.1).
	fmt.Fprintf(&b, "--%s\r\n", boundary)
	b.WriteString("Content-Type: message/feedback-report\r\n\r\n")
	b.WriteString("Version: 1\r\n")
	fmt.Fprintf(&b, "Feedback-Type: %s\r\n", r.FeedbackType)
	fmt.Fprintf(&b, "User-Agent: %s\r\n", userAgent)
	if origMailFrom != "" {
		fmt.Fprintf(&b, "Original-Mail-From: %s\r\n", origMailFrom)
	}
	if origRcptTo != "" {
		fmt.Fprintf(&b, "Original-Rcpt-To: %s\r\n", origRcptTo)
	}
	fmt.Fprintf(&b, "Arrival-Date: %s\r\n", now)
	b.WriteString("\r\n")

	// Part 3: the reported message (full or headers-only).
	fmt.Fprintf(&b, "--%s\r\n", boundary)
	if r.HeadersOnly {
		b.WriteString("Content-Type: text/rfc822-headers\r\n\r\n")
		b.Write(messageHeaders(orig))
	} else {
		b.WriteString("Content-Type: message/rfc822\r\n\r\n")
		b.Write(orig)
	}
	b.WriteString("\r\n")

	fmt.Fprintf(&b, "--%s--\r\n", boundary)
	return b.Bytes()
}

// messageHeaders returns the header block of raw (everything up to and including
// the blank separator line), for the headers-only report variant.
func messageHeaders(raw []byte) []byte {
	if i := bytes.Index(raw, []byte("\r\n\r\n")); i >= 0 {
		return raw[:i+4]
	}
	if i := bytes.Index(raw, []byte("\n\n")); i >= 0 {
		return raw[:i+2]
	}
	return raw
}

// buildNotifyMessage constructs a minimal RFC 5435 notification email; owner
// is the address of the user whose script sent it (RFC 5436 §2.7).
func buildNotifyMessage(from, to, subject, body, owner string) []byte {
	var b bytes.Buffer
	b.WriteString("X-Sieve: yarilo\r\n")
	fmt.Fprintf(&b, "Message-ID: <%d.sieve-notify@yarilo>\r\n", time.Now().UnixNano())
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 +0000"))
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", subject)
	fmt.Fprintf(&b, "Auto-Submitted: auto-notified; owner-email=%q\r\n", oneLine(owner))
	b.WriteString("Precedence: bulk\r\n")
	// Not in the reference: kept, so Exchange sends no auto-reply back.
	b.WriteString("X-Auto-Response-Suppress: All\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("\r\n")
	b.WriteString(body)
	return b.Bytes()
}
