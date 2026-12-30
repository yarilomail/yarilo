package locks

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// defaultWaitPoolSize is the number of connections kept for waiting acquires.
// A waiting call holds its connection for as long as it waits -- up to the
// caller's limit, tens of seconds -- so this is sized for concurrent waiters,
// not for round trips: at fifty sessions with a few folders each, a pool much
// smaller than this only moves the queue from the lock service into the pool.
const defaultWaitPoolSize = 64

// waitIdleTimeout closes a kept connection nobody has used for this long. A
// pool that only ever grows holds a file descriptor and a server-side
// connection for a burst that happened once.
const waitIdleTimeout = 2 * time.Minute

// defaultPoolSize is the number of concurrent control connections per Client.
// Each connection handles one round-trip at a time; the pool lets goroutines
// proceed in parallel instead of serialising through a single mutex.
const defaultPoolSize = 16

// connSlot is one entry in the Client connection pool.
type connSlot struct {
	conn   net.Conn
	reader *reader
	// idleSince is when this slot was last returned; a slot idle past
	// waitIdleTimeout is closed rather than reused.
	idleSince time.Time
	// gen is the generation the server named at this connection's handshake.
	gen string
}

// Client is the Locker implementation talking the TAB-delimited wire protocol.
// It maintains a pool of control connections so concurrent goroutines do not
// serialise; SUBSCRIBE opens a dedicated connection per subscription.
//
// Owner convention (not enforced): callers pass "<process>/<pid>/<sessionID>"
// so the BUSY response identifies the contending peer in logs.
type Client struct {
	dial         Dialer
	poolSize     int
	waitPoolSize int

	// idle is the connection pool: a buffered channel of available slots.
	// Taking a slot gives exclusive access to its conn; returning it makes it
	// available again. Cap = poolSize; starts with all-nil conns (lazy connect).
	idle chan *connSlot

	// The waiting pool: a semaphore for how many waits may be in flight, and
	// a stack of connections kept for them. A stack, not a queue: the slot
	// just returned is the one still connected, so reuse takes it first and
	// the pool only ever holds as many connections as there were concurrent
	// waits.
	waitSem  chan struct{}
	waitMu   sync.Mutex
	waitFree []*connSlot

	// holdsMu guards the holds map. Separate from the pool so HoldsResource is
	// safe to call mid-roundtrip.
	//
	// Holds are tracked per-goroutine, so the HoldsResource re-entrancy
	// short-circuit applies only to the goroutine that took the lock; a
	// concurrent goroutine on the same client sees no hold and goes through
	// normal Acquire (ErrBusy + retry until release).
	holdsMu sync.RWMutex
	holds   map[uint64]map[string]hold // goID → resource → hold
	// holders is the goroutine each held lock was granted to, by lock ID:
	// the release and the hold read it there instead of unwinding the
	// stack again.
	holders map[string]uint64

	// gen is the lock service generation last seen at a handshake; genDone
	// closes when a handshake names another, which ends every hold granted
	// under the old one (#2425).
	genMu   sync.Mutex
	gen     string
	genDone chan struct{}

	closeOnce sync.Once
	closed    chan struct{}
}

// ClientOption tunes a Client at construction time.
type ClientOption func(*Client)

// WithWaitPoolSize overrides the number of connections kept for waiting
// acquires.
func WithWaitPoolSize(n int) ClientOption {
	return func(c *Client) { c.waitPoolSize = n }
}

// WithPoolSize overrides the number of concurrent control connections, 16 by
// default; more cut contention under high concurrency at the cost of connections.
func WithPoolSize(n int) ClientOption {
	return func(c *Client) {
		if n > 0 {
			c.poolSize = n
		}
	}
}

// Dialer opens a fresh connection to the locks server. Used for both pool
// slots and per-subscription conns.
type Dialer func(ctx context.Context) (net.Conn, error)

// DialUnix returns a Dialer for embedded mode (Unix socket).
func DialUnix(path string) Dialer {
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		c, err := d.DialContext(ctx, "unix", path)
		if err != nil {
			return nil, fmt.Errorf("locks/client: dial unix %q: %w", path, err)
		}
		return c, nil
	}
}

// DialTCP returns a Dialer for remote mode over plain TCP (no TLS).
func DialTCP(addr string) Dialer {
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("locks/client: dial tcp %q: %w", addr, err)
		}
		return c, nil
	}
}

// DialTLS returns a Dialer for remote mode (mTLS TCP).
func DialTLS(addr string, tlsCfg *tls.Config) Dialer {
	return func(ctx context.Context) (net.Conn, error) {
		if tlsCfg == nil {
			return nil, fmt.Errorf("locks/client: nil tls config for remote mode")
		}
		d := tls.Dialer{Config: tlsCfg}
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("locks/client: dial tls %q: %w", addr, err)
		}
		return c, nil
	}
}

