package lmtp

import (
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	goSmtp "github.com/emersion/go-smtp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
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

var metricRcptTokenRetire = promauto.NewHistogram(prometheus.HistogramOpts{
	Name:    "lmtp_rcpt_token_retire_seconds",
	Help:    "Duration of retiring a transaction's recipient tokens with yarilo-auth at its end, all of them at once.",
	Buckets: rcptPhaseBuckets,
})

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

// verify admits rcpt for user by token, and returns what yarilo-auth answered
// in the same exchange: the warden session the token is bound to and the
// user's userdb record. A token that does not hold is refused here; once it
// held, the recipient is admitted and its token pending, so a recipient the
// userdb then refuses has its token retired with the rest of its failure.
func (t *rcptTokens) verify(rcpt, user, token string) (*authclient.Verified, error) {
	if token == "" {
		return nil, t.refuse("missing")
	}
	t.mu.Lock()
	for _, p := range t.pending {
		if p == token {
			t.mu.Unlock()
			return nil, t.refuse("reused")
		}
	}
	t.mu.Unlock()
	v, err := t.pre.VerifyRecipient(token, user)
	switch held, refused := tokenHeld(err); {
	case refused:
		slog.Info("lmtp: recipient token refused", "rcpt", rcpt, "user", user, "err", err)
		return nil, t.refuse("invalid")
	case !held:
		// yarilo-auth not reached or not answering: the token is untested.
		return nil, err
	}
	t.mu.Lock()
	if t.pending == nil {
		t.pending = map[string]string{}
	}
	old, replaced := t.pending[rcpt]
	t.pending[rcpt] = token
	t.admitted = true
	t.mu.Unlock()
	if replaced {
		t.send(map[string]string{rcpt: old})
	}
	return v, err
}

// tokenHeld sorts a VerifyRecipient result: held when the token held,
// whatever the userdb then said; refused when the token did not hold. Neither
// is a yarilo-auth that could not be asked or did not answer.
func tokenHeld(err error) (held, refused bool) {
	var ue *authclient.UserdbError
	switch {
	case err == nil, errors.Is(err, authclient.ErrUserNotFound), errors.As(err, &ue),
		errors.Is(err, authclient.ErrNoUserdbRecord):
		return true, false
	case errors.Is(err, authclient.ErrAuthFailed), errors.Is(err, loginproto.ErrRecipientService):
		return false, true
	}
	return false, false
}

// retire retires rcpt's token, if one is pending.
func (t *rcptTokens) retire(rcpt string) {
	t.mu.Lock()
	tok, ok := t.pending[rcpt]
	delete(t.pending, rcpt)
	t.mu.Unlock()
	if ok {
		t.send(map[string]string{rcpt: tok})
	}
}

// retireAll retires every pending token, all at once, and returns when
// yarilo-auth has answered each.
func (t *rcptTokens) retireAll() {
	t.mu.Lock()
	out := t.pending
	t.pending = nil
	t.mu.Unlock()
	if len(out) == 0 {
		return
	}
	start := time.Now()
	t.send(out)
	metricRcptTokenRetire.Observe(time.Since(start).Seconds())
}

// send retires toks with yarilo-auth, outside t.mu: a session's lock is never
// held across a round trip. One token goes as a plain CONSUME; more go in one
// request, one exchange with the token store (#2789).
func (t *rcptTokens) send(toks map[string]string) {
	rcpts := make([]string, 0, len(toks))
	list := make([]string, 0, len(toks))
	for rcpt, tok := range toks {
		rcpts = append(rcpts, rcpt)
		list = append(list, tok)
	}
	if len(list) == 1 {
		if err := t.pre.RetireRecipient(list[0]); err != nil {
			slog.Warn("lmtp: recipient token not retired", "rcpt", rcpts[0], "err", err)
		}
		return
	}
	// In requests of at most consumeChunk tokens: one line must stay under
	// the internal line limit whatever the transaction's size (#2796).
	for start := 0; start < len(list); start += consumeChunk {
		end := min(start+consumeChunk, len(list))
		gone, err := t.pre.RetireRecipients(list[start:end])
		if err != nil {
			slog.Warn("lmtp: recipient tokens not retired", "recipients", end-start, "err", err)
			continue
		}
		for _, i := range gone {
			slog.Warn("lmtp: recipient token not retired", "rcpt", rcpts[start+i], "err", "already retired or expired")
		}
	}
}

// consumeChunk is the most tokens one CONSUME carries: 1000 tokens are ~65 KB,
// far under lineio.MaxInternal (1 MiB). A var so a test can make it small.
var consumeChunk = 1000

// close retires what is left and stops the idle timer.
func (t *rcptTokens) close() {
	t.idle.Stop()
	t.retireAll()
}

var (
	errNoSuchUser     = &goSmtp.SMTPError{Code: 550, EnhancedCode: goSmtp.EnhancedCode{5, 1, 1}, Message: "No such user here"}
	errUserLookupTemp = &goSmtp.SMTPError{Code: 451, EnhancedCode: goSmtp.EnhancedCode{4, 3, 0}, Message: "Temporary user lookup error"}
)

// rcptByToken admits a recipient by its token and resolves its storage config
// from the userdb record yarilo-auth returned in the same exchange. admitted
// says the token held, so the caller retires it if the recipient fails.
//
// The mailbox and its locks are named by the user yarilo-auth returned, the
// one its userdb was asked for; the address's own spelling only had the
// token checked against it.
func (s *session) rcptByToken(to, user, token string, resolver *mailbox.Resolver) (ui *mailbox.UserInfo, sessionID string, admitted bool, err error) {
	v, verr := s.tokens.verify(to, user, token)
	held, _ := tokenHeld(verr)
	var serr *goSmtp.SMTPError
	switch {
	case errors.As(verr, &serr):
		// Refused for its token; counted and logged by verify.
		return nil, "", false, verr
	case !held:
		slog.Error("lmtp: recipient token not checked: yarilo-auth did not answer", "rcpt", to, "err", verr)
		return nil, "", false, errUserLookupTemp
	case errors.Is(verr, authclient.ErrUserNotFound):
		return nil, "", true, errNoSuchUser
	case errors.Is(verr, authclient.ErrNoUserdbRecord):
		slog.Error("lmtp: yarilo-auth answered the recipient's token without its userdb record; it predates single-exchange delivery",
			"rcpt", to, "user", user)
		return nil, "", true, errUserLookupTemp
	case verr != nil:
		slog.Error("lmtp: userdb lookup failed", "user", user, "err", verr)
		return nil, "", true, errUserLookupTemp
	}
	if s.opts.ResolveUserdb != nil {
		ui = s.opts.ResolveUserdb(v.Username, v.Userdb)
	} else if mbi, rerr := resolver.UserInfo(v.Username, v.Userdb.Home); rerr == nil {
		ui = mbi
	}
	if ui == nil {
		return nil, "", true, errNoSuchUser
	}
	return ui, v.SessionID, true, nil
}
