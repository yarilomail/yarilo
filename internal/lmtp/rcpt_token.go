package lmtp

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	goSmtp "github.com/emersion/go-smtp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
)

// A connection from lmtp-login proves nothing at its preamble: each recipient
// brings the token yarilo-auth issued for it, on its RCPT. The token must be
// issued to that recipient's user, it names the warden session that owns the
// recipient's locks, and it is retired once that recipient is answered, or on
// RSET or the end of the connection, whichever comes first (#2724).
//
// A token never reaches a log line or a reply.

// maxTokenRefusals is how many recipients a connection may have refused for
// their token before it is closed.
const maxTokenRefusals = 3

// unprovenIdle is how long a connection may stay open without one recipient
// admitted by its token. Atomic: a test shortens it while servers run.
var unprovenIdle atomic.Int64

func init() { unprovenIdle.Store(int64(10 * time.Second)) }

var metricRcptTokenRefused = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "lmtp_rcpt_token_refused_total",
	Help: "Recipients refused for their session token, by reason: missing, reused within the transaction, or not verified.",
}, []string{"reason"})

var metricUnprovenClosed = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "lmtp_unproven_connections_closed_total",
	Help: "Connections closed for proving nothing: too many recipients refused for their token, or idle with none admitted.",
}, []string{"reason"})

// rcptTokens is a session's per-recipient token state.
type rcptTokens struct {
	pre *loginproto.PreambleConn

	mu       sync.Mutex
	pending  map[string]string // recipient -> verified token not yet retired
	refused  int
	admitted bool
	idle     *time.Timer
}

func newRcptTokens(pre *loginproto.PreambleConn) *rcptTokens {
	t := &rcptTokens{pre: pre}
	idle := time.Duration(unprovenIdle.Load())
	t.idle = time.AfterFunc(idle, func() {
		t.mu.Lock()
		admitted := t.admitted
		t.mu.Unlock()
		if !admitted {
			metricUnprovenClosed.WithLabelValues("idle").Inc()
			slog.Info("lmtp: closing a connection with no recipient admitted", "after", idle)
			pre.Close() //nolint:errcheck
		}
	})
	return t
}

// refuse counts a recipient refused for its token and, at the limit, ends the
// connection after this reply.
func (t *rcptTokens) refuse(reason string) error {
	metricRcptTokenRefused.WithLabelValues(reason).Inc()
	t.mu.Lock()
	t.refused++
	n := t.refused
	t.mu.Unlock()
	if n >= maxTokenRefusals {
		metricUnprovenClosed.WithLabelValues("refusals").Inc()
		t.pre.EndReads()
		return &goSmtp.SMTPError{Code: 421, EnhancedCode: goSmtp.EnhancedCode{4, 7, 0}, Message: "Too many recipients refused, closing"}
	}
	return &goSmtp.SMTPError{Code: 550, EnhancedCode: goSmtp.EnhancedCode{5, 7, 1}, Message: "Recipient not authorized"}
}

// verify admits rcpt for user by token, and returns the warden session the
// token is bound to.
func (t *rcptTokens) verify(rcpt, user, token string) (string, error) {
	if token == "" {
		return "", t.refuse("missing")
	}
	t.mu.Lock()
	for _, p := range t.pending {
		if p == token {
			t.mu.Unlock()
			return "", t.refuse("reused")
		}
	}
	t.mu.Unlock()
	sessionID, err := t.pre.VerifyRecipient(token, user)
	if err != nil {
		slog.Info("lmtp: recipient token refused", "rcpt", rcpt, "user", user, "err", err)
		return "", t.refuse("invalid")
	}
	t.mu.Lock()
	if t.pending == nil {
		t.pending = map[string]string{}
	}
	if old, ok := t.pending[rcpt]; ok {
		t.retireLocked(rcpt, old)
	}
	t.pending[rcpt] = token
	t.admitted = true
	t.mu.Unlock()
	return sessionID, nil
}

// retire retires rcpt's token, if one is pending.
func (t *rcptTokens) retire(rcpt string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if tok, ok := t.pending[rcpt]; ok {
		t.retireLocked(rcpt, tok)
	}
}

// retireAll retires every pending token.
func (t *rcptTokens) retireAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for rcpt, tok := range t.pending {
		t.retireLocked(rcpt, tok)
	}
}

func (t *rcptTokens) retireLocked(rcpt, tok string) {
	delete(t.pending, rcpt)
	if err := t.pre.RetireRecipient(tok); err != nil {
		slog.Warn("lmtp: recipient token not retired", "rcpt", rcpt, "err", err)
	}
}

// close retires what is left and stops the idle timer.
func (t *rcptTokens) close() {
	t.idle.Stop()
	t.retireAll()
}