// NewClient creates a Client with a lazy-initialised connection pool. The first
// round-trip on each pool slot establishes the connection and performs the
// version handshake. Call Close to release all connections.
func NewClient(ctx context.Context, dial Dialer, opts ...ClientOption) (*Client, error) {
	c := &Client{
		dial:         dial,
		poolSize:     defaultPoolSize,
		waitPoolSize: defaultWaitPoolSize,
		holds:        make(map[uint64]map[string]hold),
		holders:      make(map[string]uint64),
		closed:       make(chan struct{}),
	}
	for _, opt := range opts {
		opt(c)
	}
	c.idle = make(chan *connSlot, c.poolSize)
	for i := 0; i < c.poolSize; i++ {
		c.idle <- &connSlot{} // conn == nil → lazy connect on first use
	}
	c.waitSem = make(chan struct{}, c.waitPoolSize)
	// Swept on a timer, not only when the next waiting call takes a slot: a
	// pool nobody uses would otherwise hold its connections -- and the
	// server's -- until the process ended.
	go c.sweepWaitPool()
	// Verify the server is reachable by connecting one slot eagerly.
	slot := <-c.idle
	if err := c.ensureConnected(ctx, slot); err != nil {
		c.idle <- slot // return before closing so Close() can drain
		return nil, err
	}
	c.idle <- slot
	return c, nil
}

func (c *Client) handshakeSlot(slot *connSlot) error {
	if err := writeFields(slot.conn, cmdVersion, protocolVersion); err != nil {
		return fmt.Errorf("locks/client: send version: %w", err)
	}
	fields, err := slot.reader.readFields()
	if err != nil {
		return fmt.Errorf("locks/client: read version: %w", err)
	}
	if len(fields) < 3 || fields[0] != cmdVersion || fields[1] != protocolVersion || fields[2] != respOK {
		return fmt.Errorf("locks/client: handshake mismatch %v: %w", fields, ErrProtocol)
	}
	slot.gen = ""
	if len(fields) > 3 {
		slot.gen = fields[3]
	}
	c.observeGeneration(slot.gen)
	return nil
}

// observeGeneration notes the generation a handshake named. Another one than
// before means the service restarted with fresh state: every hold granted under
// the old one ends now, not at its next renew (#2425).
func (c *Client) observeGeneration(gen string) {
	if gen == "" {
		return
	}
	c.genMu.Lock()
	defer c.genMu.Unlock()
	switch {
	case c.gen == "":
		c.gen, c.genDone = gen, make(chan struct{})
	case c.gen != gen:
		slog.Warn("locks/client: the lock service restarted with fresh state; holds granted before end now",
			"from", c.gen, "to", gen)
		close(c.genDone)
		c.gen, c.genDone = gen, make(chan struct{})
	}
}

// lostSince is closed once the service names a generation other than gen: at
// once when it already has, never for a grant from a service that names none.
func (c *Client) lostSince(gen string) <-chan struct{} {
	if gen == "" {
		return nil
	}
	c.genMu.Lock()
	defer c.genMu.Unlock()
	if c.gen != gen {
		lost := make(chan struct{})
		close(lost)
		return lost
	}
	return c.genDone
}

// ensureConnected opens (or reopens) the connection for a pool slot.
// Caller holds exclusive access to the slot (taken from the idle channel).
func (c *Client) ensureConnected(ctx context.Context, slot *connSlot) error {
	return c.ensureConnectedIn(ctx, slot, "control")
}

// WaitConnections reports how many kept connections the waiting pool holds.
// Test-facing: the ceiling is a property, and a number is how it is asserted.
func (c *Client) WaitConnections() int {
	c.waitMu.Lock()
	defer c.waitMu.Unlock()
	n := 0
	for _, slot := range c.waitFree {
		if slot.conn != nil {
			n++
		}
	}
	return n
}

// sweepWaitPool closes kept connections nobody has used for waitIdleTimeout.
func (c *Client) sweepWaitPool() {
	t := time.NewTicker(waitIdleTimeout / 2)
	defer t.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-t.C:
			c.waitMu.Lock()
			kept := c.waitFree[:0]
			for _, slot := range c.waitFree {
				if slot.conn != nil && time.Since(slot.idleSince) > waitIdleTimeout {
					_ = slot.conn.Close()
					slot.conn, slot.reader = nil, nil
				}
				kept = append(kept, slot)
			}
			c.waitFree = kept
			c.waitMu.Unlock()
		}
	}
}

// takeWaitSlot admits one waiting call and gives it a connection to use: the
// most recently returned one, which is the one most likely still open.
func (c *Client) takeWaitSlot(ctx context.Context) (*connSlot, error) {
	select {
	case <-c.closed:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, waitFailure(ctx.Err())
	case c.waitSem <- struct{}{}:
	}
	c.waitMu.Lock()
	defer c.waitMu.Unlock()
	if n := len(c.waitFree); n > 0 {
		slot := c.waitFree[n-1]
		c.waitFree = c.waitFree[:n-1]
		if slot.conn != nil && time.Since(slot.idleSince) > waitIdleTimeout {
			_ = slot.conn.Close()
			slot.conn, slot.reader = nil, nil
		}
		return slot, nil
	}
	return &connSlot{}, nil
}

