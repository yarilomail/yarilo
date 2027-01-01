// Package backendreg self-registers a backend with the director and
// heartbeats, so the ring reflects live backend pods.
package backendreg

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/lineio"
)

// Options configures a Client.
type Options struct {
	// DirectorAddr is "host:port"; any director replica works, the
	// registration is gossiped ring-wide.
	DirectorAddr string
	// SelfIP/Port/Tag identify this backend in the ring; Port is the
	// session port. Vhosts is the ring weight (0 = default 100).
	SelfIP string
	Port   int
	Tag    string
	Vhosts int
	// Interval paces the heartbeat. 0 = 10s.
	Interval time.Duration
	// Healthy gates the heartbeat; an unhealthy backend goes silent and
	// its lease expires ring-wide.
	Healthy func() bool
	// TLS wraps the director connection when non-nil (internal mTLS).
	TLS *tls.Config
	// ReconnectBackoffMin is the first pause before a reconnect; each failed
	// one doubles it up to ReconnectBackoffMax.
	ReconnectBackoffMin time.Duration
	ReconnectBackoffMax time.Duration
	// DialTimeout bounds one dial of the director.
	DialTimeout time.Duration
	// BackoffResetIntervals: a connection that lived longer than this many
	// Intervals sends the pause back to ReconnectBackoffMin.
	BackoffResetIntervals int
	// LeaveFlush is how long the sidecar waits after Leave for BACKEND-DOWN to go out.
	LeaveFlush time.Duration
}

// Client maintains a registration connection to the director and sends a
// seq'd BACKEND-UP heartbeat while healthy, a BACKEND-DOWN on graceful
// Leave, and a BACKEND-FLUSH on Drain (overload).
type Client struct {
	opts Options
	seq  atomic.Uint64

	wrMu sync.Mutex
	wr   *bufio.Writer
	// left is set by Leave: a heartbeat after it would put the pod back in
	// the ring (#3093).
	left bool
}

func New(opts Options) *Client {
	if opts.Healthy == nil {
		opts.Healthy = func() bool { return true }
	}
	c := &Client{opts: opts}
	// seed seq from unix time so a restart on the same IP without a
	// graceful LEAVE resumes above the director's last recorded seq;
	// seq is per-origin, so cross-pod clock skew doesn't matter
	c.seq.Store(uint64(time.Now().Unix()))
	return c
}

// Run keeps a registration connection to the director alive until ctx ends,
// reconnecting with capped backoff and heartbeating while healthy.
func (c *Client) Run(ctx context.Context) {
	if c.opts.DirectorAddr == "" {
		slog.Info("backendreg: no director address configured, registration disabled")
		return
	}
	backoff := c.opts.ReconnectBackoffMin
	for {
		if ctx.Err() != nil {
			return
		}
		start := time.Now()
		if err := c.runOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("backendreg: director connection lost, reconnecting", "err", err, "backoff", backoff)
		}
		backoff = c.afterConnection(backoff, time.Since(start))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			backoff = c.doubled(backoff)
		}
	}
}

// LeaveFlush is the wait after Leave that lets BACKEND-DOWN reach the director.
func (c *Client) LeaveFlush() time.Duration { return c.opts.LeaveFlush }

// afterConnection is the pause after a connection that lived that long: a
// healthy one does not pass a pegged maximum on to the next drop.
func (c *Client) afterConnection(backoff, lived time.Duration) time.Duration {
	if lived > time.Duration(c.opts.BackoffResetIntervals)*c.opts.Interval {
		return c.opts.ReconnectBackoffMin
	}
	return backoff
}

// doubled is the pause after one more failed reconnect.
func (c *Client) doubled(backoff time.Duration) time.Duration {
	return min(2*backoff, c.opts.ReconnectBackoffMax)
}

