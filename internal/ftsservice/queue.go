package ftsservice

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

// jobSeq: per-process monotonic job ID, so one job's log lines can be
// grepped as a single thread.
var jobSeq atomic.Uint64

func nextJobID() uint64 { return jobSeq.Add(1) }

type job struct {
	id        uint64
	user      string
	mbox      fts.MailboxRef
	maxUID    uint32
	maxRecent int
	// attempt counts how many times this pass has been deferred for transient
	// lock contention. It bounds the retry: a mailbox that is busy forever must
	// not be retried forever.
	attempt int
	// front: a search asked for the pass, so it keeps its place ahead of
	// autoindex work when it is merged, requeued or deferred.
	front bool
}

// jobKey identifies the work, which is a mailbox - not a request. Several
// requests for one mailbox are one pass over it.
type jobKey struct {
	user   string
	folder string
}

func (j job) key() jobKey { return jobKey{user: j.user, folder: j.mbox.Name} }

// entry is one mailbox's place in the queue.
type entry struct {
	job job
	// el is the position in the order list; nil while the pass is running.
	el *list.Element
	// queuedAt measures how long work waited, which is the queue's own health.
	queuedAt time.Time
	// ahead is true while the entry is queued among the priority ones.
	ahead bool
	// running is true between pop and done.
	running bool
	// requeue records a request that arrived while the pass was running. The
	// running pass read its checkpoint before that request existed, so it will
	// not cover it: the mailbox goes back into the queue instead of leaving.
	requeue bool
	// front carries the priority of the request that set requeue.
	front bool
	// progress is the highest UID the running pass has handled (#3092).
	progress uint32
	// committing is true while the running pass writes a batch and its checkpoint (#3111).
	committing bool
}

// queue holds at most one pending pass per mailbox.
//
// Coalescing is a correctness property, not an optimisation. A pass reads the
// checkpoint and indexes everything above it, so two passes over one mailbox do
// the same work twice - and the second discovers this only after taking the
// lock. Under delivery load those duplicates are what turn a busy mailbox into
// a stream of lock contention.
//
// A request that arrives while its mailbox is being indexed cannot be dropped
// either: the running pass has already read its checkpoint and will not see the
// new messages. It is recorded on the running entry and re-queued when the pass
// finishes, so nothing is lost and nothing is duplicated.
//
// Ordering is FIFO in two parts: a search catch-up goes ahead of background
// autoindex and behind the catch-ups that asked before it, so a user who
// searches often does not hold up one who asked once (#3104). A catch-up for a
// mailbox already queued moves it rather than adding a second entry.
type queue struct {
	mu    sync.Mutex
	cond  *sync.Cond
	order *list.List // of *entry, highest priority first
	index map[jobKey]*entry
	// busy counts running passes per user. The engine holds one mutex per
	// user, so two passes over one user's mailboxes serialise inside it: they
	// would occupy two workers to do one user's work while other users wait.
	// Dispatch therefore skips a user that is already running.
	busy map[string]int
	// waiting holds the passes deferred after a busy folder until their retry
	// pushes them again.
	waiting map[jobKey]bool
	closed  bool
}

