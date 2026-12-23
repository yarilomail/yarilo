package warden

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/lineio"
	"github.com/yarilomail/yarilo/v2/pkg/sockaddr"
)

// Conn is a single TCP connection to yarilo-warden for one login session.
// Dial, call Connect once, defer Disconnect+Close.
type Conn struct {
	conn net.Conn
	rd   *bufio.Reader
	ttl  atomic.Int64 // the session TTL in ms from the last CONNECT reply
}

// SessionTTL is the session TTL the warden named in its last CONNECT reply,
// or DefaultSessionTTL before one, or from a warden that names none.
func (c *Conn) SessionTTL() time.Duration { return ttlOr(c.ttl.Load()) }

func ttlOr(ms int64) time.Duration {
	if ms <= 0 {
		return DefaultSessionTTL
	}
	return time.Duration(ms) * time.Millisecond
}

// Dial connects to the warden server, reads the version handshake, and returns
// a ready Conn. tlsCfg may be nil for plain TCP.
func Dial(addr string, tlsCfg *tls.Config, timeout time.Duration) (*Conn, error) {
	return DialContext(context.Background(), addr, tlsCfg, timeout)
}

// DialContext is Dial that ctx can abandon, the greeting read included.
func DialContext(ctx context.Context, addr string, tlsCfg *tls.Config, timeout time.Duration) (*Conn, error) {
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	d := &net.Dialer{Timeout: timeout}
	var raw net.Conn
	var err error
	raw, err = sockaddr.DialTLS(ctx, d, addr, tlsCfg)
	if err != nil {
		return nil, fmt.Errorf("warden/client: dial %s: %w", addr, err)
	}
	c := &Conn{conn: raw, rd: bufio.NewReaderSize(raw, 512)}
	// The dial timeout covers the connect; the greeting is a read of its own.
	_ = raw.SetDeadline(time.Now().Add(timeout))
	stop := context.AfterFunc(ctx, func() { _ = raw.SetDeadline(time.Now()) })
	err = c.readHandshake()
	if !stop() {
		err = fmt.Errorf("warden/client: dial %s: %w", addr, ctx.Err())
	}
	if err != nil {
		raw.Close()
		return nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	return c, nil
}

func (c *Conn) readHandshake() error {
	// VERSION\tyarilo-warden\t1\t0\n
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return fmt.Errorf("warden/client: read version: %w", err)
	}
	line = strings.TrimRight(line, "\n")
	fields := strings.Split(line, "\t")
	if len(fields) < 2 || fields[0] != "VERSION" || fields[1] != protoName {
		return fmt.Errorf("warden/client: unexpected handshake: %q", line)
	}
	// DONE\n
	done, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return fmt.Errorf("warden/client: read done: %w", err)
	}
	if strings.TrimRight(done, "\n") != "DONE" {
		return fmt.Errorf("warden/client: expected DONE, got %q", done)
	}
	return nil
}

// Connect sends CONNECT and returns nil on OK, ErrTooManyConns on FAIL, or a
// transport error. id must be unique per request (e.g. session sequence number).
func (c *Conn) Connect(id, user, ip, service string) error {
	return c.ConnectLimits(id, user, ip, service, UserLimits{})
}