func (c *Client) runOnce(ctx context.Context) error {
	dialer := &net.Dialer{Timeout: c.opts.DialTimeout}
	var conn net.Conn
	var err error
	if c.opts.TLS != nil {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: c.opts.TLS}).DialContext(ctx, "tcp", c.opts.DirectorAddr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", c.opts.DirectorAddr)
	}
	if err != nil {
		return fmt.Errorf("backendreg: dial: %w", err)
	}
	defer conn.Close()

	rd := bufio.NewReaderSize(conn, 4096)
	// consume the director's handshake (VERSION / HOST-HAND* / DONE)
	for {
		line, rErr := lineio.ReadLine(rd, lineio.MaxInternal)
		if rErr != nil {
			return fmt.Errorf("backendreg: handshake read: %w", rErr)
		}
		if line == "DONE\n" || line == "DONE" {
			break
		}
	}
	// send our handshake, then take over the write side
	wr := bufio.NewWriter(conn)
	if _, err := fmt.Fprintf(wr, "VERSION\tyarilo-director\t1\t0\nME\t%s\t%d\t0\nDONE\n", c.opts.SelfIP, c.opts.Port); err != nil {
		return fmt.Errorf("backendreg: handshake send: %w", err)
	}
	if err := wr.Flush(); err != nil {
		return fmt.Errorf("backendreg: handshake flush: %w", err)
	}
	c.wrMu.Lock()
	c.wr = wr
	c.wrMu.Unlock()
	defer func() {
		c.wrMu.Lock()
		c.wr = nil
		c.wrMu.Unlock()
	}()

	// reply PONG to the director's PING keepalive - the director closes
	// clients that don't PONG within PingTimeout. everything else is
	// ignored; a closed connection surfaces as a read error.
	readErr := make(chan error, 1)
	go func() {
		for {
			line, e := lineio.ReadLine(rd, lineio.MaxInternal)
			if e != nil {
				readErr <- e
				return
			}
			if strings.TrimRight(line, "\r\n") == "PING" {
				c.send("PONG")
			}
		}
	}()

	// heartbeat immediately, then on the interval
	c.heartbeat()
	t := time.NewTicker(c.opts.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case e := <-readErr:
			return fmt.Errorf("backendreg: read: %w", e)
		case <-t.C:
			c.heartbeat()
		}
	}
}

// heartbeat sends one seq'd BACKEND-UP if healthy. An unhealthy backend
// simply goes silent - the director expires its lease.
func (c *Client) heartbeat() {
	if !c.opts.Healthy() {
		slog.Warn("backendreg: unhealthy, skipping heartbeat (director will expire the lease)")
		return
	}
	c.wrMu.Lock()
	defer c.wrMu.Unlock()
	if c.left {
		return
	}
	c.sendLocked(fmt.Sprintf("BACKEND-UP\t%s\t%d\t%s\t%d\t%d",
		c.opts.SelfIP, c.opts.Port, c.opts.Tag, c.opts.Vhosts, c.seq.Add(1)))
}

// Leave sends BACKEND-DOWN so the director removes this backend
// immediately (remove + rehash) instead of waiting out the TTL. The last seq
// tells every director which heartbeats came before the removal (#2255). No
// heartbeat follows it, on this connection or a later one.
func (c *Client) Leave() {
	c.wrMu.Lock()
	defer c.wrMu.Unlock()
	c.left = true
	c.sendLocked(fmt.Sprintf("BACKEND-DOWN\t%s\t%d", c.opts.SelfIP, c.seq.Load()))
}

// Drain sends BACKEND-FLUSH: the backend stays in the ring, new lookups
// stop landing on it, existing sessions keep; no rehash.
func (c *Client) Drain() {
	c.send(fmt.Sprintf("BACKEND-FLUSH\t%s", c.opts.SelfIP))
}

func (c *Client) send(line string) {
	c.wrMu.Lock()
	defer c.wrMu.Unlock()
	c.sendLocked(line)
}

func (c *Client) sendLocked(line string) {
	if c.wr == nil {
		return
	}
	_, _ = fmt.Fprintln(c.wr, line)
	_ = c.wr.Flush()
}
