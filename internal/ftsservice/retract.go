package ftsservice

import (
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

var (
	metricRetractionsDeferred = promauto.NewCounter(prometheus.CounterOpts{
		Name: "fts_index_retractions_deferred_total",
		Help: "EXPUNGE retractions left to the folder's next pass because the user's index was held.",
	})
	metricRetractionsDropped = promauto.NewCounter(prometheus.CounterOpts{
		Name: "fts_index_retractions_dropped_total",
		Help: "Folders whose deferred EXPUNGE retractions were given up with their pass after repeated lock contention.",
	})
	metricReconcilePostponed = promauto.NewCounter(prometheus.CounterOpts{
		Name: "fts_index_reconcile_postponed_total",
		Help: "Passes that saw more documents than messages with no deferred retraction and left the reconcile to the folder's next pass.",
	})
	metricReconciled = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fts_index_reconciled_total",
		Help: "Folders reconciled against their present messages at the start of a pass, by why: deferred retractions, or more documents than messages.",
	}, []string{"reason"})
)

// retraction is the deferred EXPUNGEs of one folder, merged: the count and the
// UID range, not the list, so a lock held under an expunge load does not grow
// the queue (#3092).
type retraction struct {
	count          int
	minUID, maxUID uint32
}

type retractions struct {
	mu    sync.Mutex
	byKey map[jobKey]retraction
}

func (r *retractions) add(key jobKey, uid uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byKey == nil {
		r.byKey = map[jobKey]retraction{}
	}
	p, ok := r.byKey[key]
	if !ok || uid < p.minUID {
		p.minUID = uid
	}
	if uid > p.maxUID {
		p.maxUID = uid
	}
	p.count++
	r.byKey[key] = p
}

func (r *retractions) take(key jobKey) (retraction, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.byKey[key]
	delete(r.byKey, key)
	return p, ok
}

// putBack returns a taken entry whose reconcile failed, merged with any that
// came meanwhile.
func (r *retractions) putBack(key jobKey, p retraction) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byKey == nil {
		r.byKey = map[jobKey]retraction{}
	}
	if q, ok := r.byKey[key]; ok {
		p.count += q.count
		if q.minUID < p.minUID {
			p.minUID = q.minUID
		}
		if q.maxUID > p.maxUID {
			p.maxUID = q.maxUID
		}
	}
	r.byKey[key] = p
}

// excessSeen is the folders whose last pass saw more documents than messages
// with no deferred retraction, with the time of the first sighting.
type excessSeen struct {
	mu    sync.Mutex
	byKey map[jobKey]time.Time
}

// due records an excess and reports whether its first sighting is at least
// after old; a first sighting is never due. It returns the age of the first.
func (e *excessSeen) due(key jobKey, now time.Time, after time.Duration) (bool, time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	first, seen := e.byKey[key]
	if !seen {
		if e.byKey == nil {
			e.byKey = map[jobKey]time.Time{}
		}
		e.byKey[key] = now
		return false, 0
	}
	return now.Sub(first) >= after, now.Sub(first)
}

func (e *excessSeen) clear(key jobKey) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.byKey, key)
}

// deferRetraction answers an EXPUNGE whose index was held at once: the folder's
// next pass reconciles it, so the caller's connection is not held for the wait.
func (s *Service) deferRetraction(user string, mbox fts.MailboxRef, uid uint32, err error) bool {
	if !errors.Is(err, locks.ErrBusy) && !isDatabaseLocked(err) {
		return false
	}
	key := jobKey{user: user, folder: mbox.Name}
	s.retract.add(key, uid)
	metricRetractionsDeferred.Inc()
	slog.Debug("fts: expunge deferred to the folder's next pass, the index is held",
		append([]any{"user", user, "folder", mbox.Name, "uid", uid, "err", err}, holderAttrs(err)...)...)
	s.queue.push(job{id: nextJobID(), user: user, mbox: mbox}, false)
	return true
}

