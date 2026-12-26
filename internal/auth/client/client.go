// Package client implements the yarilo-auth TAB-delimited client protocol.
//
// A Client owns one persistent connection and multiplexes all requests over
// it: each command carries a request id, the reply echoes it back. Safe for
// concurrent use; hold one Client per process instead of dialing per login,
// which would add a full mutual-TLS handshake to every request.
package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/lineio"
	"github.com/yarilomail/yarilo/v2/pkg/sockaddr"
)

// ErrNoAuthService names the key a session process cannot start without: it
// verifies no credential itself, so there is nothing to fall back to (#1733).
var ErrNoAuthService = errors.New("auth_service_addr is required: sessions authenticate through yarilo-auth")

// Sentinel errors returned by Authenticate, Verify, and LookupUser.
var (
	ErrAuthFailed   = errors.New("auth/client: authentication failed")
	ErrTempFail     = errors.New("auth/client: temporary backend failure")
	ErrUserNotFound = errors.New("auth/client: user not found")
	// ErrConnLost is returned when the connection dropped after the request was
	// written. Not retried: the server may have processed it, and a second AUTH
	// would double-count the auth-penalty counter.
	ErrConnLost = errors.New("auth/client: connection lost mid-request")
	// ErrClosed is returned once Close has been called.
	ErrClosed = errors.New("auth/client: client closed")
	// ErrTimeout is returned when no reply arrived within the request timeout,
	// including time spent waiting for a reconnect to finish.
	ErrTimeout = errors.New("auth/client: request timed out")
)

// AuthResult carries the fields from a successful AUTH OK response.
type AuthResult struct {
	Username  string
	Nologin   bool
	AllowNets string
	Token     string
	// ResumeTicket opens the session again through Resume when its backend
	// goes away; empty when the service issues none.
	ResumeTicket string
	// DirectorTag is the per-user director backend tag, if the passdb/userdb
	// chain set one. Empty means the static director_tag config applies.
	DirectorTag string

	// MaxUserIPConnections and MaxUserConnections are the user's own
	// connection limits from the userdb, per address and across addresses; nil
	// when it set none, 0 is unlimited (#2460).
	MaxUserIPConnections *int
	MaxUserConnections   *int

	// Userdb is the service's answer in full: a session resolves storage and
	// ACL identity from it, so nothing it sent may be dropped here (#1890).
	Userdb *protocol.AuthResponse

	// Fields are the OK line's fields as sent, key and value, without the
	// session token: what an admin test shows of the answer.
	Fields [][2]string
}

// Options tunes a Client; every field is required, from the auth_client
// settings (OptionsFrom).
type Options struct {
	// RequestTimeout bounds one request end to end, including any wait for an
	// in-progress reconnect.
	RequestTimeout time.Duration
	// DialTimeout bounds a single connection attempt (TCP + TLS handshake).
	DialTimeout time.Duration
	// WriteTimeout bounds a single socket write so a blackholed peer cannot
	// block forever while holding the shared mutex. Independent of
	// RequestTimeout.
	WriteTimeout time.Duration
	// VerifyTimeout bounds VERIFY and CONSUME; reaching it redials (#2262).
	VerifyTimeout time.Duration
	// KeepAliveIdle, KeepAliveInterval and KeepAliveCount set the TCP probes
	// that tear down a silent connection.
	KeepAliveIdle     time.Duration
	KeepAliveInterval time.Duration
	KeepAliveCount    int
	// ReconnectBackoffMin and ReconnectBackoffMax pace the redial after a lost
	// connection: from the first, doubling, up to the second.
	ReconnectBackoffMin time.Duration
	ReconnectBackoffMax time.Duration
	// StartupBackoffMin and StartupBackoffMax pace DialWaiting the same way.
	StartupBackoffMin time.Duration
	StartupBackoffMax time.Duration
}

