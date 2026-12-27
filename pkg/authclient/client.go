package authclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/lineio"
	"github.com/yarilomail/yarilo/v2/pkg/sockaddr"
)

// Settings sets how a Client connects and how a Pool keeps its connections,
// from the auth_client settings (SettingsFrom).
type Settings struct {
	// DialTimeout caps one TCP/TLS handshake.
	DialTimeout time.Duration
	// StartupBackoffMin and StartupBackoffMax pace DialWaiting: from the
	// first, doubling, up to the second.
	StartupBackoffMin time.Duration
	StartupBackoffMax time.Duration
	// ProbeAfter: a pooled connection idle this long is probed before it is
	// handed out.
	ProbeAfter time.Duration
	// CloseWait is how long Pool.Close waits for each slot still in use.
	CloseWait time.Duration
	// MasterLookup bounds a backend's userdb lookup of a session it takes.
	MasterLookup time.Duration
}

// SettingsFrom builds Settings from the auth_client settings.
func SettingsFrom(c config.AuthClientConfig) Settings {
	return Settings{
		DialTimeout:       time.Duration(c.DialTimeout) * time.Second,
		StartupBackoffMin: time.Duration(c.StartupBackoffMinMs) * time.Millisecond,
		StartupBackoffMax: time.Duration(c.StartupBackoffMaxMs) * time.Millisecond,
		ProbeAfter:        time.Duration(c.PoolProbeAfterSecs) * time.Second,
		CloseWait:         time.Duration(c.PoolCloseWaitMs) * time.Millisecond,
		MasterLookup:      time.Duration(c.MasterLookupTimeout) * time.Second,
	}
}

// PassdbField is one field of a passdb answer. Hidden is a field that carries
// a secret: the server names it and sends no value.
type PassdbField struct {
	Key, Value string
	Hidden     bool
}

// PassdbAnswer is the passdb's answer for a user, read without a credential.
// Password is the stored password's scheme, `{SHA512-CRYPT}`, never the hash.
type PassdbAnswer struct {
	User     string
	Password string
	Fields   []PassdbField
}

// ErrOlderService is the answer of an auth service from before a verb this
// client sends: PASS answered "not implemented", CACHE-STATUS unknown. It
// passes once the auth pods run the release backend-api does.
var ErrOlderService = errors.New("authclient: the auth service runs an older release that does not answer this request")

// ErrPassdbLookupUnsupported is the answer when no passdb in the chain can look
// a user up without a credential: a token passdb only verifies.
var ErrPassdbLookupUnsupported = errors.New("authclient: passdb lookup not supported by this passdb")

// ErrClosed signals that a Client was Closed or its connection terminated.
// Subsequent calls return it so callers can re-Dial rather than hang.
var ErrClosed = errors.New("authclient: client closed")

// ErrUnavailable marks a failure to REACH yarilo-auth, as opposed to an answer
// from it. The distinction is the whole point: a protocol above can say "try
// again in a moment" for a service being redeployed, where a client told
// "this server is broken" stops retrying a request that would work seconds
// later.
//
// The same seam as locks.ErrUnavailable (#1339), for the other dependency: the
// jmap and fts user resolvers reach auth on the request path, and without a
// marker their transport failures arrived at the classifiers as ordinary
// errors and became serverFail / a bare NO (#1402).
//
// Carried only by transport failures. An answer from the service -- NOTFOUND,
// FAIL, a malformed or unexpected response -- is not unavailability, however
// unwelcome it is.
var ErrUnavailable = errors.New("authclient: service unavailable")

// Client speaks the yarilo-auth master protocol over a single TCP (optionally
// mTLS-wrapped) connection. Methods are safe for concurrent use: a mutex
// enforces one in-flight request at a time on the underlying conn.
//
// When the connection breaks (e.g. yarilo-auth restart) the next call redials
// and retries once. [Client.Close] disables reconnect permanently.
//
// Construct with [Dial] / [DialContext]. Always [Client.Close] on shutdown so
// the FIN reaches the server promptly.
type Client struct {
	conn   net.Conn
	rd     *bufio.Reader
	mu     sync.Mutex
	nextID atomic.Uint64
	closed atomic.Bool

	addr        string
	tlsCfg      *tls.Config
	dialTimeout time.Duration
}

