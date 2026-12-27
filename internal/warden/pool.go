package warden

import (
	"crypto/tls"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Pool is a fixed set of long-lived connections to yarilo-warden, each guarded
// by its own mutex.
//
// Sessions do NOT own a connection: every command carries the session id on the
// wire and the server keeps no per-connection state, so a connection is freely
// shared. Losing one redials in a few hundred ms, well within the session TTL. See internal/warden/shared_conn_test.go for the pinned invariants.
type Pool struct {
	addr   string
	tlsCfg *tls.Config
	opts   PoolOptions

	conns []*pooledConn
	next  atomic.Uint64

	closeOnce sync.Once
	closed    atomic.Bool

	ttl atomic.Int64 // the session TTL in ms from the last CONNECT reply
}

// SessionTTL is the session TTL the warden named in its last CONNECT reply, or
// the configured one before any reply, so a session let in while the warden is
// unreachable is still renewed.
func (p *Pool) SessionTTL() time.Duration {
	if ms := p.ttl.Load(); ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return p.opts.SessionTTL
}

// PoolOptions are warden_service.client_dial_timeout, client_attempts and
// session_ttl.
type PoolOptions struct {
	DialTimeout time.Duration
	Attempts    int
	SessionTTL  time.Duration
}

// PoolOptionsFrom reads them from the warden_service section.
func PoolOptionsFrom(c config.WardenServiceConfig) PoolOptions {
	return PoolOptions{
		DialTimeout: time.Duration(c.ClientDialTimeout) * time.Second,
		Attempts:    c.ClientAttempts,
		SessionTTL:  time.Duration(c.SessionTTL) * time.Second,
	}
}

// pooledConn is one connection and the mutex serialising its round trips.
type pooledConn struct {
	mu sync.Mutex
	c  *Conn // nil until first use, and after a transport error
}

// NewPool creates a Pool of size connections against addr, dialled lazily on
// first use so it can be built before yarilo-warden is reachable. A call is
// tried o.Attempts times, each after the first on a new connection.
func NewPool(addr string, tlsCfg *tls.Config, size int, o PoolOptions) *Pool {
	p := &Pool{addr: addr, tlsCfg: tlsCfg, opts: o, conns: make([]*pooledConn, size)}
	for i := range p.conns {
		p.conns[i] = &pooledConn{}
	}
	return p
}

// Size reports how many connections the pool holds.
func (p *Pool) Size() int { return len(p.conns) }

// Close closes every connection. Safe to call once; further calls are no-ops.
func (p *Pool) Close() {
	p.closeOnce.Do(func() {
		p.closed.Store(true)
		for _, pc := range p.conns {
			pc.mu.Lock()
			if pc.c != nil {
				pc.c.Close()
				pc.c = nil
			}
			pc.mu.Unlock()
		}
	})
}

// do runs fn on one connection, redialling and retrying once on a dead
// connection. The retry is safe because every op is idempotent in its session
// id (a repeated CONNECT upserts the same record). ErrTooManyConns is a
// protocol answer, not a transport failure, so it never triggers a redial.
func (p *Pool) do(fn func(*Conn) error) error {
	if p.closed.Load() {
		return errors.New("warden/pool: closed")
	}
	pc := p.conns[int(p.next.Add(1)-1)%len(p.conns)]

	pc.mu.Lock()
	defer pc.mu.Unlock()

	for attempt := range p.opts.Attempts {
		if pc.c == nil {
			c, err := Dial(p.addr, p.tlsCfg, p.opts.DialTimeout)
			if err != nil {
				return err
			}
			pc.c = c
		}
		err := fn(pc.c)
		if err == nil || errors.Is(err, ErrTooManyConns) {
			return err
		}
		// Transport failure: discard the connection and retry once on a fresh one.
		pc.c.Close()
		pc.c = nil
		if attempt == p.opts.Attempts-1 {
			return err
		}
	}
	return errors.New("warden/pool: no attempts")
}

// Connect registers a session. Returns ErrTooManyConns when the server refuses
// it because the (user, ip) pair is at its limit.
func (p *Pool) Connect(id, user, ip, service string) error {
	return p.ConnectLimits(id, user, ip, service, UserLimits{})
}

// ConnectLimits registers a session against the user's own limits.
func (p *Pool) ConnectLimits(id, user, ip, service string, l UserLimits) error {
	return p.do(func(c *Conn) error {
		err := c.ConnectLimits(id, user, ip, service, l)
		if ms := c.ttl.Load(); ms > 0 {
			p.ttl.Store(ms)
		}
		return err
	})
}

// Disconnect deregisters a session and releases its accounting slot.
func (p *Pool) Disconnect(id, user, ip, service string) error {
	return p.do(func(c *Conn) error { return c.Disconnect(id, user, ip, service) })
}

// Backend records the backend pod IP a session was routed to (#814).
func (p *Pool) Backend(id, backendIP string) error {
	return p.do(func(c *Conn) error { return c.Backend(id, backendIP) })
}

// Select records the currently-SELECTed mailbox for a session.
func (p *Pool) Select(id, folder string) error {
	return p.do(func(c *Conn) error { return c.Select(id, folder) })
}

// PenaltyLookup / PenaltyUpdate run the auth-penalty ops over the pool so they
// survive a warden restart (#946): p.do redials and retries once. Satisfies
// protocol.PenaltyStore.
func (p *Pool) PenaltyLookup(ip string) (int, error) {
	var count int
	err := p.do(func(c *Conn) error {
		var lerr error
		count, lerr = c.PenaltyLookup(ip)
		return lerr
	})
	return count, err
}

func (p *Pool) PenaltyUpdate(ip string, count int) error {
	return p.do(func(c *Conn) error { return c.PenaltyUpdate(ip, count) })
}

// Who lists the live sessions matching f.
func (p *Pool) Who(f WhoFilter) ([]SessionInfo, error) {
	var out []SessionInfo
	err := p.do(func(c *Conn) error {
		var werr error
		out, werr = c.Who(f)
		return werr
	})
	return out, err
}

// Live reports whether sessionID is one of user's live sessions.
func (p *Pool) Live(user, sessionID string) (bool, error) {
	list, err := p.Who(WhoFilter{User: user})
	if err != nil {
		return false, err
	}
	for _, si := range list {
		if si.ID == sessionID && si.User == user {
			return true, nil
		}
	}
	return false, nil
}

// Heartbeat renews a session's TTL. Reports false when the server does not know
// the session (reaped); the caller must then re-issue CONNECT.
func (p *Pool) Heartbeat(id string) (bool, error) {
	var known bool
	err := p.do(func(c *Conn) error {
		var herr error
		known, herr = c.Heartbeat(id)
		return herr
	})
	return known, err
}