// dropRetractions logs and counts the deferred retractions of a pass given up
// after its busy retries; the count check of a later pass still finds them.
func (s *Service) dropRetractions(j job, err error) {
	p, ok := s.retract.take(j.key())
	if !ok {
		return
	}
	metricRetractionsDropped.Inc()
	slog.Warn("fts: deferred retractions dropped after repeated lock contention",
		append([]any{"job_id", j.id, "user", j.user, "folder", j.mbox.Name,
			"count", p.count, "min_uid", p.minUID, "max_uid", p.maxUID}, holderAttrs(err)...)...)
}

// folderDocCounter is an engine that counts a folder's documents.
type folderDocCounter interface {
	FolderDocs(mbox fts.MailboxRef) (int, error)
}

// reconcileIfStale removes the documents of messages the folder no longer
// holds, when retractions were deferred or the index holds more documents than
// the folder has messages: a retraction lost to a restart, a dropped pass, or a
// refused notice leaves them (#3092). Runs under the user's index lock.
// reconcileIfStale compares the folder's documents with its messages up to
// the checkpoint, on the pass's own snapshot first; only an excess there costs
// the locked read (#3092).
func (s *Service) reconcileIfStale(h *userHandle, j job, snapshot []*mailbox.MessageMeta, last uint32) error {
	key := j.key()
	p, marked := s.retract.take(key)
	reason := "deferred retractions"
	docs := 0
	if !marked {
		dc, ok := h.ui.(folderDocCounter)
		if !ok {
			return nil
		}
		n, err := dc.FolderDocs(j.mbox)
		if err != nil || n == 0 {
			return err
		}
		snap := make([]fts.Copy, 0, len(snapshot))
		for _, m := range snapshot {
			snap = append(snap, fts.Copy{UID: m.UID, GUID: m.GUID})
		}
		if n <= distinctGUIDs(snap, last) {
			s.excess.clear(key)
			return nil
		}
		// An EXPUNGE whose notice is still on its way reads as an excess; the
		// folder is reconciled when a pass sees one ReconcileAfter later (#3103, #3120).
		if due, seen := s.excess.due(key, s.opts.Clock(), s.opts.ReconcileAfter); !due {
			metricReconcilePostponed.Inc()
			slog.Debug("fts: folder excess left to the next pass", "job_id", j.id, "user", j.user,
				"folder", j.mbox.Name, "documents", n, "messages", distinctGUIDs(snap, last), "checkpoint_uid", last,
				"seen_for_ms", seen.Milliseconds())
			return nil
		}
		docs, reason = n, "more documents than messages"
	}
	live, _, _, err := s.presentCopies(h, j.mbox)
	if err != nil {
		if marked {
			s.retract.putBack(key, p)
		}
		return err
	}
	if !marked {
		if docs <= distinctGUIDs(live, last) {
			s.excess.clear(key)
			return nil
		}
		slog.Info("fts: folder index holds documents of messages that are gone",
			"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "documents", docs,
			"messages", distinctGUIDs(live, last), "checkpoint_uid", last)
	}
	if _, err := h.ui.Rescan(j.mbox, live); err != nil {
		if marked {
			s.retract.putBack(key, p)
		}
		return err
	}
	s.excess.clear(key)
	metricReconciled.WithLabelValues(reason).Inc()
	slog.Debug("fts: folder reconciled at the start of a pass", "job_id", j.id, "user", j.user,
		"folder", j.mbox.Name, "reason", reason, "deferred", p.count)
	return nil
}

// distinctGUIDs counts the messages at or below the checkpoint: one above it
// has no document yet, so counting it would hide an excess.
func distinctGUIDs(copies []fts.Copy, last uint32) int {
	seen := make(map[[16]byte]struct{}, len(copies))
	for _, c := range copies {
		if c.UID <= last {
			seen[c.GUID] = struct{}{}
		}
	}
	return len(seen)
}
