package protocol

import (
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
)

// unreachableHold is how long a backend that could not be reached is left
// alone (auth.cache.backend_unreachable_hold): its lookups go to the outage
// path, but for one per hold that is let through as the probe.
var unreachableHold atomic.Int64

// SetUnreachableHold sets how long a backend that could not be reached is held.
func SetUnreachableHold(d time.Duration) { unreachableHold.Store(int64(d)) }

func holdDuration() time.Duration { return time.Duration(unreachableHold.Load()) }

// errHeldUnreachable is the answer for a lookup skipped while its backend is
// held as unreachable.
var errHeldUnreachable = fmt.Errorf("%w: skipped, the backend did not answer a moment ago", ErrUnreachable)

// reachGate remembers whether one backend answers.
type reachGate struct {
	mu      sync.Mutex
	down    bool
	probeAt time.Time
}

// reachGates holds a gate per backend, keyed by the backend itself.
var reachGates sync.Map

// gateFor returns backend's gate; a backend that is not a pointer has none,
// since only a pointer is sure to be a usable key and the same backend each
// time.
func gateFor(backend any) *reachGate {
	if backend == nil || reflect.ValueOf(backend).Kind() != reflect.Pointer {
		return nil
	}
	g, _ := reachGates.LoadOrStore(backend, &reachGate{})
	return g.(*reachGate) //nolint:errcheck // the map only ever holds *reachGate
}

// admit reports whether a lookup should go to the backend: always while it
// answers, and while it is held only the first lookup after each hold, the
// probe.
func (g *reachGate) admit() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.down {
		return true
	}
	now := time.Now()
	if now.Before(g.probeAt) {
		return false
	}
	g.probeAt = now.Add(holdDuration())
	return true
}

// settle records what a lookup that went to the backend learned: no answer
// holds the backend, any answer, an error it gave included, ends the hold.
func (g *reachGate) settle(kind string, err error) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if IsUnreachable(err) {
		if !g.down {
			g.down = true
			g.probeAt = time.Now().Add(holdDuration())
			slog.Debug("auth: backend unreachable; lookups go to the outage path until it answers", "kind", kind, "err", err)
		}
		return
	}
	if g.down {
		g.down = false
		slog.Debug("auth: backend answers again", "kind", kind)
	}
}

// gated runs call unless backend is held as unreachable; then it counts the
// skip and returns errHeldUnreachable.
func gated[T any](kind string, backend any, call func() (T, error)) (T, error) {
	g := gateFor(backend)
	if !g.admit() {
		unreachableSkips.WithLabelValues(kind).Inc()
		var zero T
		return zero, errHeldUnreachable
	}
	v, err := call()
	g.settle(kind, err)
	return v, err
}