// putWaitSlot returns a slot. A connection whose exchange did not finish is
// not returned: the server may still write the answer the caller walked away
// from into it.
func (c *Client) putWaitSlot(slot *connSlot, reusable bool) {
	if !reusable && slot.conn != nil {
		_ = slot.conn.Close()
		slot.conn, slot.reader = nil, nil
	}
	slot.idleSince = time.Now()
	c.waitMu.Lock()
	c.waitFree = append(c.waitFree, slot)
	c.waitMu.Unlock()
	<-c.waitSem
}

// ensureConnectedIn connects a slot of the named pool, counting the dial: a
// connection kept is a name resolved once, and the counter is what says so.
func (c *Client) ensureConnectedIn(ctx context.Context, slot *connSlot, pool string) error {
	if slot.conn != nil {
		return nil
	}
	clientDials.WithLabelValues(pool).Inc()
	conn, err := c.dial(ctx)
	if err != nil {
		return err
	}
	slot.conn = conn
	slot.reader = newReader(conn)
	if err := c.handshakeSlot(slot); err != nil {
		_ = conn.Close()
		slot.conn = nil
		slot.reader = nil
		return err
	}
	return nil
}

// reconnectSlot drops the current conn and opens a new one.
// Caller holds exclusive access to the slot.
func (c *Client) reconnectSlot(ctx context.Context, slot *connSlot) error {
	if slot.conn != nil {
		_ = slot.conn.Close()
		slot.conn = nil
		slot.reader = nil
	}
	return c.ensureConnected(ctx, slot)
}

// roundtrip serializes a single command/response on one pool slot, reconnecting
// once on transient transport error. Retry is safe for every command: LOCK is
// the only mutating call and lock IDs are generated client-side, so a retry the
// server already saw cannot collide.
func (c *Client) roundtrip(ctx context.Context, cmd ...string) ([]string, error) {
	fields, _, err := c.roundtripGen(ctx, cmd...)
	return fields, err
}

