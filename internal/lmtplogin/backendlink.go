package lmtplogin

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	goSmtp "github.com/emersion/go-smtp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/internal/lmtpreply"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
)

// One connection a backend for the inbound session (#2724, step 2). Every
// recipient of a message that a backend owns goes there in one transaction,
// and the next message on the session reuses the connection after RSET: dial,
// TLS, preamble and LHLO once a session, not once a recipient.

// backendLinksRedialled counts connections found closed between two messages
// and dialled again.
var backendLinksRedialled = promauto.NewCounter(prometheus.CounterOpts{
	Name: "yarilo_lmtp_login_backend_redials_total",
	Help: "Backend connections found closed between two messages of a session and dialled again.",
})

// backendLink is a session's open connection to one backend.
type backendLink struct {
	conn net.Conn
	c    *goSmtp.Client
}

func (l *backendLink) close() { l.conn.Close() } //nolint:errcheck

// openLink dials addr, writes the preamble and says LHLO.
func openLink(addr, hostname string, pre loginproto.Preamble, timeout time.Duration, tlsCfg *tls.Config) (*backendLink, error) {
	start := time.Now()
	conn, err := dialBackend(addr, timeout, tlsCfg)
	if err != nil {
		return nil, err
	}
	observeBackendPhase(backendPhaseDial, start)
	if tc, ok := conn.(*tls.Conn); ok {
		backendTLSHandshakes.WithLabelValues(strconv.FormatBool(tc.ConnectionState().DidResume)).Inc()
	}
	stop := time.AfterFunc(timeout, func() { conn.Close() })
	defer stop.Stop()
	// The preamble goes before the greeting is read: the backend's
	// PreambleListener consumes it first.
	if _, err := fmt.Fprint(conn, pre.Format()); err != nil {
		conn.Close()
		return nil, fmt.Errorf("lmtplogin: write preamble: %w", err)
	}
	c := goSmtp.NewClientLMTP(conn)
	// The backend takes ORCPT without announcing DSN.
	c.ForceORCPT = true
	if err := c.Hello(hostname); err != nil {
		conn.Close()
		return nil, fmt.Errorf("lmtplogin: LHLO: %w", err)
	}
	return &backendLink{conn: conn, c: c}, nil
}

// takeLink hands out the session's connection to addr, if one is held; it
// is the caller's until putLink.
func (s *session) takeLink(addr string) *backendLink {
	s.linksMu.Lock()
	defer s.linksMu.Unlock()
	l := s.links[addr]
	delete(s.links, addr)
	return l
}

func (s *session) putLink(addr string, l *backendLink) {
	s.linksMu.Lock()
	defer s.linksMu.Unlock()
	if s.links == nil {
		s.links = map[string]*backendLink{}
	}
	s.links[addr] = l
}

// closeLinks closes every held backend connection.
func (s *session) closeLinks() {
	s.linksMu.Lock()
	defer s.linksMu.Unlock()
	for addr, l := range s.links {
		l.close()
		delete(s.links, addr)
	}
}

// link returns a connection to addr ready for MAIL: the held one after RSET,
// or a new one. A held one that fails RSET was closed since the last message,
// and is dialled again once.
func (s *session) link(addr string, timeout time.Duration) (*backendLink, error) {
	pre := loginproto.Preamble{Addr: s.peerIP}
	if l := s.takeLink(addr); l != nil {
		stop := time.AfterFunc(timeout, func() { l.close() })
		err := l.c.Reset()
		stop.Stop()
		if err == nil {
			return l, nil
		}
		l.close()
		backendLinksRedialled.Inc()
	}
	return openLink(addr, s.opts.Hostname, pre, timeout, s.opts.BackendTLS)
}

// errLinkLost marks a backend connection lost inside a transaction.
var errLinkLost = errors.New("lmtplogin: backend connection lost")

// deliverGroup runs one transaction on addr for entries, the recipients of
// this message that addr owns, and returns each one's result in order: nil,
// the backend's own reply, or an error that is no reply (a 451 to the MTA).
// A connection that fails anywhere but in a recipient's own reply is closed,
// and every recipient it had not answered gets that error.
func (s *session) deliverGroup(addr string, entries []rcptEntry, data []byte) []error {
	res := make([]error, len(entries))
	fail := func(from int, err error) []error {
		for i := from; i < len(entries); i++ {
			if res[i] == nil {
				res[i] = err
			}
		}
		return res
	}
	timeout := entries[0].timeout
	for _, e := range entries[1:] {
		timeout = max(timeout, e.timeout)
	}

	start := time.Now()
	l, err := s.link(addr, timeout)
	if err != nil {
		return fail(0, err)
	}
	// Not SetDeadline: the client resets it on every command.
	stop := time.AfterFunc(timeout, func() { l.close() })
	defer stop.Stop()

	if err := l.c.Mail(s.from, nil); err != nil {
		l.close()
		return fail(0, fmt.Errorf("lmtplogin: MAIL FROM: %w", err))
	}
	accepted := make([]int, 0, len(entries))
	for i, e := range entries {
		opts := e.orcpt
		opts.Private = map[string]string{loginproto.RcptTokenParam: e.token}
		if err := l.c.Rcpt(e.to, &opts); err != nil {
			var smtpErr *goSmtp.SMTPError
			if !errors.As(err, &smtpErr) {
				l.close()
				for _, j := range accepted {
					res[j] = errLinkLost
				}
				return fail(i, errLinkLost)
			}
			res[i] = err
			continue
		}
		accepted = append(accepted, i)
	}
	if len(accepted) == 0 {
		s.putLink(addr, l)
		return res
	}
	observeBackendPhase(backendPhaseSetup, start)

	start = time.Now()
	wc, err := l.c.Data()
	if err != nil {
		l.close()
		for _, j := range accepted {
			res[j] = fmt.Errorf("lmtplogin: DATA command: %w", err)
		}
		return res
	}
	if _, err := wc.Write(data); err != nil {
		l.close()
		for _, j := range accepted {
			res[j] = fmt.Errorf("lmtplogin: write body: %w", err)
		}
		return res
	}
	_, closeErr := wc.CloseWithLMTPResponse()
	lmtpErr, answered := closeErr.(goSmtp.LMTPDataError)
	if closeErr != nil && !answered {
		l.close()
		for _, j := range accepted {
			res[j] = fmt.Errorf("lmtplogin: data response: %w", closeErr)
		}
		return res
	}
	observeBackendPhase(backendPhaseData, start) // the backend answered for every recipient
	for _, j := range accepted {
		rcpt := entries[j].to
		if smtpErr, found := lmtpErr[rcpt]; found {
			// Strip the backend's per-recipient "<rcpt> " prefix; this server
			// prepends its own, else it doubles up.
			res[j] = lmtpreply.StripRcptPrefix(smtpErr, rcpt)
		}
	}
	stop.Stop()
	s.putLink(addr, l)
	return res
}
