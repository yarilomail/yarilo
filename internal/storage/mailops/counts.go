package mailops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/internal/storage/foldercounts"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The count summary (#2812): a write that changes a folder's count marks it,
// and the marks are written once per command under the owner's thread lock.
// A row of the user's own folder is read again from its index under the lock,
// so it never goes back; a row of another owner's folder is dropped from that
// owner's summary, to be counted and written by the owner's next delivery.

func storeRoot(box mailbox.Box) string {
	if r, ok := box.(interface{ StoreRoot() string }); ok {
		return r.StoreRoot()
	}
	return ""
}

// pending are rows a save could not write because the thread lock was busy,
// by store root: the next write of that summary in this process takes them.
var (
	pendingMu sync.Mutex
	pending   = map[string]map[string]bool{}
)

// countMarks are the folders of one summary whose rows are due.
type countMarks struct {
	counted, dropped map[string]bool
	all              bool // drop the whole summary
}

func (m *countMarks) empty() bool {
	return m == nil || len(m.counted) == 0 && len(m.dropped) == 0 && !m.all
}

func addMark(set *map[string]bool, folder string) {
	if *set == nil {
		*set = map[string]bool{}
	}
	(*set)[folder] = true
}

// marksFor is the marks of box's summary: the user's own, or another owner's.
func (o *Ops) marksFor(box mailbox.Box) *countMarks {
	if box == o.box {
		if o.own == nil {
			o.own = &countMarks{}
		}
		return o.own
	}
	if o.foreign == nil {
		o.foreign = map[mailbox.Box]*countMarks{}
	}
	m := o.foreign[box]
	if m == nil {
		m = &countMarks{}
		o.foreign[box] = m
	}
	return m
}

// markCounted notes a count-changing commit to a folder of box.
func (o *Ops) markCounted(box mailbox.Box, folder string, ev locks.EventType) {
	if ev != locks.EventDelivered && ev != locks.EventExpunged || box == nil || folder == "" {
		return
	}
	m := o.marksFor(box)
	addMark(&m.counted, folder)
	if box == o.box && o.Quota != nil {
		addMark(&o.Quota.behind, folder)
	}
}

// markDropped notes a deleted folder of box, whose row must go.
func (o *Ops) markDropped(box mailbox.Box, folder string) {
	if box == nil {
		return
	}
	m := o.marksFor(box)
	addMark(&m.dropped, folder)
}

// markRenamed drops box's whole summary: a rename moves the folder's children
// too, whose names it cannot spell without the separator, and renames are rare.
func (o *Ops) markRenamed(box mailbox.Box) {
	if box != nil {
		o.marksFor(box).all = true
	}
}

// FlushCounts writes the marks, each summary under its owner's thread lock;
// a command calls it once at its end. Nothing marked costs nothing.
func (o *Ops) FlushCounts() { o.flushCounts(true) }

// flushCountsNoWait is FlushCounts for a save that already waited for the
// thread lock and did not get it: one try, and a busy lock leaves the rows
// pending for this summary's next write rather than a second wait.
func (o *Ops) flushCountsNoWait() { o.flushCounts(false) }

func (o *Ops) flushCounts(wait bool) {
	if !o.own.empty() || o.Quota != nil && len(o.Quota.uncounted) > 0 {
		if !o.underLockMode(o.box, wait, countsFlush, o.writeCounts) {
			o.stashOwn()
		}
	}
	foreign := o.foreign
	o.foreign = nil
	for box, m := range foreign {
		if m.empty() {
			continue
		}
		o.underLock(box, countsDrop, func() { dropMarks(o.cfg.Protocol, storeRoot(box), m) })
	}
}

// stashOwn keeps the user's due rows for the next write of the summary.
func (o *Ops) stashOwn() {
	dir := storeRoot(o.box)
	if dir == "" {
		return
	}
	pendingMu.Lock()
	defer pendingMu.Unlock()
	set := pending[dir]
	if set == nil {
		set = map[string]bool{}
		pending[dir] = set
	}
	if o.own != nil {
		for f := range o.own.counted {
			set[f] = true
		}
	}
	if o.Quota != nil {
		for f := range o.Quota.uncounted {
			set[f] = true
		}
		o.Quota.uncounted = nil
	}
	o.own = nil
}

func takePending(dir string) map[string]bool {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	set := pending[dir]
	delete(pending, dir)
	return set
}

// underLock runs fn under the thread lock of box's owner, waiting as a thread
// record does; without a locker, as in a single process, it runs fn alone.
func (o *Ops) underLock(box mailbox.Box, caller string, fn func()) {
	o.underLockMode(box, true, caller, fn)
}

// underLockMode is underLock with one try when wait is false; it reports
// whether fn ran. The wait for the lock and fn under it are observed apart,
// labelled by caller (#2823).
func (o *Ops) underLockMode(box mailbox.Box, wait bool, caller string, fn func()) bool {
	owner := ""
	if box != nil {
		owner = box.Username()
	}
	if o.cfg.Locker == nil || owner == "" {
		timeCountsWrite(caller, fn)
		return true
	}
	lockID := "counts"
	if o.user != nil && o.user.LockID() != "" {
		lockID = o.user.LockID()
	}
	ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), o.cfg.Protocol+"-counts"), threadLockTimeout())
	defer cancel()
	start := time.Now()
	run := func(context.Context) error {
		metricCountsWrite.WithLabelValues("lock_wait", caller).Observe(time.Since(start).Seconds())
		timeCountsWrite(caller, fn)
		return nil
	}
	var err error
	if wait {
		err = withThreadLock(ctx, o.cfg.Locker, owner, locks.Owner(owner, lockID), run)
	} else {
		err = locks.WithLock(ctx, o.cfg.Locker, locks.ThreadsKey(owner), locks.Owner(owner, lockID), threadLockTTL(), threadLockRenew(), run)
	}
	if errors.Is(err, locks.ErrBusy) && !wait {
		metricCountsPending.Inc()
		return false
	}
	if err != nil {
		// The rows stay as they were: a row behind is right again at its
		// folder's next write, and a recount sets every row.
		slog.Warn(o.cfg.Protocol+": folder count summary not updated", "owner", owner, "err", err)
		if box == o.box {
			o.own = nil
		}
	}
	return true
}