// roundtripGen is roundtrip that also names the generation of the connection
// the answer came on.
func (c *Client) roundtripGen(ctx context.Context, cmd ...string) ([]string, string, error) {
	select {
	case <-c.closed:
		return nil, "", ErrClosed
	default:
	}

	// Take an idle slot, timed apart from the exchange: both sit inside one Lock,
	// where neither the attempt counter nor the server sees them (#1650).
	waited := time.Now()
	var slot *connSlot
	select {
	case <-c.closed:
		return nil, "", ErrClosed
	case <-ctx.Done():
		return nil, "", waitFailure(ctx.Err())
	case slot = <-c.idle:
	}
	clientPart.WithLabelValues("slot").Observe(time.Since(waited).Seconds())
	exchange := time.Now()
	defer func() {
		clientPart.WithLabelValues("roundtrip").Observe(time.Since(exchange).Seconds())
		c.idle <- slot
	}()

	if err := c.ensureConnected(ctx, slot); err != nil {
		return nil, "", fmt.Errorf("locks/client: connect: %w: %w", ErrUnavailable, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		// The connection is captured, not re-read at return: a failed
		// reconnectSlot below clears slot.conn, and a deferred read of the
		// field would then dereference nil -- which is a panic on the path
		// that runs when the lock service goes away mid-connection, i.e.
		// exactly when it must not (#1336).
		conn := slot.conn
		_ = conn.SetDeadline(deadline)
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}
	if err := writeFields(slot.conn, cmd...); err != nil {
		if isTransport(err) {
			if rerr := c.reconnectSlot(ctx, slot); rerr == nil {
				if err = writeFields(slot.conn, cmd...); err == nil {
					f, rerr := slot.reader.readFields()
					return f, slot.gen, rerr
				}
			}
		}
		return nil, "", fmt.Errorf("locks/client: write: %w: %w", ErrUnavailable, err)
	}
	fields, err := slot.reader.readFields()
	if err != nil {
		if isTransport(err) {
			if rerr := c.reconnectSlot(ctx, slot); rerr == nil {
				if err = writeFields(slot.conn, cmd...); err == nil {
					f, rerr := slot.reader.readFields()
					return f, slot.gen, rerr
				}
			}
		}
		return nil, "", fmt.Errorf("locks/client: read: %w: %w", ErrUnavailable, err)
	}
	return fields, slot.gen, nil
}

// waitFailure marks a deadline that elapsed while waiting on the lock service
// as unavailability, so a protocol above can say "try again" rather than "this
// server is broken".
//
// Only a DEADLINE, never a cancellation. A cancelled context is the caller
// giving up -- a client that disconnected, a request abandoned -- and calling
// that a service outage would report our own callers' departures as failures of
// yarilo-locks. The deadlines that reach here are internal ones (the lock
// acquisition budget), which is exactly the case the mark is for: a Service
// with no endpoints blackholes rather than refusing, so the failure arrives as
// a timeout with nothing else to recognise it by.
func waitFailure(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return err
}

func isTransport(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var nerr net.Error
	return errors.As(err, &nerr)
}

// Lock implements Locker.
func (c *Client) Lock(ctx context.Context, resource, owner string, ttl time.Duration) (Lock, error) {
	return c.lock(ctx, resource, owner, ttl, nil)
}

// LockEmit is Lock with ev published first, in the same request: the event
// goes out whatever the lock answers, ErrBusy included (#2787).
func (c *Client) LockEmit(ctx context.Context, resource, owner string, ttl time.Duration, ev Event) (Lock, error) {
	return c.lock(ctx, resource, owner, ttl, &ev)
}

func (c *Client) lock(ctx context.Context, resource, owner string, ttl time.Duration, ev *Event) (Lock, error) {
	owner = CheckOwner(owner)
	ttlStr, err := formatTTL(ttl)
	if err != nil {
		return Lock{}, err
	}
	cmd := []string{cmdLock, resource, owner, ttlStr, CheckSite(ctx)}
	if ev != nil {
		cmd = append(cmd, ev.Resource, string(ev.Type), ev.Payload)
		cmd[0] = cmdLockEmit
	}
	expires := time.Now().Add(ttl)
	resp, gen, err := c.roundtripGen(ctx, cmd...)
	if err != nil {
		return Lock{}, err
	}
	if len(resp) == 0 {
		return Lock{}, fmt.Errorf("locks/client: empty lock response: %w", ErrProtocol)
	}
	switch resp[0] {
	case respOK:
		if len(resp) != 2 {
			return Lock{}, fmt.Errorf("locks/client: malformed OK response: %w", ErrProtocol)
		}
		c.recordHold(resource, resp[1], HoldExclusive)
		return Lock{ID: resp[1], Resource: resource, Owner: owner, ExpiresAt: expires, Generation: gen}, nil
	case respBusy:
		return parseBusy(resp).busyLock(resource), ErrBusy
	case respError:
		return Lock{}, serverError("locks/client: server error", resp)
	}
	return Lock{}, fmt.Errorf("locks/client: unexpected response %v: %w", resp, ErrProtocol)
}

// LockShared implements Locker.
func (c *Client) LockShared(ctx context.Context, resource, owner string, ttl time.Duration) (Lock, error) {
	owner = CheckOwner(owner)
	ttlStr, err := formatTTL(ttl)
	if err != nil {
		return Lock{}, err
	}
	expires := time.Now().Add(ttl)
	resp, gen, err := c.roundtripGen(ctx, cmdLockShared, resource, owner, ttlStr, CheckSite(ctx))
	if err != nil {
		return Lock{}, err
	}
	if len(resp) == 0 {
		return Lock{}, fmt.Errorf("locks/client: empty lock-shared response: %w", ErrProtocol)
	}
	switch resp[0] {
	case respOK:
		if len(resp) != 2 {
			return Lock{}, fmt.Errorf("locks/client: malformed OK response: %w", ErrProtocol)
		}
		c.recordHold(resource, resp[1], HoldShared)
		return Lock{ID: resp[1], Resource: resource, Owner: owner, ExpiresAt: expires, Generation: gen}, nil
	case respBusy:
		return parseBusy(resp).busyLock(resource), ErrBusy
	case respError:
		return Lock{}, serverError("locks/client: server error", resp)
	}
	return Lock{}, fmt.Errorf("locks/client: unexpected response %v: %w", resp, ErrProtocol)
}

// Unlock implements Locker. The caller's hold is forgotten whatever the
// server answers: a release that fails is still given up, and the server ends
// the lock by its TTL (#2509).
func (c *Client) Unlock(ctx context.Context, lockID string) error {
	return c.unlock(ctx, lockID, nil)
}

// UnlockEmit is Unlock with ev published after the release, in the same
// request; it goes out even when the lock had expired (#2787).
func (c *Client) UnlockEmit(ctx context.Context, lockID string, ev Event) error {
	return c.unlock(ctx, lockID, &ev)
}

func (c *Client) unlock(ctx context.Context, lockID string, ev *Event) error {
	c.dropHoldByID(lockID)
	cmd := []string{cmdUnlock, lockID}
	if ev != nil {
		cmd = []string{cmdUnlockEmit, lockID, ev.Resource, string(ev.Type), ev.Payload}
	}
	resp, err := c.roundtrip(ctx, cmd...)
	if err != nil {
		return err
	}
	if len(resp) == 0 {
		return fmt.Errorf("locks/client: empty unlock response: %w", ErrProtocol)
	}
	switch resp[0] {
	case respOK:
		return nil
	case respNotFound:
		return ErrNotFound
	case respError:
		return serverError("locks/client: server error", resp)
	}
	return fmt.Errorf("locks/client: unexpected response %v: %w", resp, ErrProtocol)
}

// HoldsResource implements Locker. Answers only for the calling goroutine;
// concurrent goroutines on the same client see no hold and go through Acquire.
func (c *Client) HoldsResource(resource string) (HoldMode, bool) {
	gid := goID()
	c.holdsMu.RLock()
	defer c.holdsMu.RUnlock()
	if m, ok := c.holds[gid]; ok {
		if h, has := m[resource]; has {
			return h.mode, true
		}
	}
	return HoldNone, false
}

// hold is one resource this goroutine holds, and how.
type hold struct {
	id   string
	mode HoldMode
}

func (c *Client) recordHold(resource, lockID string, mode HoldMode) {
	gid := goID()
	c.holdsMu.Lock()
	defer c.holdsMu.Unlock()
	if c.holds[gid] == nil {
		c.holds[gid] = make(map[string]hold)
	}
	c.holds[gid][resource] = hold{id: lockID, mode: mode}
	c.holders[lockID] = gid
}

// holderOf is the goroutine lockID was granted to, false for a lock this
// client does not track.
func (c *Client) holderOf(lockID string) (uint64, bool) {
	c.holdsMu.RLock()
	defer c.holdsMu.RUnlock()
	gid, ok := c.holders[lockID]
	return gid, ok
}

// dropHoldByID removes the resource→ID entry matching lockID from the
// goroutine it was granted to. No-op if the ID was not tracked.
func (c *Client) dropHoldByID(lockID string) {
	c.holdsMu.Lock()
	defer c.holdsMu.Unlock()
	gid, ok := c.holders[lockID]
	if !ok {
		return
	}
	delete(c.holders, lockID)
	m, ok := c.holds[gid]
	if !ok {
		return
	}
	for resource, h := range m {
		if h.id == lockID {
			delete(m, resource)
			if len(m) == 0 {
				delete(c.holds, gid)
			}
			return
		}
	}
}

// goIDReads counts goID calls, for the test that Check without a lost hold
// does not read the goroutine.
var goIDReads atomic.Int64

// goID returns the current goroutine's ID by parsing the runtime.Stack header.
// Used to track lock ownership per goroutine so the HoldsResource re-entrancy
// short-circuit applies only to the goroutine that took the lock.
func goID() uint64 {
	goIDReads.Add(1)
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	// Header is "goroutine 12345 [...]"; skip "goroutine ".
	if n < 10 {
		return 0
	}
	var id uint64
	for _, b := range buf[10:n] {
		if b < '0' || b > '9' {
			break
		}
		id = id*10 + uint64(b-'0')
	}
	return id
}

// Renew implements Locker.
func (c *Client) Renew(ctx context.Context, lockID string, ttl time.Duration) error {
	ttlStr, err := formatTTL(ttl)
	if err != nil {
		return err
	}
	resp, err := c.roundtrip(ctx, cmdRenew, lockID, ttlStr)
	if err != nil {
		return err
	}
	if len(resp) == 0 {
		return fmt.Errorf("locks/client: empty renew response: %w", ErrProtocol)
	}
	switch resp[0] {
	case respOK:
		return nil
	case respExpired:
		return ErrExpired
	case respError:
		return serverError("locks/client: server error", resp)
	}
	return fmt.Errorf("locks/client: unexpected response %v: %w", resp, ErrProtocol)
}

// Emit implements Locker.
func (c *Client) Emit(ctx context.Context, resource string, t EventType, payload string) error {
	resp, err := c.roundtrip(ctx, cmdEmit, resource, string(t), payload)
	if err != nil {
		return err
	}
	if len(resp) == 0 || resp[0] != respOK {
		return fmt.Errorf("locks/client: unexpected emit response %v: %w", resp, ErrProtocol)
	}
	return nil
}

// serverError is the error for an ERROR reply. The server answers "internal"
// only when its store failed, which leaves the lock service unable to hold any
// state: unavailable, as a dropped connection is, and not a fault of this
// request (#2503).
func serverError(prefix string, resp []string) error {
	reason := strings.Join(resp[1:], " ")
	if len(resp) > 1 && resp[1] == "internal" {
		return fmt.Errorf("%s: %s: %w", prefix, reason, ErrUnavailable)
	}
	return fmt.Errorf("%s: %s", prefix, reason)
}

// IncrementCounter implements Locker. Atomically adds delta to the counter at
// key and returns the post-increment value.
func (c *Client) IncrementCounter(ctx context.Context, key string, delta int64) (int64, error) {
	resp, err := c.roundtrip(ctx, cmdCounterInc, key, strconv.FormatInt(delta, 10))
	if err != nil {
		return 0, err
	}
	if len(resp) < 2 || resp[0] != respOK {
		if len(resp) > 0 && resp[0] == respError {
			return 0, serverError("locks/client: counter inc", resp)
		}
		return 0, fmt.Errorf("locks/client: unexpected counter response %v: %w", resp, ErrProtocol)
	}
	v, err := strconv.ParseInt(resp[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("locks/client: parse counter value %q: %w", resp[1], err)
	}
	return v, nil
}

// Subscribe implements Locker. Opens a dedicated connection for the
// subscription so it does not consume a pool slot. The returned channel
// is closed when ctx is cancelled, the conn drops, or the server closes.
func (c *Client) Subscribe(ctx context.Context, resource string) (<-chan Event, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	if err := writeFields(conn, cmdVersion, protocolVersion); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("locks/client: subscribe handshake: %w", err)
	}
	rd := newReader(conn)
	hs, err := rd.readFields()
	if err != nil || len(hs) < 3 || hs[2] != respOK {
		_ = conn.Close()
		return nil, fmt.Errorf("locks/client: subscribe handshake failed: %w", ErrProtocol)
	}
	if len(hs) > 3 {
		c.observeGeneration(hs[3])
	}
	if err := writeFields(conn, cmdSubscribe, resource); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("locks/client: subscribe send: %w", err)
	}
	ack, err := rd.readFields()
	if err != nil || len(ack) == 0 || ack[0] != respOK {
		_ = conn.Close()
		return nil, fmt.Errorf("locks/client: subscribe not accepted: %w", ErrProtocol)
	}
	out := make(chan Event, 32)
	go func() {
		defer close(out)
		defer func() { _ = conn.Close() }()
		go func() {
			<-ctx.Done()
			_ = conn.Close()
		}()
		for {
			fields, err := rd.readFields()
			if err != nil {
				return
			}
			if len(fields) < 4 || fields[0] != respEvent {
				continue
			}
			select {
			case out <- Event{Resource: fields[1], Type: EventType(fields[2]), Payload: fields[3]}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// Close implements Locker. Idempotent. Closes all pool connections.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
		// Drain and close all pool slots. Slots that are mid-roundtrip will
		// be returned to the channel after the goroutine detects the closed
		// channel; we only close the ones already idle.
		for i := 0; i < c.poolSize; i++ {
			select {
			case slot := <-c.idle:
				if slot.conn != nil {
					_ = slot.conn.Close()
				}
			default:
				// slot is in-use; its connection will be abandoned when the
				// goroutine returns it after noticing c.closed.
			}
		}
		// The waiting pool the same way: its connections are kept, so closing
		// the client has to close them too.
		c.waitMu.Lock()
		for _, slot := range c.waitFree {
			if slot.conn != nil {
				_ = slot.conn.Close()
			}
		}
		c.waitFree = nil
		c.waitMu.Unlock()
	})
	return nil
}

// Acquire is Lock with blocking semantics: the wait happens in the backend, in
// arrival order, and falls back to the polling loop below (#1821).
func Acquire(ctx context.Context, l Locker, resource, owner string, ttl time.Duration) (Lock, error) {
	return acquireWithin(ctx, l, resource, owner, ttl, 0)
}

// acquireWithin is Acquire with the caller's own wait limit, 0 for none. The
// limit is not a deadline on ctx: one would cut the exchange before the
// server's refusal, which names the holder, arrives (#3092).
func acquireWithin(ctx context.Context, l Locker, resource, owner string, ttl, waitLimit time.Duration) (Lock, error) {
	owner = CheckOwner(owner)
	_ = CheckSite(ctx)
	if lock, err, queued := acquireQueued(ctx, l, resource, owner, ttl, false, waitLimit, waitFailure); queued {
		return lock, err
	}
	if waitLimit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, waitLimit)
		defer cancel()
	}
	return acquireBlocking(ctx, resource, waitFailure, func() (Lock, error) {
		return l.Lock(ctx, resource, owner, ttl)
	})
}

