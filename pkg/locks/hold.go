package locks

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Held is a lock being held: renewed in the background until Release, or
// until it is lost. Every hold in the tree is one (#2835): the lock is taken
// with the caller's deadline, which bounds the wait only, and renewed on the
// caller's values without that deadline, so a hold lives as long as its
// holder does and no longer than the lock does.
type Held struct {
	l        Locker
	lock     Lock
	resource string
	ttl      time.Duration
	every    time.Duration
	opened   time.Time
	// gid is the goroutine that took it, whose body Check speaks for.
	gid uint64
	// lostOpen marks a hold counted in openHolds.lostOpen; guarded by
	// openHolds.mu.
	lostOpen bool

	stop     chan struct{}
	done     chan struct{}
	lost     chan struct{}
	stopOnce sync.Once
	// pass is held by the renewer around everything one beat does, so a
	// release waits for a pass in flight and for nothing else.
	pass     sync.Mutex
	lostOnce sync.Once
	mu       sync.Mutex
	err      error
}

// Lost is closed once the hold is lost: the lock expired or the service
// that granted it restarted.
func (h *Held) Lost() <-chan struct{} { return h.lost }

// Err is why the hold was lost, nil while it holds.
func (h *Held) Err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

// Check is locks.Check for this hold alone, from any goroutine: for a hold
// that outlives the call that took it, as a cache window whose handle any
// goroutine writes through (#2835).
func (h *Held) Check() error {
	select {
	case <-h.lost:
		return fmt.Errorf("%w: %s: %v", ErrHoldLost, h.resource, h.Err())
	default:
		return nil
	}
}

// Release stops the renewals and releases the lock. It answers why the
// hold was lost before, nil when it held throughout.
func (h *Held) Release() error {
	h.stopRenewing()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = h.l.Unlock(ctx, h.lock.ID)
	return h.lostErr()
}

// stopRenewing ends the renewals and waits for one in flight, which lands
// before the release, or the service answers it expired and a finished pass
// reads as a lost hold (#2445). It does not wait for the renewer to exit: a
// pass that starts after stop is closed sees it and does nothing.
func (h *Held) stopRenewing() {
	h.stopOnce.Do(func() { close(h.stop) })
	h.pass.Lock()
	//nolint:staticcheck // SA2001: the lock is taken only to wait out a pass.
	h.pass.Unlock()
	openHolds.forget(h)
}

// begin starts a pass, false once the hold is being released.
func (h *Held) begin() bool {
	h.pass.Lock()
	select {
	case <-h.stop:
		h.pass.Unlock()
		return false
	default:
		return true
	}
}

func (h *Held) lostErr() error {
	if err := h.Err(); err != nil {
		return fmt.Errorf("locks/withlock: renew failed: %w", err)
	}
	return nil
}

func (h *Held) lose(err error, reason string) {
	h.lostOnce.Do(func() {
		h.mu.Lock()
		h.err = err
		h.mu.Unlock()
		// Counted before lost closes: a Check that sees the hold lost also
		// sees the count, so it does not take the fast path past it.
		openHolds.markLost(h)
		clientHoldsLost.WithLabelValues(resourceClass(h.resource), reason).Inc()
		close(h.lost)
	})
}

// startHold renews lock until stopRenewing or until it is lost. A renewal
// that fails is tried again at the next beat while the lock is still the
// holder's: the hold ends when the service answers that it expired, when the
// service that granted it restarted, or when a TTL has passed since the last
// renewal that went through (#2835).
func startHold(ctx context.Context, l Locker, lock Lock, resource string, ttl, every time.Duration) *Held {
	h := &Held{
		l: l, lock: lock, resource: resource, ttl: ttl, every: every, opened: time.Now(),
		stop: make(chan struct{}), done: make(chan struct{}), lost: make(chan struct{}),
	}
	// A service that restarted with fresh state grants the resource again at
	// once; the hold ends when the client learns it, not at the next renew.
	// The client read the taker's goroutine when it granted the lock; the
	// hold takes that one rather than unwinding the stack again.
	var restarted <-chan struct{}
	gid, known := uint64(0), false
	if c, ok := l.(*Client); ok {
		restarted = c.lostSince(lock.Generation)
		gid, known = c.holderOf(lock.ID)
	}
	if !known {
		gid = goID()
	}
	h.gid = gid
	holdCtx := context.WithoutCancel(ctx)
	openHolds.add(h)
	go h.renew(holdCtx, restarted)
	return h
}