// Dial opens a connection to the yarilo-auth master listener at addr and
// consumes the handshake. A non-nil tlsCfg wraps the connection in (m)TLS.
// Only major version 1 is accepted; other versions return a typed error.
func Dial(addr string, tlsCfg *tls.Config, s Settings) (*Client, error) {
	return DialContext(context.Background(), addr, tlsCfg, s)
}

// DialWaiting is Dial with a bounded wait for the service to come up.
//
// The two contracts differ and this is the startup one. A process starting
// while auth is rolling has nobody to tell: exiting turns a few seconds of
// dependency downtime into a restart loop (#1369). On a REQUEST the opposite
// holds -- a client is waiting for an answer, and a fast refusal beats a hang
// -- which is why the per-request dials deliberately do not use this.
//
// A wait of zero or less is a plain Dial, so the waiting can be turned off
// without a second code path.
func DialWaiting(ctx context.Context, addr string, tlsCfg *tls.Config, wait time.Duration, s Settings) (*Client, error) {
	c, err := DialContext(ctx, addr, tlsCfg, s)
	if err == nil || wait <= 0 {
		return c, err
	}
	deadline := time.Now().Add(wait)
	// Said once, at the start of waiting: a line per attempt would bury the
	// startup log of a pod that came up a second early.
	slog.Warn("authclient: service not reachable yet, waiting", "addr", addr, "wait", wait, "err", err)
	for delay := s.StartupBackoffMin; ; {
		if time.Now().After(deadline) {
			// Loud, and naming the bound: a process that gives up after
			// waiting must say what it waited for, or the reader sees the same
			// dial error as before and assumes nothing was tried.
			return nil, fmt.Errorf("authclient: %s not reachable after %s: %w", addr, wait, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, s.StartupBackoffMax)
		c, err = DialContext(ctx, addr, tlsCfg, s)
		if err == nil {
			slog.Info("authclient: service reachable, continuing startup", "addr", addr)
			return c, nil
		}
	}
}

// DialContext is Dial with a context that bounds the TCP + TLS handshake.
// After the handshake the context no longer affects the returned Client.
func DialContext(ctx context.Context, addr string, tlsCfg *tls.Config, s Settings) (*Client, error) {
	if s.DialTimeout <= 0 {
		return nil, fmt.Errorf("authclient: dial timeout %v must be positive", s.DialTimeout)
	}
	d := net.Dialer{Timeout: s.DialTimeout}
	network, address := sockaddr.Network(addr)
	conn, err := d.DialContext(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("authclient: dial %s: %w: %w", addr, ErrUnavailable, err)
	}
	if tlsCfg := sockaddr.ForAddr(addr, tlsCfg); tlsCfg != nil {
		tc := tls.Client(conn, tlsCfg)
		if dl, ok := ctx.Deadline(); ok {
			_ = tc.SetDeadline(dl)
		}
		if err := tc.HandshakeContext(ctx); err != nil {
			tc.Close()
			return nil, fmt.Errorf("authclient: tls handshake %s: %w: %w", addr, ErrUnavailable, err)
		}
		_ = tc.SetDeadline(time.Time{})
		conn = tc
	}
	c := &Client{conn: conn, rd: bufio.NewReader(conn), addr: addr, tlsCfg: tlsCfg, dialTimeout: s.DialTimeout}
	if err := c.consumeHandshake(); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// consumeHandshake drains the server handshake (VERSION, SPID, CUID, COOKIE,
// DONE) and validates the version line. Later reads see only command responses.
func (c *Client) consumeHandshake() error {
	verSeen := false
	for {
		line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
		if err != nil {
			// The read failed, so the service was not reached. The version
			// checks below are the opposite case -- it answered, and answered
			// something we refuse -- and stay unmarked.
			return fmt.Errorf("authclient: read handshake: %w: %w", ErrUnavailable, err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "DONE" {
			break
		}
		parts := strings.Split(line, "\t")
		switch parts[0] {
		case "VERSION":
			if len(parts) != 4 {
				return fmt.Errorf("authclient: malformed VERSION %q", line)
			}
			if parts[1] != "yarilo-auth-master" {
				return fmt.Errorf("authclient: unexpected protocol %q (want yarilo-auth-master)", parts[1])
			}
			if parts[2] != "1" {
				return fmt.Errorf("authclient: unsupported major version %q (want 1)", parts[2])
			}
			verSeen = true
		case "SPID", "CUID", "COOKIE":
			// informational only; the cookie does not authenticate
			// subsequent commands on this client.
		}
	}
	if !verSeen {
		return errors.New("authclient: handshake missing VERSION line")
	}
	return nil
}

// Close releases the underlying connection. Idempotent. After Close every
// other method returns [ErrClosed].
func (c *Client) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	return c.conn.Close()
}

// Userdb runs a USER lookup for username. Returns:
//
//   - (ui, nil)  - backend hit; ui populated from the wire fields
//   - (nil, nil) - backend miss (master responded NOTFOUND)
//   - (nil, err) - wire / parse / backend error
//
// Mirrors the [protocol.Userdb] "not found is nil/nil" contract.
func (c *Client) Userdb(ctx context.Context, username string) (*protocol.UserInfo, error) {
	return c.UserdbFor(ctx, username, "")
}

// UserdbFor is Userdb on behalf of a protocol: a login or a delivery names
// itself, so a userdb rule on %s can refuse it (#2227). Empty sends none.
func (c *Client) UserdbFor(ctx context.Context, username, service string) (*protocol.UserInfo, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	id := c.allocID()
	if strings.ContainsAny(username+service, "\t\r\n\x00") {
		return nil, fmt.Errorf("authclient: username %q cannot cross the wire", username)
	}
	req := fmt.Sprintf("USER\t%s\t%s", id, username)
	if service != "" {
		req += "\tservice=" + service
	}
	line, err := c.exchange(ctx, req+"\n")
	if err != nil {
		return nil, err
	}
	return c.parseUserResponse(line, id, username)
}

// Ping asks the master for a sign of life on this connection.
//
// ANY single-line reply counts, including a FAIL: a server too old to know
// NOOP answers "unknown command", and a server that answers at all is exactly
// what the probe is asking about. That makes the probe safe against a mixed
// rollout with no ordering requirement -- the reply's content is not the
// signal, its arrival is.
func (c *Client) Ping(ctx context.Context) error {
	if c.closed.Load() {
		return ErrClosed
	}
	_, err := c.exchange(ctx, fmt.Sprintf("NOOP\t%s\n", c.allocID()))
	return err
}

// PassdbLookup runs a PASS lookup: what the passdb chain holds for the user,
// as a login from service, remoteIP and localIP would get it, without verifying
// a credential. A nil answer is a user no passdb knows.
func (c *Client) PassdbLookup(ctx context.Context, username, service, remoteIP, localIP string) (*PassdbAnswer, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	id := c.allocID()
	cmd := "PASS\t" + id + "\t" + username
	for k, v := range map[string]string{"service": service, "rip": remoteIP, "lip": localIP} {
		if v != "" {
			cmd += "\t" + k + "=" + v
		}
	}
	line, err := c.exchange(ctx, cmd+"\n")
	if err != nil {
		return nil, err
	}
	parts := strings.Split(line, "\t")
	if len(parts) < 2 || parts[1] != id {
		return nil, fmt.Errorf("authclient: PASS response for unexpected id: %q", line)
	}
	switch parts[0] {
	case "PASS":
		if len(parts) < 3 {
			return nil, fmt.Errorf("authclient: malformed PASS response: %q", line)
		}
		a := &PassdbAnswer{User: protocol.UnescapeValue(parts[2])}
		for _, tok := range parts[3:] {
			k, v, _ := strings.Cut(tok, "=")
			k = protocol.UnescapeValue(k)
			if k == "password" {
				a.Password = protocol.UnescapeValue(v)
				continue
			}
			a.Fields = append(a.Fields, PassdbField{Key: k, Value: protocol.UnescapeValue(v), Hidden: v == ""})
		}
		return a, nil
	case "NOTFOUND":
		return nil, nil
	case "FAIL":
		reason := failReason(parts)
		if strings.Contains(reason, "not supported by this passdb") {
			return nil, ErrPassdbLookupUnsupported
		}
		if strings.HasPrefix(reason, "PASS not implemented") {
			return nil, fmt.Errorf("%w: PASS", ErrOlderService)
		}
		return nil, fmt.Errorf("authclient: PASS %s: %s", username, reason)
	default:
		return nil, fmt.Errorf("authclient: unexpected PASS frame: %q", line)
	}
}

// CacheStatus is the auth cache's counters and fill, as CACHE-STATUS gives them.
type CacheStatus struct {
	// Pod is the auth pod that answered: the counters are its own.
	Pod string
	// EntriesShared is a redis cache, whose entries no pod counts: the entry
	// and size fields are empty.
	EntriesShared bool

	Hits, Misses           uint64
	PosEntries, NegEntries int64
	PosSize, NegSize       int64
	UsedSize, MaxSize      int64
}

// CacheStatus reads the auth cache's counters; reset zeroes the hit and miss
// counters after reading them and leaves the entries.
func (c *Client) CacheStatus(ctx context.Context, reset bool) (*CacheStatus, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	id := c.allocID()
	cmd := "CACHE-STATUS\t" + id
	if reset {
		cmd += "\treset"
	}
	resp, err := c.exchange(ctx, cmd+"\n")
	if err != nil {
		return nil, err
	}
	parts := strings.Split(resp, "\t")
	if len(parts) < 2 || parts[1] != id {
		return nil, fmt.Errorf("authclient: CACHE-STATUS response for unexpected id: %q", resp)
	}
	switch parts[0] {
	case "OK":
		st := &CacheStatus{}
		dst := map[string]any{
			"hits": &st.Hits, "misses": &st.Misses,
			"pos_entries": &st.PosEntries, "neg_entries": &st.NegEntries,
			"pos_size": &st.PosSize, "neg_size": &st.NegSize,
			"used_size": &st.UsedSize, "max_size": &st.MaxSize,
		}
		for _, tok := range parts[2:] {
			k, v, _ := strings.Cut(tok, "=")
			switch k {
			case "pod":
				st.Pod = protocol.UnescapeValue(v)
				continue
			case "entries_shared":
				st.EntriesShared = protocol.IsTruthy(v)
				continue
			}
			switch p := dst[k].(type) {
			case *uint64:
				n, perr := strconv.ParseUint(v, 10, 64)
				if perr != nil {
					return nil, fmt.Errorf("authclient: CACHE-STATUS %s: %w", k, perr)
				}
				*p = n
			case *int64:
				n, perr := strconv.ParseInt(v, 10, 64)
				if perr != nil {
					return nil, fmt.Errorf("authclient: CACHE-STATUS %s: %w", k, perr)
				}
				*p = n
			}
		}
		return st, nil
	case "FAIL":
		reason := failReason(parts)
		if strings.HasPrefix(reason, "unknown command") {
			return nil, fmt.Errorf("%w: CACHE-STATUS", ErrOlderService)
		}
		return nil, fmt.Errorf("authclient: CACHE-STATUS: %s", reason)
	default:
		return nil, fmt.Errorf("authclient: unexpected CACHE-STATUS frame: %q", resp)
	}
}

// IterateUsers runs a LIST and collects streamed usernames until the DONE
// marker. Backends without enumeration reply FAIL, surfaced as an error.
func (c *Client) IterateUsers(ctx context.Context) ([]string, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out, err := c.iterateUsersLocked(ctx)
	if err != nil && !c.closed.Load() && isConnectionError(err) {
		if rerr := c.redial(); rerr == nil {
			out, err = c.iterateUsersLocked(ctx)
		}
	}
	return out, err
}

func (c *Client) iterateUsersLocked(ctx context.Context) ([]string, error) {
	id := c.allocID()
	if err := c.applyDeadline(ctx); err != nil {
		return nil, err
	}
	defer c.clearDeadline()
	if _, err := c.conn.Write([]byte(fmt.Sprintf("LIST\t%s\n", id))); err != nil {
		return nil, fmt.Errorf("authclient: write LIST: %w: %w", ErrUnavailable, err)
	}
	var out []string
	for {
		line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
		if err != nil {
			return nil, fmt.Errorf("authclient: read LIST: %w: %w", ErrUnavailable, err)
		}
		line = strings.TrimRight(line, "\r\n")
		parts := strings.Split(line, "\t")
		if len(parts) < 2 || parts[1] != id {
			return nil, fmt.Errorf("authclient: LIST response for unexpected id: %q", line)
		}
		switch parts[0] {
		case "LIST":
			if len(parts) < 3 {
				return nil, fmt.Errorf("authclient: malformed LIST entry: %q", line)
			}
			out = append(out, parts[2])
		case "DONE":
			return out, nil
		case "FAIL":
			return nil, fmt.Errorf("authclient: LIST: %s", failReason(parts))
		default:
			return nil, fmt.Errorf("authclient: unexpected LIST frame: %q", line)
		}
	}
}

// CacheFlush invokes the CACHE-FLUSH verb. An empty masks slice flushes
// everything; otherwise each mask is sent as a tab-separated argument and
// entries whose username matches any mask are evicted (glob: `*`, `?`).
// Returns the evicted-entry count reported by the server.
func (c *Client) CacheFlush(ctx context.Context, masks []string) (uint32, error) {
	if c.closed.Load() {
		return 0, ErrClosed
	}
	id := c.allocID()
	cmd := "CACHE-FLUSH\t" + id
	for _, m := range masks {
		cmd += "\t" + m
	}
	cmd += "\n"
	resp, err := c.exchange(ctx, cmd)
	if err != nil {
		return 0, err
	}
	parts := strings.Split(resp, "\t")
	if len(parts) < 2 || parts[1] != id {
		return 0, fmt.Errorf("authclient: CACHE-FLUSH response for unexpected id: %q", resp)
	}
	switch parts[0] {
	case "OK":
		if len(parts) < 3 {
			return 0, fmt.Errorf("authclient: CACHE-FLUSH OK without count: %q", resp)
		}
		n, perr := strconv.ParseUint(parts[2], 10, 32)
		if perr != nil {
			return 0, fmt.Errorf("authclient: CACHE-FLUSH count parse: %w", perr)
		}
		return uint32(n), nil
	case "FAIL":
		return 0, fmt.Errorf("authclient: CACHE-FLUSH: %s", failReason(parts))
	default:
		return 0, fmt.Errorf("authclient: unexpected CACHE-FLUSH frame: %q", resp)
	}
}

// IssueSession sends a SESSION command and returns a one-time token bound to
// username. The token is scoped to the "lmtp" service and must be consumed by
// a VERIFY on the client listener within its TTL.
//
// sid is the warden session ID for this delivery; ip is the originating MTA
// address. Both are audit-logged only and do not affect token validity.
func (c *Client) IssueSession(ctx context.Context, username, sid, ip string) (string, error) {
	if c.closed.Load() {
		return "", ErrClosed
	}
	id := c.allocID()
	cmd := fmt.Sprintf("SESSION\t%s\tuser=%s\tsid=%s\tip=%s\n", id, username, sid, ip)
	resp, err := c.exchange(ctx, cmd)
	if err != nil {
		return "", err
	}
	parts := strings.Split(resp, "\t")
	if len(parts) < 2 || parts[1] != id {
		return "", fmt.Errorf("authclient: SESSION response for unexpected id: %q", resp)
	}
	switch parts[0] {
	case "OK":
		for _, p := range parts[2:] {
			if strings.HasPrefix(p, "token=") {
				return strings.TrimPrefix(p, "token="), nil
			}
		}
		return "", fmt.Errorf("authclient: SESSION OK missing token field: %q", resp)
	case "FAIL":
		return "", fmt.Errorf("authclient: SESSION %s: %s", username, failReason(parts))
	default:
		return "", fmt.Errorf("authclient: unexpected SESSION frame: %q", resp)
	}
}

// exchange writes a single-line request under c.mu and reads the matching
// single-line response, redialing once on a connection error. LIST has its
// own multi-line loop.
func (c *Client) exchange(ctx context.Context, line string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	resp, err := c.exchangeLocked(ctx, line)
	if err != nil && !c.closed.Load() && isConnectionError(err) {
		if rerr := c.redial(); rerr == nil {
			resp, err = c.exchangeLocked(ctx, line)
		}
	}
	return resp, err
}

// exchangeLocked performs one write+read pair; c.mu must be held.
func (c *Client) exchangeLocked(ctx context.Context, line string) (string, error) {
	if err := c.applyDeadline(ctx); err != nil {
		return "", err
	}
	defer c.clearDeadline()
	if _, err := c.conn.Write([]byte(line)); err != nil {
		return "", fmt.Errorf("authclient: write: %w: %w", ErrUnavailable, err)
	}
	resp, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return "", fmt.Errorf("authclient: read: %w: %w", ErrUnavailable, err)
	}
	return strings.TrimRight(resp, "\r\n"), nil
}

// redial closes the dead connection and opens a fresh one, replacing c.conn
// and c.rd on success. Must be called with c.mu held.
func (c *Client) redial() error {
	_ = c.conn.Close()
	d := net.Dialer{Timeout: c.dialTimeout}
	conn, err := d.DialContext(context.Background(), "tcp", c.addr)
	if err != nil {
		return fmt.Errorf("authclient: redial %s: %w: %w", c.addr, ErrUnavailable, err)
	}
	if c.tlsCfg != nil {
		tc := tls.Client(conn, c.tlsCfg)
		if err := tc.HandshakeContext(context.Background()); err != nil {
			tc.Close()
			return fmt.Errorf("authclient: redial tls %s: %w: %w", c.addr, ErrUnavailable, err)
		}
		conn = tc
	}
	c.conn = conn
	c.rd = bufio.NewReader(conn)
	if err := c.consumeHandshake(); err != nil {
		conn.Close()
		return err
	}
	return nil
}

// isConnectionError reports whether err is a broken connection that warrants
// a reconnect.
//
// "Timeout" is two different events on one socket, and treating them alike
// wedged a client forever (#1410). Our own deadline elapsing says nothing
// about the connection -- the next request may well use it -- so redialing
// there would reconnect on every slow answer. The kernel giving up on
// retransmission says the peer is gone; it also arrives as a timeout, and
// excluding it left backend-api writing into a socket that no longer existed,
// failing every userdb lookup with the same local port until the process was
// restarted.
func isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	// The caller walked away, or our request budget elapsed: neither is a dead
	// socket. A deadline needs no case of its own -- it reaches the net.OpError
	// test below and fails it on Timeout().
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// The kernel exhausted its retransmissions. The connection is gone whatever
	// the socket still says.
	if errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return !opErr.Timeout()
	}
	return false
}

