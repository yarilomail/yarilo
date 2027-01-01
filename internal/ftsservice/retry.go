package ftsservice

import (
	"errors"
	"log/slog"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// An index pass that cannot take the mailbox lock has not failed - it has been
// beaten to the lock by a session write, which is the normal state of a busy
// mailbox. Dropping it there means the messages it would have indexed stay
// unindexed until some unrelated event happens to queue that mailbox again,
// and a search then answers from an index that believes itself current.
//
// The pass is requeued rather than the lock waited on, because the worker count
// is one by default: waiting would park the only worker on one contended
// mailbox and stall indexing for every other user. Requeueing keeps the worker
// moving and lets the contended mailbox come back when the writer is done.

// retryDelay is the wait before attempt n runs (n counted from zero):
// fts_index_busy_retry_delay_ms doubled per attempt, at most
// fts_index_busy_retry_max_delay.
func (s *Service) retryDelay(attempt int) time.Duration {
	d := s.opts.BusyRetryDelay << attempt //nolint:gosec // attempt is bounded by BusyRetries
	if d > s.opts.BusyRetryMaxDelay || d <= 0 {
		return s.opts.BusyRetryMaxDelay
	}
	return d
}

// deferJob requeues j when err is transient contention, on the mailbox lock or
// on the search database's own (#3133), and the attempt budget allows. It reports whether the job was rescheduled, so the caller can
// tell a deferred pass from a real failure.
//
// The requeue is scheduled rather than performed inline: pushing immediately
// would spin the worker against a lock that is still held.
func (s *Service) deferJob(j job, err error) bool {
	if !errors.Is(err, locks.ErrBusy) && !isDatabaseLocked(err) {
		return false
	}
	if j.attempt+1 >= s.opts.BusyRetries {
		// Out of budget: this is now a real dropped pass, and it is counted as
		// one so "the index is behind" is measurable rather than inferred from
		// log volume.
		metricIndexDropped.Inc()
		s.dropRetractions(j, err)
		slog.Warn("fts: index job dropped after repeated lock contention",
			append([]any{"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "attempts", j.attempt + 1}, holderAttrs(err)...)...)
		return false
	}
	next := j
	next.attempt = j.attempt + 1
	delay := s.retryDelay(j.attempt)
	metricIndexDeferred.Inc()
	slog.Debug("fts: index job deferred, mailbox is locked",
		append([]any{"job_id", j.id, "user", j.user, "folder", j.mbox.Name,
			"attempt", next.attempt, "retry_in", delay}, holderAttrs(err)...)...)
	// A push into a closed queue is a no-op, so a timer that fires after
	// shutdown costs nothing.
	// A pass a search asked for comes back at the front, and the queue answers
	// "deferred" for it until then (#3064).
	s.queue.deferred(next.key())
	time.AfterFunc(delay, func() { s.queue.push(next, next.front) })
	return true
}

// holderAttrs names the holder of the lock a pass was refused, "unknown" in
// every field when the refusal did not say (#3092).
func holderAttrs(err error) []any {
	h, _ := locks.BusyHolder(err)
	return h.LogAttrs()
}
