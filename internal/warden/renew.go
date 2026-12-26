package warden

import (
	"sync"
	"time"
)

// Renewal keeps one registered session alive while its connection lives
// (#2820). The first renewal comes one third of the session TTL after the
// start, so a session that ends sooner costs only a timer.
//
// When the warden no longer knows the session (it was down for longer than the
// TTL and the record expired), the session is registered again under the same
// id. The connection is still open, so leaving it out would let it escape the
// user's limit for the rest of its life. A registration the limit refuses
// leaves the connection open and uncounted: closing a connection that was
// admitted is not the warden's call to make.
type Renewal struct {
	interval   time.Duration
	beat       func() (known bool, err error)
	reregister func() error

	mu      sync.Mutex // held for a whole renewal, so Stop waits it out
	stopped bool
	timer   *time.Timer
}

// Renew starts renewing a session registered with a warden whose session TTL
// is ttl. beat sends one HEARTBEAT; reregister sends the CONNECT again. A TTL
// the warden did not name renews nothing.
func Renew(ttl time.Duration, beat func() (bool, error), reregister func() error) *Renewal {
	r := &Renewal{interval: ttl / 3, beat: beat, reregister: reregister}
	if r.interval <= 0 {
		renewals.WithLabelValues("no_ttl").Inc()
		return nil
	}
	r.mu.Lock()
	r.timer = time.AfterFunc(r.interval, r.tick)
	r.mu.Unlock()
	return r
}

func (r *Renewal) tick() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	known, err := r.beat()
	switch {
	case err != nil:
		renewals.WithLabelValues("error").Inc()
	case known:
		renewals.WithLabelValues("ok").Inc()
	case r.reregister() == nil:
		renewals.WithLabelValues("reregistered").Inc()
	default:
		renewals.WithLabelValues("reregister_failed").Inc()
	}
	r.timer.Reset(r.interval)
}

// Stop ends the renewal. When it returns no renewal is running and none will
// start, so the caller's DISCONNECT is the last word on the session. Safe on a
// nil Renewal and more than once.
func (r *Renewal) Stop() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	r.timer.Stop()
}
