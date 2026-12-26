package locks

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// LockWaiting is answered when the lock is ours. On a connection of its own: a
// held-open request in the pool would starve the UNLOCK that ends its wait.
func (c *Client) LockWaiting(ctx context.Context, resource, owner string, ttl, limit time.Duration, shared bool) (Lock, error) {
	owner = CheckOwner(owner)
	ttlStr, err := formatTTL(ttl)
	if err != nil {
		return Lock{}, err
	}
	waitStr, err := formatTTL(limit)
	if err != nil {
		return Lock{}, err
	}
	cmd := cmdLockWait
	if shared {
		cmd = cmdLockSharedWait
	}
	expires := time.Now().Add(ttl)

	started := time.Now()
	resp, addr, gen, err := c.soloExchange(ctx, limit, cmd, resource, owner, ttlStr, CheckSite(ctx), waitStr)
	if err != nil {
		// One shape for one event: a read timeout and a cut connection are
		// both "the limit ran out", and callers classify on this.
		if time.Since(started) >= limit || ctx.Err() != nil {
			return Lock{Resource: resource, Owner: owner}, ErrBusy
		}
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
		c.recordHold(resource, resp[1], holdKind(shared))
		return Lock{ID: resp[1], Resource: resource, Owner: owner, ExpiresAt: expires, Generation: gen}, nil
	case respBusy:
		current, site := "", SiteUnknown
		if len(resp) > 1 {
			current = resp[1]
		}
		if len(resp) > 2 && resp[2] != "" {
			site = resp[2]
		}
		return Lock{Resource: resource, Owner: current, Site: site}, ErrBusy
	case respError:
		if len(resp) > 1 && resp[1] == "unknown_command" {
			// Loudly, not by polling: server and client ship in one image, so a
			// server that cannot queue is a rollout that did not finish (#1823).
			return Lock{}, fmt.Errorf("locks/client: server %s does not queue waiters: %w", addr, ErrProtocol)
		}
		return Lock{}, serverError("locks/client: server error", resp)
	}
	return Lock{}, fmt.Errorf("locks/client: unexpected response %v: %w", resp, ErrProtocol)
}

func holdKind(shared bool) HoldMode {
	if shared {
		return HoldShared
	}
	return HoldExclusive
}

// waitTransportError classifies a waiting exchange that broke off. The
// connection dropping or the deadline passing is the lock service being
// unavailable, as on the control pool; the caller's own context ending is not,
// and keeps its meaning as waitFailure gives it (#2503).
func waitTransportError(ctx context.Context, op string, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("locks/client: %s: %w", op, waitFailure(cerr))
	}
	return fmt.Errorf("locks/client: %s: %w: %w", op, ErrUnavailable, err)
}

// soloExchange runs one waiting command on a connection from the waiting pool,
// with a deadline covering the wait the server is allowed to hold it open for.
//
// A waiting call cannot share the control pool: the server may hold the request
// open for the whole wait, and a control slot held that long would starve every
// ordinary round trip. It does not need a new connection either -- opening one
// per call meant resolving the service name per call, which was 376 s of a
// 928 s waiting profile (#1875). So: its own pool, kept connected.
// waitAnswered is a test seam between a waiting command's answer and the end
// of the exchange.
var waitAnswered = func() {}

func (c *Client) soloExchange(ctx context.Context, limit time.Duration, cmd ...string) ([]string, string, string, error) {
	slot, err := c.takeWaitSlot(ctx)
	if err != nil {
		return nil, "", "", err
	}
	ok := false
	defer func() { c.putWaitSlot(slot, ok) }()

	// A kept connection may have been closed since it was last used; a fresh
	// one cannot have been.
	kept := slot.conn != nil
	if cerr := c.ensureConnectedIn(ctx, slot, "wait"); cerr != nil {
		return nil, "", "", fmt.Errorf("locks/client: connect: %w: %w", ErrUnavailable, cerr)
	}
	conn, stop := c.armWait(ctx, slot, limit)
	// The context ending closes the connection; when it did, the answer read
	// first still counts, but the slot goes back without the connection.
	defer func() {
		if !stop() {
			ok = false
		}
	}()
	addr := conn.RemoteAddr().String()

	err = writeFields(conn, cmd...)
	if err != nil && kept && ctx.Err() == nil && isTransport(err) {
		// Nothing reached the server on a write that failed: send once more on
		// a new connection, as the control pool does.
		stop()
		_ = conn.Close()
		slot.conn, slot.reader = nil, nil
		if cerr := c.ensureConnectedIn(ctx, slot, "wait"); cerr != nil {
			return nil, addr, "", fmt.Errorf("locks/client: reconnect: %w: %w", ErrUnavailable, cerr)
		}
		conn, stop = c.armWait(ctx, slot, limit)
		addr = conn.RemoteAddr().String()
		err = writeFields(conn, cmd...)
	}
	if err != nil {
		return nil, addr, "", waitTransportError(ctx, "send", err)
	}
	resp, err := slot.reader.readFields()
	if err != nil {
		return nil, addr, "", waitTransportError(ctx, "read", err)
	}
	waitAnswered()
	_ = conn.SetDeadline(time.Time{})
	ok = true
	return resp, addr, slot.gen, nil
}

// armWait gives slot's connection the waiting deadline and closes it when ctx
// ends; the returned stop undoes the second, false when it already ran.
func (c *Client) armWait(ctx context.Context, slot *connSlot, limit time.Duration) (net.Conn, func() bool) {
	conn := slot.conn
	// The server may hold the request for the whole wait; the margin covers the
	// reply after the grant.
	until := time.Now().Add(limit + locktimes.Get().WaitDeadlineMargin)
	if deadline, dok := ctx.Deadline(); dok && deadline.Before(until) {
		until = deadline
	}
	_ = conn.SetDeadline(until)
	return conn, context.AfterFunc(ctx, func() { _ = conn.Close() })
}