// ConnectLimits is Connect for a user whose userdb names limits of its own
// (#2460).
func (c *Conn) ConnectLimits(id, user, ip, service string, l UserLimits) error {
	line := "CONNECT\t" + id + "\t" + user + "\t" + ip + "\t" + service
	if l.UserIP != nil {
		line += "\tlimit=" + strconv.Itoa(*l.UserIP)
	}
	if l.User != nil {
		line += "\tuser_limit=" + strconv.Itoa(*l.User)
	}
	if _, err := fmt.Fprint(c.conn, line+"\n"); err != nil {
		return fmt.Errorf("warden/client: write CONNECT: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return fmt.Errorf("warden/client: read CONNECT response: %w", err)
	}
	line = strings.TrimRight(line, "\n")
	fields := strings.Split(line, "\t")
	if len(fields) >= 1 && fields[0] == "FAIL" {
		return ErrTooManyConns
	}
	if len(fields) < 2 || fields[0] != "OK" {
		return fmt.Errorf("warden/client: unexpected CONNECT response: %q", line)
	}
	for _, f := range fields[2:] {
		if v, ok := strings.CutPrefix(f, "ttl="); ok {
			if ms, err := strconv.ParseInt(v, 10, 64); err == nil && ms > 0 {
				c.ttl.Store(ms)
			}
		}
	}
	return nil
}

// Disconnect sends DISCONNECT and reads the acknowledgement.
// Errors are non-fatal (session is ending anyway).
func (c *Conn) Disconnect(id, user, ip, service string) error {
	if _, err := fmt.Fprintf(c.conn, "DISCONNECT\t%s\t%s\t%s\t%s\n", id, user, ip, service); err != nil {
		return fmt.Errorf("warden/client: write DISCONNECT: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return fmt.Errorf("warden/client: read DISCONNECT response: %w", err)
	}
	line = strings.TrimRight(line, "\n")
	fields := strings.Split(line, "\t")
	if len(fields) < 1 || fields[0] != "OK" {
		return fmt.Errorf("warden/client: unexpected DISCONNECT response: %q", line)
	}
	return nil
}

// WhoFilter narrows the WHO listing. Empty fields match everything.
type WhoFilter struct {
	Service string
	User    string
}

// Who streams the active session list from the warden server. The
// returned slice is empty (not nil) when no sessions match. Errors
// are transport-level - an empty list with no error means the
// server returned DONE without any sessions.
func (c *Conn) Who(f WhoFilter) ([]SessionInfo, error) {
	args := []string{"WHO"}
	if f.Service != "" {
		args = append(args, "service="+f.Service)
	}
	if f.User != "" {
		args = append(args, "user="+f.User)
	}
	if _, err := fmt.Fprintln(c.conn, strings.Join(args, "\t")); err != nil {
		return nil, fmt.Errorf("warden/client: write WHO: %w", err)
	}
	out := make([]SessionInfo, 0, 8)
	for {
		line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
		if err != nil {
			return nil, fmt.Errorf("warden/client: read WHO response: %w", err)
		}
		line = strings.TrimRight(line, "\n")
		fields := strings.Split(line, "\t")
		switch fields[0] {
		case "SESSION":
			if len(fields) < 6 {
				continue
			}
			ts, _ := strconv.ParseInt(fields[5], 10, 64)
			// Folder is the 1.4 addition; tolerate its absence
			// so a 1.3 server (or pre-SELECT session) still
			// parses cleanly.
			var folder string
			if len(fields) >= 7 {
				folder = fields[6]
			}
			// Backend is the 1.7 addition (#814); tolerate its absence
			// so a pre-1.7 server (or pre-routing session) still parses.
			var backend string
			if len(fields) >= 8 {
				backend = fields[7]
			}
			out = append(out, SessionInfo{
				ID:          fields[1],
				User:        fields[2],
				IP:          fields[3],
				Service:     fields[4],
				ConnectedAt: time.Unix(ts, 0).UTC(),
				Folder:      folder,
				Backend:     backend,
			})
		case "DONE":
			return out, nil
		default:
			return nil, fmt.Errorf("warden/client: unexpected WHO line: %q", line)
		}
	}
}

// Dump requests the admin/debug snapshot (DUMP): accounting counters with their
// live tally (drift) and penalty entries with remaining TTL. Reads CNT/PEN lines
// until DONE.
func (c *Conn) Dump() (*StateDump, error) {
	if _, err := fmt.Fprintln(c.conn, "DUMP"); err != nil {
		return nil, fmt.Errorf("warden/client: write DUMP: %w", err)
	}
	d := &StateDump{}
	for {
		line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
		if err != nil {
			return nil, fmt.Errorf("warden/client: read DUMP response: %w", err)
		}
		line = strings.TrimRight(line, "\n")
		fields := strings.Split(line, "\t")
		switch fields[0] {
		case "CNT":
			if len(fields) < 4 {
				continue
			}
			counter, _ := strconv.Atoi(fields[2])
			live, _ := strconv.Atoi(fields[3])
			cs := CounterStat{UserIP: fields[1], Counter: counter, Live: live}
			if len(fields) > 4 {
				cs.Service = fields[4]
			}
			d.Counters = append(d.Counters, cs)
		case "PEN":
			if len(fields) < 4 {
				continue
			}
			cnt, _ := strconv.Atoi(fields[2])
			ttl, _ := strconv.Atoi(fields[3])
			d.Penalties = append(d.Penalties, PenaltyStat{IP: fields[1], Count: cnt, TTLSecs: ttl})
		case "DONE":
			return d, nil
		default:
			return nil, fmt.Errorf("warden/client: unexpected DUMP line: %q", line)
		}
	}
}

// Heartbeat extends the TTL of an active session on the warden
// server. Returns (true, nil) on hit, (false, nil) when the
// server reports `reason=unknown` (caller should re-issue
// Connect), or an error on transport failure.
func (c *Conn) Heartbeat(id string) (bool, error) {
	if _, err := fmt.Fprintf(c.conn, "HEARTBEAT\t%s\n", id); err != nil {
		return false, fmt.Errorf("warden/client: write HEARTBEAT: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return false, fmt.Errorf("warden/client: read HEARTBEAT response: %w", err)
	}
	line = strings.TrimRight(line, "\n")
	fields := strings.Split(line, "\t")
	if len(fields) < 2 || fields[0] != "OK" {
		return false, fmt.Errorf("warden/client: unexpected HEARTBEAT response: %q", line)
	}
	for _, f := range fields[2:] {
		if f == "reason=unknown" {
			return false, nil
		}
	}
	return true, nil
}

// Select tells the warden server which IMAP mailbox the session
// is currently SELECTed in. Empty folder means UNSELECT.
//
// Best-effort: returns nil for unknown session (the server's
// reason=unknown reply is expected when the session was reaped),
// and surfaces only transport errors. Callers are not expected
// to alter their flow based on the result.
func (c *Conn) Select(id, folder string) error {
	if _, err := fmt.Fprintf(c.conn, "SELECT\t%s\t%s\n", id, folder); err != nil {
		return fmt.Errorf("warden/client: write SELECT: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return fmt.Errorf("warden/client: read SELECT response: %w", err)
	}
	line = strings.TrimRight(line, "\n")
	fields := strings.Split(line, "\t")
	if len(fields) < 2 || fields[0] != "OK" {
		return fmt.Errorf("warden/client: unexpected SELECT response: %q", line)
	}
	return nil
}

// SetDeadline bounds one exchange; without it a silent server holds its caller.
func (c *Conn) SetDeadline(t time.Time) error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.SetDeadline(t)
}

// Backend records the backend pod IP a session was routed to (#814). The login
// pod pushes this once, after the director LOOKUP resolves the backend, so
// `who` can show only the sessions on the backend it runs against. Mirrors
// Select. Best-effort at the call site: a pre-1.7 warden returns no OK, and the
// caller ignores the error.
func (c *Conn) Backend(id, backendIP string) error {
	if _, err := fmt.Fprintf(c.conn, "BACKEND\t%s\t%s\n", id, backendIP); err != nil {
		return fmt.Errorf("warden/client: write BACKEND: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return fmt.Errorf("warden/client: read BACKEND response: %w", err)
	}
	line = strings.TrimRight(line, "\n")
	fields := strings.Split(line, "\t")
	if len(fields) < 2 || fields[0] != "OK" {
		return fmt.Errorf("warden/client: unexpected BACKEND response: %q", line)
	}
	return nil
}

// Lookup asks the server how many active sessions exist for
// (user, service). Returns 0 when no sessions match. Used by
// LMTP at RCPT TO to enforce lmtp_user_concurrency_limit
// cluster-wide before issuing Connect.
func (c *Conn) Lookup(user, service string) (int, error) {
	if _, err := fmt.Fprintf(c.conn, "LOOKUP\t%s\t%s\n", user, service); err != nil {
		return 0, fmt.Errorf("warden/client: write LOOKUP: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return 0, fmt.Errorf("warden/client: read LOOKUP response: %w", err)
	}
	line = strings.TrimRight(line, "\n")
	fields := strings.Split(line, "\t")
	if len(fields) < 2 || fields[0] != "COUNT" {
		return 0, fmt.Errorf("warden/client: unexpected LOOKUP response: %q", line)
	}
	n, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, fmt.Errorf("warden/client: bad LOOKUP count %q: %w", fields[1], err)
	}
	return n, nil
}

// PenaltyLookup asks the server for the current auth-penalty
// counter for the supplied client IP. Returns 0 when no entry
// exists or the entry has decayed past the penalty timeout.
//
// Used by yarilo-auth BEFORE running the passdb chain: the
// returned count is passed to PenaltyToSecs and the caller sleeps
// that long so a single attacker IP pays exponential cost per
// failed attempt regardless of which auth pod they land on.
func (c *Conn) PenaltyLookup(ip string) (int, error) {
	if _, err := fmt.Fprintf(c.conn, "PENALTY-LOOKUP\t%s\n", ip); err != nil {
		return 0, fmt.Errorf("warden/client: write PENALTY-LOOKUP: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return 0, fmt.Errorf("warden/client: read PENALTY-LOOKUP response: %w", err)
	}
	line = strings.TrimRight(line, "\n")
	fields := strings.Split(line, "\t")
	if len(fields) < 2 || fields[0] != "PENALTY" {
		return 0, fmt.Errorf("warden/client: unexpected PENALTY-LOOKUP response: %q", line)
	}
	n, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, fmt.Errorf("warden/client: bad PENALTY count %q: %w", fields[1], err)
	}
	return n, nil
}

// PenaltyUpdate sets the auth-penalty counter for the supplied
// client IP. Count is clamped server-side to [0, MaxPenalty];
// count==0 deletes the entry (auth success resets backoff).
// Callers use count+1 on every fail, count=0 on every success.
func (c *Conn) PenaltyUpdate(ip string, count int) error {
	if _, err := fmt.Fprintf(c.conn, "PENALTY-UPDATE\t%s\t%d\n", ip, count); err != nil {
		return fmt.Errorf("warden/client: write PENALTY-UPDATE: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return fmt.Errorf("warden/client: read PENALTY-UPDATE response: %w", err)
	}
	if strings.TrimRight(line, "\n") != "OK" {
		return fmt.Errorf("warden/client: unexpected PENALTY-UPDATE response: %q", line)
	}
	return nil
}

// Unblock clears ip's penalty and takes user's counters down to the user's
// live sessions; either may be empty, not both. Returns the count the penalty
// held and how many connections the counters lost.
func (c *Conn) Unblock(ip, user string) (penalty, counters int, err error) {
	if strings.ContainsAny(ip+user, "\t\r\n") {
		return 0, 0, fmt.Errorf("warden/client: UNBLOCK argument holds a tab or a line break")
	}
	if _, err := fmt.Fprintf(c.conn, "UNBLOCK\t%s\t%s\n", ip, user); err != nil {
		return 0, 0, fmt.Errorf("warden/client: write UNBLOCK: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return 0, 0, fmt.Errorf("warden/client: read UNBLOCK response: %w", err)
	}
	fields := strings.Split(strings.TrimRight(line, "\n"), "\t")
	switch {
	case fields[0] == "FAIL" && len(fields) > 1:
		return 0, 0, fmt.Errorf("warden: unblock: %s", fields[1])
	case fields[0] != "UNBLOCKED" || len(fields) != 3:
		return 0, 0, fmt.Errorf("warden/client: unexpected UNBLOCK response: %q", line)
	}
	if penalty, err = strconv.Atoi(fields[1]); err != nil {
		return 0, 0, fmt.Errorf("warden/client: bad UNBLOCK penalty %q: %w", fields[1], err)
	}
	if counters, err = strconv.Atoi(fields[2]); err != nil {
		return 0, 0, fmt.Errorf("warden/client: bad UNBLOCK counters %q: %w", fields[2], err)
	}
	return penalty, counters, nil
}

// Close closes the underlying TCP connection.
func (c *Conn) Close() { c.conn.Close() }

// Emit publishes an event on the named channel. Subscribers
// listening on the same channel receive a push asynchronously.
// Returns nil on the server's OK ack; transport errors propagate.
//
// EMIT is fire-and-forget from a delivery standpoint - the server
// does not block on slow subscribers, so OK means "queued", not
// "received by every subscriber".
func (c *Conn) Emit(channel, payload string) error {
	if _, err := fmt.Fprintf(c.conn, "EMIT\t%s\t%s\n", channel, payload); err != nil {
		return fmt.Errorf("warden/client: write EMIT: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return fmt.Errorf("warden/client: read EMIT response: %w", err)
	}
	if strings.TrimRight(line, "\n") != "OK" {
		return fmt.Errorf("warden/client: unexpected EMIT response: %q", line)
	}
	return nil
}

// Subscribe takes over this connection as a server→client push
// channel for `channel`. The returned chan of payloads receives
// one entry per EVENT line from the server, and closes when ctx
// is cancelled or the underlying conn errors out.
//
// IMPORTANT: SUBSCRIBE makes the connection unusable for any
// other command afterwards - open a dedicated conn for each
// subscription. Caller should not call Close() before ctx is
// cancelled; the subscriber goroutine owns the conn lifecycle.
func (c *Conn) Subscribe(ctx context.Context, channel string) (<-chan string, error) {
	if _, err := fmt.Fprintf(c.conn, "SUBSCRIBE\t%s\n", channel); err != nil {
		return nil, fmt.Errorf("warden/client: write SUBSCRIBE: %w", err)
	}
	line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
	if err != nil {
		return nil, fmt.Errorf("warden/client: read SUBSCRIBE ack: %w", err)
	}
	if strings.TrimRight(line, "\n") != "OK" {
		return nil, fmt.Errorf("warden/client: unexpected SUBSCRIBE ack: %q", line)
	}
	out := make(chan string, 16)
	// ctx-cancel closer: closing the conn forces ReadString to
	// return immediately, which lets the reader goroutine exit
	// and close `out`.
	go func() {
		<-ctx.Done()
		_ = c.conn.Close()
	}()
	go func() {
		defer close(out)
		for {
			line, err := lineio.ReadLine(c.rd, lineio.MaxInternal)
			if err != nil {
				return
			}
			fields := strings.Split(strings.TrimRight(line, "\n"), "\t")
			if len(fields) < 3 || fields[0] != "EVENT" {
				continue
			}
			select {
			case out <- fields[2]:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// ErrTooManyConns is returned by Connect when the warden server responds FAIL
// with reason=too-many-connections.
var ErrTooManyConns = fmt.Errorf("warden: too many connections")