// OptionsFrom builds Options from the auth_client settings.
func OptionsFrom(c config.AuthClientConfig) Options {
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	return Options{
		RequestTimeout:      sec(c.RequestTimeout),
		DialTimeout:         sec(c.DialTimeout),
		WriteTimeout:        sec(c.WriteTimeout),
		VerifyTimeout:       sec(c.VerifyTimeout),
		KeepAliveIdle:       sec(c.KeepAliveIdle),
		KeepAliveInterval:   sec(c.KeepAliveInterval),
		KeepAliveCount:      c.KeepAliveCount,
		ReconnectBackoffMin: ms(c.ReconnectBackoffMinMs),
		ReconnectBackoffMax: ms(c.ReconnectBackoffMaxMs),
		StartupBackoffMin:   ms(c.StartupBackoffMinMs),
		StartupBackoffMax:   ms(c.StartupBackoffMaxMs),
	}
}

// check refuses Options with a field that is not positive or a backoff whose
// minimum is above its maximum.
func (o Options) check() error {
	for name, d := range map[string]time.Duration{
		"request timeout": o.RequestTimeout, "dial timeout": o.DialTimeout,
		"write timeout": o.WriteTimeout, "verify timeout": o.VerifyTimeout,
		"keepalive idle": o.KeepAliveIdle, "keepalive interval": o.KeepAliveInterval,
		"reconnect backoff min": o.ReconnectBackoffMin, "reconnect backoff max": o.ReconnectBackoffMax,
		"startup backoff min": o.StartupBackoffMin, "startup backoff max": o.StartupBackoffMax,
	} {
		if d <= 0 {
			return fmt.Errorf("auth/client: %s %v must be positive", name, d)
		}
	}
	if o.KeepAliveCount <= 0 {
		return fmt.Errorf("auth/client: keepalive count %d must be positive", o.KeepAliveCount)
	}
	if o.ReconnectBackoffMin > o.ReconnectBackoffMax || o.StartupBackoffMin > o.StartupBackoffMax {
		return errors.New("auth/client: a backoff minimum is above its maximum")
	}
	return nil
}

type connState int

const (
	stateLive connState = iota
	stateReconnecting
	stateClosed
)

// Client is a persistent, multiplexed connection to yarilo-auth.
type Client struct {
	addr   string
	tlsCfg *tls.Config
	opts   Options

	seq atomic.Uint64

	// mu guards the fields below. Held across the socket write (requests are
	// single short lines), never while waiting for a reply.
	mu      sync.Mutex
	conn    net.Conn
	state   connState
	gen     uint64        // bumped on every successful dial
	ready   chan struct{} // non-nil while reconnecting; closed on success
	pending map[string]chan string
	// mechs is what the service announced it can run; a session advertises
	// this list rather than what it could run itself (#1733).
	mechs []string

	// done is closed by Close so the redial loop wakes from its backoff and
	// exits.
	done chan struct{}
}

// Dial connects to addr (TCP or Unix socket) and performs the VERSION
// handshake. tlsCfg may be nil for plain (non-TLS) connections.
func Dial(addr string, tlsCfg *tls.Config, opts Options) (*Client, error) {
	return New(addr, tlsCfg, opts)
}