// acquireQueued runs the queued acquisition when both the Locker and the server
// support it. queued is false when the caller must fall back to polling.
func acquireQueued(ctx context.Context, l Locker, resource, owner string, ttl time.Duration, shared bool, waitLimit time.Duration, wrapWaitErr func(error) error) (Lock, error, bool) {
	w, ok := l.(waitingLocker)
	if !ok {
		return Lock{}, nil, false
	}
	// The default is for a caller with no limit and no deadline; one that names
	// either waits that long, past the default if it says so.
	limit := waitLimit
	if deadline, has := ctx.Deadline(); has {
		if remaining := time.Until(deadline); limit == 0 || remaining < limit {
			limit = remaining
		}
	} else if limit == 0 {
		limit = defaultWaitLimit
	}
	if limit <= 0 {
		return Lock{}, wrapWaitErr(context.DeadlineExceeded), true
	}
	class := resourceClass(resource)
	started := time.Now()
	lock, err := w.LockWaiting(ctx, resource, owner, ttl, limit, shared)
	clientAcquireAttempts.WithLabelValues(class).Observe(1)
	clientAcquireWait.WithLabelValues(class).Observe(time.Since(started).Seconds())
	if errors.Is(err, ErrBusy) {
		clientGaveUp.WithLabelValues(class, attemptBucket(1)).Inc()
		return Lock{}, wrapWaitErr(&BusyError{Resource: resource, Wait: limit, Holder: lock.holder()}), true
	}
	return lock, err, true
}