func (h *Held) renew(holdCtx context.Context, restarted <-chan struct{}) {
	defer close(h.done)
	beat := time.NewTicker(h.every)
	defer beat.Stop()
	// The lock is the holder's until a TTL after the last renewal the service
	// took, counted from when that request went out.
	expiry := time.NewTimer(h.ttl)
	defer expiry.Stop()
	last := h.opened
	var lastErr error
	for {
		select {
		case <-h.stop:
			return
		case <-restarted:
			if h.begin() {
				h.lose(ErrLost, "generation")
				h.pass.Unlock()
			}
			return
		case <-expiry.C:
			if lastErr == nil {
				lastErr = ErrExpired
			}
			if h.begin() {
				h.lose(lastErr, "renew")
				h.pass.Unlock()
			}
			return
		case <-beat.C:
			left := h.ttl - time.Since(last)
			if left <= 0 {
				continue // the expiry fires
			}
			if !h.begin() {
				return
			}
			// One request is bounded by the beat and by what is left, so a
			// stalled one neither holds the next back nor outlives the lock.
			sent := time.Now()
			rctx, cancel := context.WithTimeout(holdCtx, min(h.every, left))
			err := h.l.Renew(rctx, h.lock.ID, h.ttl)
			cancel()
			switch {
			case err == nil:
				last, lastErr = sent, nil
				expiry.Reset(h.ttl - time.Since(sent))
			case errors.Is(err, ErrExpired), errors.Is(err, ErrNotFound):
				// The service no longer has it: gone now, not at the TTL.
				h.lose(err, "renew")
				h.pass.Unlock()
				return
			default:
				lastErr = err
				renewRetried.WithLabelValues(resourceClass(h.resource)).Inc()
			}
			h.pass.Unlock()
		}
	}
}

// ErrHoldLost is a write refused because a lock its writer took is no longer
// the writer's.
var ErrHoldLost = errors.New("locks: the lock is no longer held")

// Check answers whether every lock the calling goroutine holds is still its
// own: not lost, which a hold is once the service says the lock expired or a
// TTL has passed since the last renewal that went through. A body under a lock calls it
// right before the step that makes its write visible (a file's rename, a
// journal commit, a map change) and writes nothing when it errors (#2835).
// A goroutine that holds nothing, as without a lock service, passes.
//
// While no hold of this process is lost, which is nearly always, it answers
// at once without reading the goroutine: reading it unwinds the stack, and
// Check runs before every visible write.
func Check() error {
	if openHolds.lostOpen.Load() == 0 {
		return nil
	}
	gid := goID()
	openHolds.mu.RLock()
	defer openHolds.mu.RUnlock()
	for h := range openHolds.byGoroutine[gid] {
		if err := h.Check(); err != nil {
			return err
		}
	}
	return nil
}

// Take acquires resource for owner, waiting up to wait (and no longer than
// ctx's deadline), and holds it, renewed every ttl/3, until Release. ctx
// gives the hold its values, never its deadline or cancellation.
func Take(ctx context.Context, l Locker, resource, owner string, ttl, wait time.Duration) (*Held, error) {
	return take(ctx, l, resource, owner, ttl, wait, false)
}

// TryTake is Take without the wait: a resource another owner holds answers
// ErrBusy at once. The hold is renewed every ttl/3 until Release.
func TryTake(ctx context.Context, l Locker, resource, owner string, ttl time.Duration) (*Held, error) {
	owner = CheckOwner(owner)
	_ = CheckSite(ctx)
	lock, err := l.Lock(ctx, resource, owner, ttl)
	if err != nil {
		return nil, err
	}
	return startHold(ctx, l, lock, resource, ttl, ttl/3), nil
}

// TakeShared is Take for a shared (read) hold.
func TakeShared(ctx context.Context, l Locker, resource, owner string, ttl, wait time.Duration) (*Held, error) {
	return take(ctx, l, resource, owner, ttl, wait, true)
}

func take(ctx context.Context, l Locker, resource, owner string, ttl, wait time.Duration, shared bool) (*Held, error) {
	owner = CheckOwner(owner)
	_ = CheckSite(ctx)
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var lock Lock
	var err error
	if shared {
		lock, err = AcquireShared(waitCtx, l, resource, owner, ttl)
	} else {
		lock, err = Acquire(waitCtx, l, resource, owner, ttl)
	}
	if err != nil {
		return nil, err
	}
	return startHold(ctx, l, lock, resource, ttl, ttl/3), nil
}