// DialWaiting is Dial with a bounded wait for the service to come up.
//
// The two contracts differ and this is the startup one. A process starting
// while auth is rolling has nobody to tell: exiting turns a few seconds of
// dependency downtime into a restart loop, so it waits (#1369). On a REQUEST
// the opposite holds -- there is a client waiting for an answer, and a fast
// refusal beats a hang -- which is why the resolver call sites deliberately do
// not use this.
//
// A wait of zero or less is a plain Dial, so an operator can turn the waiting
// off without a second code path.
func DialWaiting(ctx context.Context, addr string, tlsCfg *tls.Config, wait time.Duration, opts Options) (*Client, error) {
	c, err := Dial(addr, tlsCfg, opts)
	if err == nil || wait <= 0 {
		return c, err
	}
	deadline := time.Now().Add(wait)
	// Said once, at the start of waiting: a line per attempt would bury the
	// startup log of a pod that came up a second early.
	slog.Warn("auth: service not reachable yet, waiting", "addr", addr, "wait", wait, "err", err)
	for delay := opts.StartupBackoffMin; ; {
		if time.Now().After(deadline) {
			// Loud, and naming the bound: a process that gives up after
			// waiting must say what it waited for, or the next reader sees
			// only the same dial error as before and assumes nothing changed.
			return nil, fmt.Errorf("auth/client: %s not reachable after %s: %w", addr, wait, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, opts.StartupBackoffMax)
		c, err = Dial(addr, tlsCfg, opts)
		if err == nil {
			slog.Info("auth: service reachable, continuing startup", "addr", addr)
			return c, nil
		}
	}
}

// New is Dial with explicit Options.
func New(addr string, tlsCfg *tls.Config, opts Options) (*Client, error) {
	if err := opts.check(); err != nil {
		return nil, err
	}
	c := &Client{
		addr:    addr,
		tlsCfg:  tlsCfg,
		opts:    opts,
		pending: make(map[string]chan string),
		done:    make(chan struct{}),
	}
	conn, rd, err := c.dial()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.conn = conn
	c.state = stateLive
	c.gen++
	gen := c.gen
	c.mu.Unlock()
	go c.readLoop(rd, gen)
	return c, nil
}

// Close closes the connection and fails every in-flight request.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.state == stateClosed {
		c.mu.Unlock()
		return nil
	}
	c.state = stateClosed
	close(c.done)
	conn := c.conn
	c.conn = nil
	c.mechs = nil
	pending := c.pending
	c.pending = make(map[string]chan string)
	if c.ready != nil {
		close(c.ready)
		c.ready = nil
	}
	c.mu.Unlock()

	for _, ch := range pending {
		close(ch)
	}
	if conn != nil {
		return conn.Close()
	}
	return nil
}

// Authenticate sends an AUTH command for the given credentials and returns the
// result. remoteIP, localIP and sessionID may be empty (omitted from request).
func (c *Client) Authenticate(username, password, service, remoteIP, localIP, sessionID string) (*AuthResult, error) {
	return c.AuthenticateAs("", username, password, service, remoteIP, localIP, sessionID)
}

// AuthenticateAs is Authenticate with an impersonation target: authzid is the
// user the caller asks to act AS, authcid the identity it proves. Empty authzid
// is an ordinary login, which is what Authenticate passes.
//
// The target travels in the SASL PLAIN response, where the auth service already
// reads it. Rebuilding the response with an empty authzid -- as this client did
// -- discarded every master login before it left the pod, so the service saw a
// plain login of the master and refused it (#1305). Whether impersonation is
// granted stays the service's decision; the client only carries the request.
func (c *Client) AuthenticateAs(authzid, authcid, password, service, remoteIP, localIP, sessionID string, opts ...Option) (*AuthResult, error) {
	if wireUnsafe(authzid, authcid, service, remoteIP, localIP, sessionID) {
		return nil, ErrAuthFailed
	}
	id := c.nextID()

	var sb strings.Builder
	sb.WriteString("AUTH\t")
	sb.WriteString(id)
	sb.WriteString("\tPLAIN")
	sb.WriteString("\tuser=")
	sb.WriteString(authcid)
	sb.WriteString("\tresp=")
	// SASL PLAIN, base64: the password may hold any byte, the line may not.
	sb.WriteString(base64.StdEncoding.EncodeToString([]byte(authzid + "\x00" + authcid + "\x00" + password)))
	if service != "" {
		sb.WriteString("\tservice=")
		sb.WriteString(service)
	}
	if remoteIP != "" {
		sb.WriteString("\trip=")
		sb.WriteString(remoteIP)
	}
	if localIP != "" {
		sb.WriteString("\tlip=")
		sb.WriteString(localIP)
	}
	if sessionID != "" {
		sb.WriteString("\tsession=")
		sb.WriteString(sessionID)
	}
	writeOrigin(&sb, opts)

	line, err := c.exchange(id, sb.String())
	if err != nil {
		return nil, err
	}
	return parseAuthResponse(line)
}

// wireUnsafe reports a value that would end its field or its line on the wire.
func wireUnsafe(vals ...string) bool {
	for _, v := range vals {
		if strings.ContainsAny(v, "\t\r\n\x00") {
			return true
		}
	}
	return false
}