// parseUserResponse handles USER hit / NOTFOUND / FAIL responses keyed by id.
// The caller-supplied username fills UserInfo.Username when the wire token is
// empty, so the caller's value wins.
func (c *Client) parseUserResponse(line, id, username string) (*protocol.UserInfo, error) {
	parts := strings.Split(line, "\t")
	if len(parts) < 2 || parts[1] != id {
		return nil, fmt.Errorf("authclient: response for unexpected id: %q", line)
	}
	switch parts[0] {
	case "USER":
		if len(parts) < 3 {
			return nil, fmt.Errorf("authclient: malformed USER response: %q", line)
		}
		info, err := protocol.ParseUserInfo(parts[3:])
		if err != nil {
			return nil, fmt.Errorf("authclient: USER fields: %w", err)
		}
		info.Username = parts[2]
		if info.Username == "" {
			info.Username = username
		}
		return info, nil
	case "NOTFOUND":
		return nil, nil
	case "FAIL":
		return nil, fmt.Errorf("authclient: USER %s: %s", username, failReason(parts))
	default:
		return nil, fmt.Errorf("authclient: unexpected USER frame: %q", line)
	}
}

// failReason returns the `reason=` token after the FAIL header, falling back
// to the joined tokens when none is present.
func failReason(parts []string) string {
	for _, p := range parts[2:] {
		if strings.HasPrefix(p, "reason=") {
			return strings.TrimPrefix(p, "reason=")
		}
	}
	if len(parts) > 2 {
		return strings.Join(parts[2:], " ")
	}
	return "unknown failure"
}

func (c *Client) allocID() string {
	return strconv.FormatUint(c.nextID.Add(1), 10)
}

// applyDeadline ports the ctx deadline onto the net.Conn so a slow server hits
// a read/write deadline instead of hanging. Returns ctx.Err if ctx is done.
func (c *Client) applyDeadline(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return waitFailure(err)
	}
	if dl, ok := ctx.Deadline(); ok {
		return c.conn.SetDeadline(dl)
	}
	return nil
}

// waitFailure marks a deadline that elapsed while waiting on auth as
// unavailability.
//
// Only a DEADLINE, never a cancellation. A cancelled context is the caller
// giving up -- a client that disconnected, a request abandoned -- and calling
// that a service outage would report our own callers' departures as failures
// of yarilo-auth. The deadlines that reach here are the request budgets the
// resolvers set, which is the case the mark is for: a Service with no
// endpoints blackholes rather than refusing, so the failure arrives as a
// timeout with nothing else to recognise it by.
func waitFailure(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return err
}

func (c *Client) clearDeadline() {
	_ = c.conn.SetDeadline(time.Time{})
}