// writeCounts writes the user's own marks, and a row for every folder the
// last quota count took from its index; the caller holds the thread lock.
func (o *Ops) writeCounts() {
	m := o.own
	o.own = nil
	if m == nil {
		m = &countMarks{}
	}
	if o.Quota != nil {
		o.Quota.behind = nil
	}
	if o.Quota != nil {
		for f := range o.Quota.uncounted {
			addMark(&m.counted, f)
		}
		o.Quota.uncounted = nil
	}
	dir := storeRoot(o.box)
	for f := range takePending(dir) {
		addMark(&m.counted, f)
	}
	if dir == "" || m.empty() {
		return
	}
	if m.all {
		dropMarks(o.cfg.Protocol, dir, m)
		return
	}
	counter, ok := mailbox.Counting(o.box).(mailbox.FolderCounter)
	set := map[string]*foldercounts.Row{}
	for f := range m.dropped {
		set[f] = nil
	}
	for f := range m.counted {
		set[f] = nil
		if !ok {
			continue
		}
		fc, err := counter.CountFolder(f)
		// A folder whose aggregate does not vouch for every record is counted
		// from its index, fill included, until a write finds it whole.
		if err != nil || !fc.SizelessListed || len(fc.Sizeless) > 0 {
			continue
		}
		set[f] = &foldercounts.Row{VSize: fc.VSize, Messages: fc.Messages}
	}
	if err := foldercounts.Update(dir, set); err != nil {
		slog.Warn(o.cfg.Protocol+": folder count summary not written", "dir", dir, "err", err)
	}
}

// dropMarks removes the marked rows of another owner's summary, or the whole
// summary; the caller holds that owner's thread lock.
func dropMarks(protocol, dir string, m *countMarks) {
	if dir == "" {
		return
	}
	var err error
	if m.all {
		err = foldercounts.Drop(dir)
	} else {
		set := map[string]*foldercounts.Row{}
		for f := range m.counted {
			set[f] = nil
		}
		for f := range m.dropped {
			set[f] = nil
		}
		err = foldercounts.Update(dir, set)
	}
	if err != nil {
		slog.Warn(protocol+": folder count summary not updated", "dir", dir, "err", err)
	}
}

// DropSummary removes user's summary in dir under the user's thread lock, for
// a writer outside mailops: the admin API and the migration (#2812).
func DropSummary(locker locks.Locker, user, dir string) error {
	if dir == "" {
		return nil
	}
	if locker == nil {
		return foldercounts.Drop(dir)
	}
	ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), "admin-counts"), threadLockTimeout())
	defer cancel()
	return withThreadLock(ctx, locker, user, locks.Owner(user, "counts"), func(context.Context) error {
		return foldercounts.Drop(dir)
	})
}

// SummaryMismatches names every row of box's count summary that differs from
// a count of the folder's index made now: a write path that changed a count
// and left its row behind. Tests run it at the end of their scenarios.
func SummaryMismatches(box mailbox.Box) []string {
	counter, ok := mailbox.Counting(box).(mailbox.FolderCounter)
	if !ok {
		return nil
	}
	var out []string
	for name, r := range foldercounts.Read(storeRoot(box)) {
		fc, err := counter.CountFolder(name)
		if err != nil {
			continue // a folder gone since: its row is never summed
		}
		if fc.VSize != r.VSize || fc.Messages != r.Messages {
			out = append(out, fmt.Sprintf("%s: row %d bytes %d messages, index %d bytes %d messages",
				name, r.VSize, r.Messages, fc.VSize, fc.Messages))
		}
	}
	return out
}

// The callers of a summary write, as metricCountsWrite labels them.
const (
	countsFlush      = "flush"       // the session's marks, at a command's end
	countsDrop       = "drop"        // marks on another owner's folders
	countsThreadHold = "thread_hold" // a save's rows, inside its thread record
)

// metricCountsWrite is how long writing the folder count summary takes, by
// part: the wait for the owner's thread lock, and the write under it (#2823).
// A write inside a thread record's hold has no wait of its own.
var metricCountsWrite = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "mailbox_folder_count_write_seconds",
	Help:    "Folder count summary write: lock_wait for the owner's thread lock, write for the work under it; by caller.",
	Buckets: prometheus.ExponentialBuckets(0.0001, 3, 12), // 0.1 ms … ~18 s
}, []string{"part", "caller"})

// timeCountsWrite runs fn and observes it as the write part.
func timeCountsWrite(caller string, fn func()) {
	start := time.Now()
	fn()
	metricCountsWrite.WithLabelValues("write", caller).Observe(time.Since(start).Seconds())
}

var metricCountsPending = promauto.NewCounter(prometheus.CounterOpts{
	Name: "mailbox_folder_count_rows_pending_total",
	Help: "Saves whose count summary rows waited for the summary's next write, the thread lock being busy.",
})