// LookupUser sends a USER command to yarilo-auth and returns whether the user
// exists in the userdb. Returns ErrUserNotFound when the user is unknown,
// ErrTempFail on a transient backend error.
func (c *Client) LookupUser(username string) (bool, error) {
	if wireUnsafe(username) {
		return false, ErrUserNotFound
	}
	id := c.nextID()
	line, err := c.exchange(id, fmt.Sprintf("USER\t%s\t%s", id, username))
	if err != nil {
		return false, err
	}
	fields := strings.Split(line, "\t")
	switch fields[0] {
	case "USER":
		return true, nil
	case "NOTFOUND":
		return false, ErrUserNotFound
	case "FAIL":
		return false, ErrTempFail
	default:
		return false, fmt.Errorf("auth/client: unknown USER response verb %q", fields[0])
	}
}

// Verify sends a VERIFY command and returns the username, session ID, and
// service bound to the token. username and sessionID are sent as binding
// claims - the server rejects the token if they don't match what was stored
// at issue time. Returns ErrAuthFailed when the token is unknown, expired,
// or the claims don't match.
func (c *Client) Verify(token, username, sessionID string) (string, string, string, error) {
	if wireUnsafe(token, username, sessionID) {
		return "", "", "", ErrAuthFailed
	}
	id := c.nextID()
	req := fmt.Sprintf("VERIFY\t%s\t%s\tuser=%s\tsession=%s", id, token, username, sessionID)
	line, err := c.exchangeWithin(id, req, c.opts.VerifyTimeout, true)
	if err != nil {
		return "", "", "", err
	}
	return parseVerifyResponse(line)
}

// ErrResumeRefused says yarilo-auth would not open the session again: the
// ticket does not hold, the session is gone, or the user is no longer
// admitted. Reason is the service's word for it.
type ErrResumeRefused struct{ Reason string }

func (e *ErrResumeRefused) Error() string { return "auth/client: resume refused: " + e.Reason }

// Resume asks for a new one-time session token for a session whose backend
// went away, with the ticket its login was given.
func (c *Client) Resume(username, sessionID, ticket, service, remoteIP, localIP string) (string, error) {
	if wireUnsafe(username, sessionID, ticket, service, remoteIP, localIP) {
		return "", &ErrResumeRefused{Reason: "bad request"}
	}
	id := c.nextID()
	req := fmt.Sprintf("RESUME\t%s\tuser=%s\tsession=%s\tticket=%s\tservice=%s\trip=%s\tlip=%s",
		id, username, sessionID, ticket, service, remoteIP, localIP)
	line, err := c.exchangeWithin(id, req, c.opts.VerifyTimeout, true)
	if err != nil {
		return "", err
	}
	fields := strings.Split(strings.TrimRight(line, "\n"), "\t")
	switch fields[0] {
	case "OK":
		for _, f := range fields[2:] {
			if tok, ok := strings.CutPrefix(f, "token="); ok && tok != "" {
				return tok, nil
			}
		}
		return "", errors.New("auth/client: resume answered without a token")
	case "FAIL":
		reason := ""
		for _, f := range fields[2:] {
			if r, ok := strings.CutPrefix(f, "reason="); ok {
				reason = protocol.TabUnescape(r)
			}
		}
		return "", &ErrResumeRefused{Reason: reason}
	}
	return "", fmt.Errorf("auth/client: resume: unexpected answer %q", fields[0])
}

// ErrNoUserdbRecord says yarilo-auth held the token but answered without the
// userdb record VerifyUserdb asked for: it predates the single exchange.
var ErrNoUserdbRecord = errors.New("auth/client: verify answered without the userdb record")

// UserdbError says the token held but the userdb could not answer.
type UserdbError struct{ Reason string }

func (e *UserdbError) Error() string { return "auth/client: verify: " + e.Reason }

// Verified is a token held by VerifyUserdb, with its user's userdb record.
type Verified struct {
	Username  string // the token's user, after auth_username_format
	SessionID string
	Service   string
	Userdb    *protocol.UserInfo
}