func newQueue() *queue {
	q := &queue{order: list.New(), index: make(map[jobKey]*entry), busy: make(map[string]int), waiting: make(map[jobKey]bool)}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push queues a pass over j's mailbox, merging into one already queued.
func (q *queue) push(j job, front bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	j.front = j.front || front
	key := j.key()
	delete(q.waiting, key)
	if e, ok := q.index[key]; ok {
		e.merge(j)
		metricQueueMerged.Inc()
		if e.running {
			e.requeue = true
			e.front = e.front || front
			return
		}
		if front && !e.ahead {
			q.order.Remove(e.el)
			q.place(e, true)
		}
		q.wake()
		return
	}
	e := &entry{job: j, queuedAt: time.Now()}
	q.place(e, front)
	q.index[key] = e
	q.wake()
}

// place puts e behind the last entry of its part of the order.
func (q *queue) place(e *entry, ahead bool) {
	e.ahead = ahead
	if !ahead {
		e.el = q.order.PushBack(e)
		return
	}
	for el := q.order.Front(); el != nil; el = el.Next() {
		if other, _ := el.Value.(*entry); !other.ahead {
			e.el = q.order.InsertBefore(e, el)
			return
		}
	}
	e.el = q.order.PushBack(e)
}

// merge folds a new request into the pending one. The pass must cover the
// highest UID either request asked for, or the later request's messages would
// be skipped. max_recent takes the smaller bound, 0 (none) included: a search
// catch-up merged into an autoindex request is never skipped, as in the reference.
func (e *entry) merge(j job) {
	e.job.front = e.job.front || j.front
	if j.maxUID > e.job.maxUID {
		e.job.maxUID = j.maxUID
	}
	if j.maxRecent < e.job.maxRecent {
		e.job.maxRecent = j.maxRecent
	}
	// A fresh request restarts the backoff: it is new evidence that the mailbox
	// wants indexing, not a continuation of the attempt that failed.
	if j.attempt < e.job.attempt {
		e.job.attempt = j.attempt
	}
}

func (q *queue) wake() {
	metricQueueDepth.Set(float64(q.order.Len()))
	q.cond.Signal()
}

// pop blocks until a job is available or ctx/queue is done. The mailbox stays
// in the index while it runs, so a request arriving meanwhile coalesces onto it
// rather than becoming a second pass.
//
// Every popped job must be handed back through done, or that mailbox is never
// queued again - the caller defers it immediately after popping.
func (q *queue) pop(ctx context.Context) (job, bool) {
	stop := context.AfterFunc(ctx, func() {
		q.mu.Lock()
		q.cond.Broadcast()
		q.mu.Unlock()
	})
	defer stop()

	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		el := q.eligible()
		if el != nil {
			q.order.Remove(el)
			e, _ := el.Value.(*entry)
			e.el = nil
			e.running = true
			e.progress = 0
			e.committing = false
			q.busy[e.job.user]++
			metricQueueWait.Observe(time.Since(e.queuedAt).Seconds())
			metricQueueDepth.Set(float64(q.order.Len()))
			return e.job, true
		}
		if q.closed || ctx.Err() != nil {
			return job{}, false
		}
		// Either the queue is empty or every queued mailbox belongs to a user
		// already being indexed. Both mean this worker has nothing useful to
		// do; done() wakes it when a user frees up.
		q.cond.Wait()
	}
}

// eligible returns the highest-priority entry whose user is not already being
// indexed, or nil. Skipping rather than blocking on the front entry is what
// stops one user with many mailboxes from occupying every worker.
func (q *queue) eligible() *list.Element {
	skipped := 0
	for el := q.order.Front(); el != nil; el = el.Next() {
		e, _ := el.Value.(*entry)
		if q.busy[e.job.user] == 0 {
			if skipped > 0 {
				metricPopSkipped.Add(float64(skipped))
			}
			return el
		}
		skipped++
	}
	if skipped > 0 {
		metricPopSkipped.Add(float64(skipped))
	}
	return nil
}

// done releases a mailbox after its pass. A request that arrived while the pass
// was running puts the mailbox straight back into the queue; otherwise it
// leaves, and the next request for it starts a fresh entry.
func (q *queue) done(j job) {
	q.mu.Lock()
	defer q.mu.Unlock()
	key := j.key()
	e, ok := q.index[key]
	if !ok {
		return
	}
	e.running = false
	e.progress = 0
	e.committing = false
	if n := q.busy[key.user]; n <= 1 {
		delete(q.busy, key.user)
	} else {
		q.busy[key.user] = n - 1
	}
	// A freed user may unblock a worker parked on an entry it had to skip, and
	// which worker that is cannot be known here - so every waiter is woken.
	defer q.cond.Broadcast()
	if !e.requeue || q.closed {
		delete(q.index, key)
		metricQueueDepth.Set(float64(q.order.Len()))
		return
	}
	e.requeue = false
	e.queuedAt = time.Now()
	metricQueueRequeued.Inc()
	q.place(e, e.front)
	e.front = false
	q.wake()
}

// deferred records that the pass of key waits for its retry.
func (q *queue) deferred(key jobKey) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waiting[key] = true
}

// state is where the queue is with the pass of key, and the progress of a
// running one; 0 when none runs.
func (q *queue) state(key jobKey) (fts.JobState, uint32) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch e, ok := q.index[key]; {
	case ok && e.running && e.committing:
		return fts.JobCommitting, e.progress
	case ok && e.running:
		return fts.JobRunning, e.progress
	case ok:
		return fts.JobQueued, 0
	case q.waiting[key]:
		return fts.JobDeferred, 0
	}
	return fts.JobIdle, 0
}

// commit marks the running pass of key as committing while write runs (#3111).
func (q *queue) commit(key jobKey, write func() error) error {
	q.setCommitting(key, true)
	defer q.setCommitting(key, false)
	return write()
}

func (q *queue) setCommitting(key jobKey, on bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if e, ok := q.index[key]; ok && e.running {
		e.committing = on
	}
}

// progressed records that the running pass of key has handled uid.
func (q *queue) progressed(key jobKey, uid uint32) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if e, ok := q.index[key]; ok && e.running && uid > e.progress {
		e.progress = uid
	}
}

func (q *queue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

// depth returns the number of pending passes. A running pass is not pending.
func (q *queue) depth() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.order.Len()
}