// waitingLocker is a Locker whose server answers when the lock is the caller's.
type waitingLocker interface {
	LockWaiting(ctx context.Context, resource, owner string, ttl, limit time.Duration, shared bool) (Lock, error)
}

// defaultWaitLimit caps how long the server may hold one request open. Callers
// carry their own deadline; this is the ceiling for one that carries none.
const defaultWaitLimit = 30 * time.Second

// AcquireShared is LockShared with blocking semantics, mirroring Acquire. Use
// it for read-path callers that must block only against an in-flight exclusive
// writer, not against other concurrent readers.
//
// A cancelled wait comes back unwrapped here and wrapped in Acquire: the two
// have always differed, and this is not the change that makes them agree.
func AcquireShared(ctx context.Context, l Locker, resource, owner string, ttl time.Duration) (Lock, error) {
	owner = CheckOwner(owner)
	_ = CheckSite(ctx)
	if lock, err, queued := acquireQueued(ctx, l, resource, owner, ttl, true, 0, func(err error) error { return err }); queued {
		return lock, err
	}
	return acquireBlocking(ctx, resource, func(err error) error { return err }, func() (Lock, error) {
		return l.LockShared(ctx, resource, owner, ttl)
	})
}

// acquireBlocking is the retry loop both blocking acquisitions run, and the one
// place a contender's whole wait is visible. The counters beside it measure the
// wait per acquisition rather than per attempt: a contender that lost eight
// draws in a row is one slow acquisition, and eight rows of a per-attempt
// histogram say nothing about it (#1640).
func acquireBlocking(ctx context.Context, resource string, wrapWaitErr func(error) error, try func() (Lock, error)) (Lock, error) {
	class := resourceClass(resource)
	started := time.Now()
	attempts := 0
	backoff := time.Millisecond
	const maxBackoff = 100 * time.Millisecond
	for {
		attempts++
		lock, err := try()
		if err == nil {
			clientAcquireAttempts.WithLabelValues(class).Observe(float64(attempts))
			clientAcquireWait.WithLabelValues(class).Observe(time.Since(started).Seconds())
			return lock, nil
		}
		if !errors.Is(err, ErrBusy) {
			return Lock{}, err
		}
		clientBusyRetries.WithLabelValues(class).Inc()
		// Jitter by ±25% so concurrent retriers do not synchronise.
		jitter := time.Duration(int64(backoff) / 4)
		wait := backoff - jitter + time.Duration(time.Now().UnixNano()%int64(2*jitter+1))
		select {
		case <-ctx.Done():
			clientGaveUp.WithLabelValues(class, attemptBucket(attempts)).Inc()
			clientAcquireWait.WithLabelValues(class).Observe(time.Since(started).Seconds())
			return Lock{}, wrapWaitErr(ctx.Err())
		case <-time.After(wait):
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// WithLock acquires a lock on resource, starts a background renew loop, runs
// fn while the lock is held, and releases on exit. The renew cadence should
// be a small fraction of ttl (typically ttl/3).
//
// ctx's deadline bounds the wait for the lock and nothing after it, so a
// caller cannot hand the hold a deadline meant for the wait (#2835): the
// renewals run on ctx's values alone, and fn's context drops the deadline.
// A cancellation of ctx still reaches fn, as a job that is stopped must stop;
// the hold ends when fn returns or the lock is lost.
//
// fn receives a context that is cancelled if renewal fails - callers must
// honour the context and abort partially-completed writes when it fires.
//
// Errors from Lock or Unlock propagate as-is. Errors from fn are returned
// after the lock is released. Errors from Renew abort fn (via context) and
// surface as the function's return value.
func WithLock(ctx context.Context, l Locker, resource, owner string, ttl, renewEvery time.Duration, fn func(context.Context) error) error {
	return withLock(ctx, l, resource, owner, ttl, renewEvery, 0, fn)
}

// WithLockWaiting is WithLock for a caller that queues instead of giving up.
// waitLimit bounds the queueing only, as ctx does.
func WithLockWaiting(ctx context.Context, l Locker, resource, owner string, ttl, renewEvery, waitLimit time.Duration, fn func(context.Context) error) error {
	return withLock(ctx, l, resource, owner, ttl, renewEvery, waitLimit, fn)
}

// EventCarrier is a Locker whose lock and release requests can carry an event
// (#2787); the lock service's Client is one.
type EventCarrier interface {
	LockEmit(ctx context.Context, resource, owner string, ttl time.Duration, ev Event) (Lock, error)
	UnlockEmit(ctx context.Context, lockID string, ev Event) error
}

var _ EventCarrier = (*Client)(nil)

// WithLockEvents is WithLock carrying events: before, when not nil, is
// published ahead of the lock in the same request, whatever the lock answers;
// after, called once fn has run, names the event the release carries, or nil.
// A Locker that is not an EventCarrier sends them as requests of their own,
// in the same order.
func WithLockEvents(ctx context.Context, l Locker, resource, owner string, ttl, renewEvery time.Duration, before *Event, after func() *Event, fn func(context.Context) error) error {
	return withLockEvents(ctx, l, resource, owner, ttl, renewEvery, 0, before, after, fn)
}

// WithLockWaitingEvents is WithLockWaiting whose release carries after's event.
func WithLockWaitingEvents(ctx context.Context, l Locker, resource, owner string, ttl, renewEvery, waitLimit time.Duration, after func() *Event, fn func(context.Context) error) error {
	return withLockEvents(ctx, l, resource, owner, ttl, renewEvery, waitLimit, nil, after, fn)
}

func withLock(ctx context.Context, l Locker, resource, owner string, ttl, renewEvery, waitLimit time.Duration, fn func(context.Context) error) error {
	return withLockEvents(ctx, l, resource, owner, ttl, renewEvery, waitLimit, nil, nil, fn)
}

func withLockEvents(ctx context.Context, l Locker, resource, owner string, ttl, renewEvery, waitLimit time.Duration, before *Event, after func() *Event, fn func(context.Context) error) error {
	if renewEvery <= 0 || renewEvery >= ttl {
		return fmt.Errorf("locks/withlock: renewEvery %v must be in (0, ttl=%v)", renewEvery, ttl)
	}
	owner = CheckOwner(owner)
	_ = CheckSite(ctx)
	var lock Lock
	var err error
	carrier, carries := l.(EventCarrier)
	if before != nil && (waitLimit > 0 || !carries) {
		_ = l.Emit(ctx, before.Resource, before.Type, before.Payload)
		before = nil
	}
	switch {
	case waitLimit > 0:
		lock, err = acquireWithin(ctx, l, resource, owner, ttl, waitLimit)
	case before != nil:
		lock, err = carrier.LockEmit(ctx, resource, owner, ttl, *before)
	default:
		lock, err = l.Lock(ctx, resource, owner, ttl)
	}
	if err != nil {
		return err
	}
	// The hold renews on ctx's values, never its deadline (#2835).
	h := startHold(ctx, l, lock, resource, ttl, renewEvery)
	// A caller that cancels stops fn; a deadline that passes does not. With no
	// deadline fn's context is the caller's child, so a cancel reaches it at once (#3074).
	var workCtx context.Context
	var cancel context.CancelFunc
	if _, has := ctx.Deadline(); !has {
		workCtx, cancel = context.WithCancel(ctx)
	} else {
		workCtx, cancel = context.WithCancel(context.WithoutCancel(ctx))
		stopOnCancel := context.AfterFunc(ctx, func() {
			if errors.Is(ctx.Err(), context.Canceled) {
				cancel()
			}
		})
		defer stopOnCancel()
	}
	defer cancel()
	stopOnLost := context.AfterFunc(lostContext(h), cancel)
	defer stopOnLost()
	fnErr := fn(workCtx)
	h.stopRenewing()
	// Try to release; ignore NotFound (TTL already reclaimed).
	releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	var ev *Event
	if after != nil {
		ev = after()
	}
	switch {
	case ev != nil && carries:
		_ = carrier.UnlockEmit(releaseCtx, lock.ID, *ev)
	case ev != nil:
		_ = l.Unlock(releaseCtx, lock.ID)
		_ = l.Emit(releaseCtx, ev.Resource, ev.Type, ev.Payload)
	default:
		_ = l.Unlock(releaseCtx, lock.ID)
	}
	releaseCancel()
	if err := h.lostErr(); err != nil {
		return err
	}
	return fnErr
}

// NewClientWaiting is NewClient with a bounded wait for the service to come up.
//
// A component starting before yarilo-locks gets "connection refused", which is
// not the same failure as a wrong endpoint: pod start order is not guaranteed
// and the lock service is a separate deployment, so "not up yet" is the
// ordinary case. Exiting on it costs a restart, and spends the RESTARTS counter
// every rollout window is judged by -- a counter is only useful while it reads
// zero (#1350).
//
// Bounded rather than infinite, deliberately: a genuinely misconfigured
// endpoint has to keep failing loudly rather than retry for ever inside a pod
// that looks healthy. wait <= 0 makes this exactly NewClient.
func NewClientWaiting(ctx context.Context, dial Dialer, wait time.Duration, opts ...ClientOption) (*Client, error) {
	c, err := NewClient(ctx, dial, opts...)
	if err == nil || wait <= 0 {
		return c, err
	}
	deadline := time.Now().Add(wait)
	// Said once, at the start of waiting: a line per attempt would bury the
	// startup log of every pod that comes up a second early.
	slog.Warn("locks: service not reachable yet, waiting", "wait", wait, "err", err)
	for delay := 100 * time.Millisecond; ; {
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("locks/client: not reachable after %s: %w", wait, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		if delay < 2*time.Second {
			delay *= 2
		}
		c, err = NewClient(ctx, dial, opts...)
		if err == nil {
			slog.Info("locks: service reachable, continuing startup")
			return c, nil
		}
	}
}