// VerifyUserdb is Verify that also returns the token's user's userdb record,
// looked up on behalf of userdbService, in the same exchange. Returns
// (nil, ErrUserNotFound) when the token holds but the userdb does not know
// the user, a *UserdbError when the userdb could not answer, ErrAuthFailed
// for a token that does not hold, and ErrNoUserdbRecord when the server
// answered OK without the record.
func (c *Client) VerifyUserdb(token, username, userdbService string) (*Verified, error) {
	if wireUnsafe(token, username, userdbService) {
		return nil, ErrAuthFailed
	}
	id := c.nextID()
	req := fmt.Sprintf("VERIFY\t%s\t%s\tuser=%s\tsession=\tuserdb=%s", id, token, username, userdbService)
	line, err := c.exchangeWithin(id, req, c.opts.VerifyTimeout, true)
	if err != nil {
		return nil, err
	}
	return parseVerifyUserdbResponse(line)
}

// parseVerifyUserdbResponse reads the reply to a VERIFY with userdb=. The four
// named fields come first, in order; the userdb record follows the marker.
func parseVerifyUserdbResponse(line string) (*Verified, error) {
	fields := strings.Split(line, "\t")
	switch fields[0] {
	case "OK":
		v := &Verified{}
		rest := fields[2:]
		marked := false
		for len(rest) > 0 && !marked {
			f := rest[0]
			rest = rest[1:]
			switch {
			case strings.HasPrefix(f, "user="):
				v.Username = f[len("user="):]
			case strings.HasPrefix(f, "session="):
				v.SessionID = f[len("session="):]
			case strings.HasPrefix(f, "service="):
				v.Service = f[len("service="):]
			case f == "userdb=yes":
				marked = true
			}
		}
		if !marked {
			return nil, ErrNoUserdbRecord
		}
		ui, err := protocol.ParseUserInfo(rest)
		if err != nil {
			return nil, fmt.Errorf("auth/client: verify userdb fields: %w", err)
		}
		ui.Username = v.Username
		v.Userdb = ui
		return v, nil
	case "NOTFOUND":
		return nil, ErrUserNotFound
	case "FAIL":
		for _, f := range fields[2:] {
			if r, ok := strings.CutPrefix(f, "reason=userdb: "); ok {
				return nil, &UserdbError{Reason: "userdb: " + r}
			}
		}
		return nil, ErrAuthFailed
	default:
		return nil, fmt.Errorf("auth/client: unknown verify verb %q", fields[0])
	}
}

// ErrTokenGone says a token to retire was no longer there: retired by another
// session, or expired (#2259).
var ErrTokenGone = errors.New("auth/client: token already retired or expired")

// Consume retires a token whose session is established, so it opens no other
// (#2259).
func (c *Client) Consume(token string) error {
	if wireUnsafe(token) {
		return ErrAuthFailed
	}
	id := c.nextID()
	line, err := c.exchangeWithin(id, fmt.Sprintf("CONSUME\t%s\t%s", id, token), c.opts.VerifyTimeout, true)
	if err != nil {
		return err
	}
	switch verb, _, _ := strings.Cut(line, "\t"); verb {
	case "OK":
		return nil
	case "FAIL":
		return ErrTokenGone
	default:
		return fmt.Errorf("auth/client: unknown consume verb %q", verb)
	}
}

// ConsumeAll retires toks in one request (#2789) and returns the positions of
// those already retired or expired. One token goes as a plain Consume. A
// yarilo-auth older than the list form retires only the first and answers OK;
// the rest expire on their own.
func (c *Client) ConsumeAll(toks []string) ([]int, error) {
	switch len(toks) {
	case 0:
		return nil, nil
	case 1:
		if err := c.Consume(toks[0]); errors.Is(err, ErrTokenGone) {
			return []int{0}, nil
		} else if err != nil {
			return nil, err
		}
		return nil, nil
	}
	if wireUnsafe(toks...) {
		return nil, ErrAuthFailed
	}
	id := c.nextID()
	line, err := c.exchangeWithin(id, "CONSUME\t"+id+"\t"+strings.Join(toks, "\t"), c.opts.VerifyTimeout, true)
	if err != nil {
		return nil, err
	}
	return parseConsumeAll(line, len(toks))
}