// Hold runs fn under resource, taken with Take and released after it. A lock
// it could not take is answered as "op: err", a hold lost while fn ran as
// "op: lost during the write: err" once fn has returned; fn's own error as it
// is. fn's context is cancelled when the hold is lost.
func Hold(ctx context.Context, l Locker, resource, owner string, ttl, wait time.Duration, op string, fn func(context.Context) error) error {
	h, err := Take(ctx, l, resource, owner, ttl, wait)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	work, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stopOnLost := context.AfterFunc(lostContext(h), cancel)
	defer stopOnLost()
	fnErr := fn(work)
	if rerr := h.Release(); rerr != nil {
		return fmt.Errorf("%s: lost during the write: %w", op, rerr)
	}
	return fnErr
}

// lostContext is a context done when h is lost.
func lostContext(h *Held) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-h.lost:
		case <-h.done:
		}
		cancel()
	}()
	return ctx
}

var renewRetried = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "yarilo_locks_client_renew_retried_total",
	Help: "Renewals of a held lock that failed and were tried again while the lock was still the holder's, by resource class.",
}, []string{"class"})

// openHolds counts the holds this process has open and the age of the
// oldest, by resource class, 0 for a class it holds nothing of: a hold has
// no upper bound but its holder's life, so a holder that hangs shows here,
// and the chart alerts on it.
var openHolds = &holdRegistry{held: map[*Held]struct{}{}, byGoroutine: map[uint64]map[*Held]struct{}{}}

func init() { prometheus.MustRegister(openHolds) }

type holdRegistry struct {
	mu          sync.RWMutex
	held        map[*Held]struct{}
	byGoroutine map[uint64]map[*Held]struct{}
	// lostOpen is how many holds are lost and not yet released: Check's
	// fast path while it is zero.
	lostOpen atomic.Int64
}

// markLost counts h as lost while it is open; a hold already released is
// not counted.
func (r *holdRegistry) markLost(h *Held) {
	r.mu.Lock()
	if _, open := r.held[h]; open && !h.lostOpen {
		h.lostOpen = true
		r.lostOpen.Add(1)
	}
	r.mu.Unlock()
}

var (
	descHoldsOpen = prometheus.NewDesc("yarilo_locks_client_holds_open",
		"Locks this process holds now, by resource class.", []string{"class"}, nil)
	descHoldOldest = prometheus.NewDesc("yarilo_locks_client_hold_oldest_seconds",
		"Age of the oldest lock this process holds now, by resource class.", []string{"class"}, nil)
)

func (r *holdRegistry) add(h *Held) {
	r.mu.Lock()
	r.held[h] = struct{}{}
	if r.byGoroutine[h.gid] == nil {
		r.byGoroutine[h.gid] = map[*Held]struct{}{}
	}
	r.byGoroutine[h.gid][h] = struct{}{}
	r.mu.Unlock()
}

func (r *holdRegistry) forget(h *Held) {
	r.mu.Lock()
	delete(r.held, h)
	if h.lostOpen {
		h.lostOpen = false
		r.lostOpen.Add(-1)
	}
	if m := r.byGoroutine[h.gid]; m != nil {
		delete(m, h)
		if len(m) == 0 {
			delete(r.byGoroutine, h.gid)
		}
	}
	r.mu.Unlock()
}

func (r *holdRegistry) Describe(ch chan<- *prometheus.Desc) {
	ch <- descHoldsOpen
	ch <- descHoldOldest
}

func (r *holdRegistry) Collect(ch chan<- prometheus.Metric) {
	r.mu.RLock()
	open := map[string]int{}
	oldest := map[string]time.Time{}
	for h := range r.held {
		c := resourceClass(h.resource)
		open[c]++
		if o, ok := oldest[c]; !ok || h.opened.Before(o) {
			oldest[c] = h.opened
		}
	}
	r.mu.RUnlock()
	// Every class, held or not: a class nobody holds reads 0, so an alert's
	// series ends when the hold does.
	classes := map[string]struct{}{"other": {}}
	for c := range resourceClasses {
		classes[c] = struct{}{}
	}
	for c := range classes {
		age := 0.0
		if o, ok := oldest[c]; ok {
			age = time.Since(o).Seconds()
		}
		ch <- prometheus.MustNewConstMetric(descHoldsOpen, prometheus.GaugeValue, float64(open[c]), c)
		ch <- prometheus.MustNewConstMetric(descHoldOldest, prometheus.GaugeValue, age, c)
	}
}