func parseConsumeAll(line string, n int) ([]int, error) {
	fields := strings.Split(line, "\t")
	switch fields[0] {
	case "OK":
		for _, f := range fields[2:] {
			list, ok := strings.CutPrefix(f, "gone=")
			if !ok {
				continue
			}
			var gone []int
			for _, p := range strings.Split(list, ",") {
				i, err := strconv.Atoi(p)
				if err != nil || i < 0 || i >= n {
					return nil, fmt.Errorf("auth/client: consume: bad position %q", p)
				}
				gone = append(gone, i)
			}
			return gone, nil
		}
		return nil, nil
	case "FAIL":
		return nil, fmt.Errorf("auth/client: consume refused: %s", strings.Join(fields[2:], " "))
	default:
		return nil, fmt.Errorf("auth/client: unknown consume verb %q", fields[0])
	}
}

func (c *Client) nextID() string {
	return strconv.FormatUint(c.seq.Add(1), 10)
}

// exchange registers id, writes req, and waits for the matching reply.
//
// A write failure is retried on a fresh connection: the server dispatches only
// on a complete line, so a partial write cannot have been executed. A failure
// after a successful write returns ErrConnLost instead - the server may have
// processed it, and a repeated AUTH would double-count the auth penalty.
func (c *Client) exchange(id, req string) (string, error) {
	return c.exchangeWithin(id, req, c.opts.RequestTimeout, false)
}

// exchangeWithin is exchange under its own budget; redial drops a connection
// that let the budget pass in silence, so the next request does not wait too.
func (c *Client) exchangeWithin(id, req string, budget time.Duration, redial bool) (string, error) {
	deadline := time.Now().Add(budget)
	var ch chan string
	var gen uint64

	for {
		if err := c.awaitLive(deadline); err != nil {
			return "", err
		}

		c.mu.Lock()
		if c.state == stateClosed {
			c.mu.Unlock()
			return "", ErrClosed
		}
		if c.state != stateLive {
			c.mu.Unlock()
			continue // lost the race with a reconnect; wait again
		}
		// A fresh channel per attempt: a reconnect another caller started may
		// already have closed the last one with the rest in flight.
		ch = make(chan string, 1)
		c.pending[id] = ch
		gen = c.gen
		// Bound the write so a blackholed peer cannot block forever while
		// holding c.mu; on timeout we fall through to beginReconnect.
		_ = c.conn.SetWriteDeadline(time.Now().Add(c.opts.WriteTimeout))
		_, werr := fmt.Fprintln(c.conn, req)
		c.mu.Unlock()

		if werr == nil {
			break
		}

		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		c.beginReconnect(gen)
		if time.Now().After(deadline) {
			return "", ErrTimeout
		}
	}

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case line, ok := <-ch:
		if !ok {
			return "", ErrConnLost
		}
		return line, nil
	case <-timer.C:
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		if redial {
			c.beginReconnect(gen)
		}
		return "", ErrTimeout
	}
}

// awaitLive blocks while a reconnect is in progress so callers queue instead
// of failing during a short auth outage.
func (c *Client) awaitLive(deadline time.Time) error {
	for {
		c.mu.Lock()
		switch c.state {
		case stateClosed:
			c.mu.Unlock()
			return ErrClosed
		case stateLive:
			c.mu.Unlock()
			return nil
		}
		ready := c.ready
		c.mu.Unlock()

		if ready == nil {
			// ready is non-nil for as long as state is reconnecting; nil here
			// is only a lost race with a redial that just went live. Re-loop so
			// the switch observes stateLive.
			continue
		}
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-ready:
			timer.Stop()
		case <-timer.C:
			return ErrTimeout
		}
	}
}

// beginReconnect transitions to reconnecting and redials, once per generation;
// concurrent callers wait on the single redial.
func (c *Client) beginReconnect(gen uint64) {
	c.mu.Lock()
	if c.state == stateClosed || c.gen != gen || c.state == stateReconnecting {
		c.mu.Unlock()
		return
	}
	c.state = stateReconnecting
	c.ready = make(chan struct{})
	old := c.conn
	c.conn = nil
	// The list belongs to the connection: a service that comes back may
	// announce another one.
	c.mechs = nil
	// Requests already on the wire cannot be safely replayed; fail them with
	// ErrConnLost.
	inflight := c.pending
	c.pending = make(map[string]chan string)
	c.mu.Unlock()

	if old != nil {
		_ = old.Close()
	}
	for _, ch := range inflight {
		close(ch)
	}

	go c.redial()
}

func (c *Client) redial() {
	// The redial goroutine owns recovery: loop with capped backoff until a dial
	// succeeds or Close wakes us. Giving up would leave the client stuck in
	// stateReconnecting with nothing to revive it (#932).
	backoff := c.opts.ReconnectBackoffMin
	for {
		conn, rd, derr := c.dial()
		if derr == nil {
			c.mu.Lock()
			if c.state == stateClosed {
				c.mu.Unlock()
				_ = conn.Close()
				return
			}
			ready := c.ready
			c.ready = nil
			c.conn = conn
			c.state = stateLive
			c.gen++
			gen := c.gen
			c.mu.Unlock()
			if ready != nil {
				close(ready)
			}
			go c.readLoop(rd, gen)
			return
		}

		c.mu.Lock()
		closed := c.state == stateClosed
		c.mu.Unlock()
		if closed {
			return
		}
		select {
		case <-time.After(backoff):
		case <-c.done:
			return
		}
		backoff = min(backoff*2, c.opts.ReconnectBackoffMax)
	}
}

// readLoop demultiplexes replies by request id until the connection breaks.
func (c *Client) readLoop(rd *bufio.Reader, gen uint64) {
	for {
		line, err := lineio.ReadLine(rd, lineio.MaxInternal)
		if err != nil {
			c.beginReconnect(gen)
			return
		}
		line = strings.TrimRight(line, "\r\n")
		fields := strings.Split(line, "\t")
		if len(fields) < 2 {
			// No id, cannot be routed; drop it and let the waiter time out.
			continue
		}
		id := fields[1]
		c.mu.Lock()
		ch, ok := c.pending[id]
		if ok {
			delete(c.pending, id)
		}
		c.mu.Unlock()
		if ok {
			ch <- line
		}
	}
}

func (c *Client) dial() (net.Conn, *bufio.Reader, error) {
	// net.Dialer.KeepAlive alone leaves interval/count at the OS defaults
	// (Linux 75s * 9 ≈ 11 min); explicit cadence bounds blackhole detection to
	// ~75s.
	dialer := &net.Dialer{
		Timeout: c.opts.DialTimeout,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     c.opts.KeepAliveIdle,
			Interval: c.opts.KeepAliveInterval,
			Count:    c.opts.KeepAliveCount,
		},
	}
	var raw net.Conn
	var err error
	raw, err = sockaddr.DialTLS(context.Background(), dialer, c.addr, c.tlsCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("auth/client: dial %s: %w", c.addr, err)
	}
	rd := bufio.NewReader(raw)
	mechs, err := handshake(raw, rd)
	if err != nil {
		_ = raw.Close()
		return nil, nil, err
	}
	c.mu.Lock()
	c.mechs = mechs
	c.mu.Unlock()
	return raw, rd, nil
}

// handshake exchanges VERSION lines. Runs before readLoop starts, so the
// id-less banner is never seen by the demultiplexer.
func handshake(conn net.Conn, rd *bufio.Reader) ([]string, error) {
	if _, err := fmt.Fprintf(conn, "VERSION\t1\t0\nCPID\t%d\n", os.Getpid()); err != nil {
		return nil, fmt.Errorf("auth/client: handshake write: %w", err)
	}
	gotVersion := false
	var mechs []string
	for {
		line, err := lineio.ReadLine(rd, lineio.MaxInternal)
		if err != nil {
			return nil, fmt.Errorf("auth/client: handshake read: %w", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "VERSION\t") {
			gotVersion = true
			continue
		}
		if line == "DONE" {
			break
		}
		if strings.HasPrefix(line, "MECH\t") {
			if f := strings.Split(line, "\t"); len(f) > 1 {
				mechs = append(mechs, f[1])
			}
			continue
		}
		// SPID, CUID, COOKIE - skip
	}
	if !gotVersion {
		return nil, fmt.Errorf("auth/client: handshake: no VERSION received")
	}
	return mechs, nil
}

// Response is the service's answer as a session consumes it. Built here so the
// three protocols cannot each keep their own half-filled copy (#1890).
func (r *AuthResult) Response() *protocol.AuthResponse {
	if r == nil {
		return nil
	}
	if r.Userdb == nil {
		return &protocol.AuthResponse{Result: protocol.AuthOK, Username: r.Username}
	}
	out := *r.Userdb
	out.Result = protocol.AuthOK
	out.Username = r.Username
	return &out
}

func parseAuthResponse(line string) (*AuthResult, error) {
	fields := strings.Split(line, "\t")
	switch fields[0] {
	case "OK":
		res := &AuthResult{Userdb: &protocol.AuthResponse{Result: protocol.AuthOK}}
		for _, f := range fields[2:] {
			if k, v, _ := strings.Cut(f, "="); k != "token" && k != "resp" && k != "resume" {
				res.Fields = append(res.Fields, [2]string{k, protocol.TabUnescape(v)})
			}
			switch {
			case f == "nologin":
				res.Nologin = true
			case strings.HasPrefix(f, "nologin="):
				// The service sends a passdb's field as key=value (#2229).
				res.Nologin = protocol.IsTruthy(f[len("nologin="):])
			case strings.HasPrefix(f, "user="):
				res.Username = f[len("user="):]
			case strings.HasPrefix(f, "allow_nets="):
				res.AllowNets = f[len("allow_nets="):]
			case strings.HasPrefix(f, "token="):
				res.Token = f[len("token="):]
			case strings.HasPrefix(f, "resume="):
				res.ResumeTicket = f[len("resume="):]
			case strings.HasPrefix(f, "master_user="), strings.HasPrefix(f, "login_user="):
				// Who logged in through a master user, and as whom: the audit
				// line names them, and under user_key: password such a login
				// brings the master's password, which must not open the user's
				// key (protocol.Impersonated reads the two together).
				if res.Userdb.Fields == nil {
					res.Userdb.Fields = protocol.NewFields()
				}
				k, v, _ := strings.Cut(f, "=")
				res.Userdb.Fields.Set(k, v)
			default:
				// A dropped field sends the session to the global mail
				// location, not to this user's own (#1890).
				protocol.ApplyAuthOKToken(res.Userdb, f)
			}
		}
		res.Userdb.Username = res.Username
		res.DirectorTag = res.Userdb.DirectorTag
		res.MaxUserIPConnections = userLimit("mail_max_userip_connections", res.Userdb.MailMaxUserIPConnections)
		res.MaxUserConnections = userLimit("mail_max_user_connections", res.Userdb.MailMaxUserConnections)
		return res, nil
	case "FAIL":
		reason := ""
		for _, f := range fields[2:] {
			if f == "code=temp_fail" {
				return nil, ErrTempFail
			}
			if strings.HasPrefix(f, "reason=") {
				reason = protocol.TabUnescape(f[len("reason="):])
			}
		}
		if reason != "" {
			return nil, &RefusedError{Reason: reason}
		}
		return nil, ErrAuthFailed
	default:
		return nil, fmt.Errorf("auth/client: unknown response verb %q", fields[0])
	}
}

func parseVerifyResponse(line string) (string, string, string, error) {
	fields := strings.Split(line, "\t")
	switch fields[0] {
	case "OK":
		var username, sessionID, service string
		for _, f := range fields[2:] {
			switch {
			case strings.HasPrefix(f, "user="):
				username = f[len("user="):]
			case strings.HasPrefix(f, "session="):
				sessionID = f[len("session="):]
			case strings.HasPrefix(f, "service="):
				service = f[len("service="):]
			}
		}
		return username, sessionID, service, nil
	case "FAIL":
		return "", "", "", ErrAuthFailed
	default:
		return "", "", "", fmt.Errorf("auth/client: unknown verify verb %q", fields[0])
	}
}

// userLimit reads a userdb connection limit; a value that is not a
// non-negative number is left out, with a line saying so.
func userLimit(key, raw string) *int {
	if raw == "" {
		return nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		slog.Warn("auth/client: a userdb connection limit is not a non-negative number; it is not applied", "field", key, "value", raw)
		return nil
	}
	return &n
}
