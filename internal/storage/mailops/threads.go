package mailops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The account's thread lock: a save would rather be slow than blocked, and a
// lock nobody releases must not hold an account. Its lease, wait and step
// deadline are threading.threading_lock_ttl, _wait and _timeout; a save waits
// threading.threading_merge_lock_wait_ms to merge, since another merge running
// is the one that folds this log. Taken once, a lock any other save of the
// account held turned the message away at once; a save holds it for one append.
func threadLockTTL() time.Duration     { return locktimes.Get().ThreadTTL }
func threadLockRenew() time.Duration   { return locktimes.Renew(locktimes.Get().ThreadTTL) }
func threadLockWait() time.Duration    { return locktimes.Get().ThreadWait }
func threadLockTimeout() time.Duration { return locktimes.Get().ThreadTimeout }
func mergeLockWait() time.Duration     { return locktimes.Get().ThreadMergeWait }

// withThreadLock runs fn under the account's thread lock. One plain request
// first, as a free lock costs no more than that; only a lock someone holds
// (ErrBusy) queues, up to threading_lock_wait. A free lock taken through the
// waiting path cost an IMAP save tens of milliseconds (#2591).
func withThreadLock(ctx context.Context, l locks.Locker, user, owner string, fn func(context.Context) error) error {
	err := locks.WithLock(ctx, l, locks.ThreadsKey(user), owner, threadLockTTL(), threadLockRenew(), fn)
	if !errors.Is(err, locks.ErrBusy) {
		return err
	}
	return locks.WithLockWaiting(ctx, l, locks.ThreadsKey(user), owner, threadLockTTL(), threadLockRenew(), threadLockWait(), fn)
}

// withThreadLockEvents is withThreadLock carrying events: before goes with the
// first lock request, published whatever it answers, so the queued attempt
// that may follow does not send it again; after goes with the release.
func withThreadLockEvents(ctx context.Context, l locks.Locker, user, owner string, before *locks.Event, after func() *locks.Event, fn func(context.Context) error) error {
	err := locks.WithLockEvents(ctx, l, locks.ThreadsKey(user), owner, threadLockTTL(), threadLockRenew(), before, after, fn)
	if !errors.Is(err, locks.ErrBusy) {
		return err
	}
	return locks.WithLockWaitingEvents(ctx, l, locks.ThreadsKey(user), owner, threadLockTTL(), threadLockRenew(), threadLockWait(), after, fn)
}

// recordThread puts a saved message into its conversation (#2217), queueing
// for the account's lock. A failure leaves the mail as it is, outside its
// conversation, until a client asks for its thread id and ThreadLate records
// it (#2420).
//
// folderEv is the saved message's folder event. It goes out before the record
// is written: with the lock request when the record takes the lock, on its own
// otherwise.
func (o *Ops) recordThread(guid [16]byte, raw []byte, folderEv *locks.Event) {
	if o.cfg.Threads == nil || o.user == nil || guid == ([16]byte{}) {
		o.emit(folderEv)
		return
	}
	path := threads.PathFor(o.user)
	if path == "" {
		o.emit(folderEv)
		return
	}
	if timer := o.cfg.ThreadTimer; timer != nil {
		defer func(start time.Time) { timer(time.Since(start)) }(time.Now())
	}
	user := o.user.Username
	owner := locks.Owner(user, o.user.LockID())
	wrote := false
	ran := false
	rec := func(context.Context) (err error) {
		ran = true
		_, wrote, err = o.cfg.Threads.RecordNew(user, path, mailbox.FormatObjectID(guid), raw)
		// The count summary rides on this hold: no lock request of its own.
		timeCountsWrite(countsThreadHold, o.writeCounts)
		return err
	}
	ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), o.cfg.Protocol+"-threads"), threadLockTimeout())
	defer cancel()
	var err error
	if o.cfg.Locker != nil {
		// The sidecar is written after the folder's event went out: a reader
		// between the two saw the old conversation. The threads event goes
		// with the release when a record was written.
		after := func() *locks.Event {
			if !wrote {
				return nil
			}
			return &locks.Event{Resource: locks.ThreadsKey(user), Type: locks.EventThreads}
		}
		err = withThreadLockEvents(ctx, o.cfg.Locker, user, owner, folderEv, after, rec)
		// Waited out without the hold: the save's rows get one more try only.
		o.threadLockMissed = !ran
	} else {
		err = rec(ctx)
	}
	if err != nil {
		metricThreadRecordFailed.Inc()
		slog.Warn(o.cfg.Protocol+": message saved but not threaded", "user", user, "err", err)
		return
	}
	o.mergeThreads(user, path)
}

// merging is the process's one thread merge in flight; a due merge that
// finds it taken is left to the account's next save.
var merging atomic.Bool

// mergeSeam, when set, runs in the merge's goroutine before and after it.
var mergeSeam func(done bool)

// mergeThreads folds the log into the base once it passes the tail size, in
// the background: the save returns first (THREADS-STORE.md §4, #2651). The
// rewrite runs under the merge's own lock, and only the log's swap takes the
// account's; a process stopped mid-merge leaves a pair the next one finishes.
func (o *Ops) mergeThreads(user, path string) {
	if !o.cfg.Threads.MergeDue(path) || !merging.CompareAndSwap(false, true) {
		return
	}
	go func() {
		if mergeSeam != nil {
			mergeSeam(false)
		}
		// Cleared before the seam says so: a test that saves on "finished"
		// must find no merge running.
		defer func() {
			merging.Store(false)
			if mergeSeam != nil {
				mergeSeam(true)
			}
		}()
		o.mergeNow(user, path)
	}()
}

func (o *Ops) mergeNow(user, path string) {
	owner := locks.Owner(user, o.user.LockID())
	hold := func(fn func() error) error {
		if o.cfg.Locker == nil {
			return fn()
		}
		ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), o.cfg.Protocol+"-threads-swap"), threadLockTimeout())
		defer cancel()
		return withThreadLock(ctx, o.cfg.Locker, user, owner, func(context.Context) error { return fn() })
	}
	merge := func(context.Context) error { return threads.MergeStore(path, hold) }
	var err error
	if o.cfg.Locker == nil {
		err = merge(context.Background())
	} else {
		ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), o.cfg.Protocol+"-threads-merge"), mergeLockWait())
		defer cancel()
		err = locks.WithLock(ctx, o.cfg.Locker, locks.ThreadsMergeKey(user), owner, threadLockTTL(), threadLockRenew(), merge)
	}
	if err != nil {
		slog.Warn(o.cfg.Protocol+": thread log not merged into its base", "user", user, "err", err)
	}
}

// A reader threads what a save left out (#2420): it waits
// threading_late_lock_wait_ms for the lock, below a write's wait, and records
// at most threading_late_max per read, so a fetch over many gaps cannot hold
// the account's lock for long.

// ThreadLate records messages of folder that the sidecar does not have, as
// their save would have: one header read and one append each. It returns the
// conversations recorded, by GUID, and the lock's refusal; a message it could
// not record keeps its own id and the next read tries again. An account without
// a sidecar is the migration's to build (#1425), so it records nothing.
func (o *Ops) ThreadLate(folder string, msgs []*mailbox.MessageMeta) (map[string]string, error) {
	if o.cfg.Threads == nil || o.user == nil || o.box == nil || len(msgs) == 0 {
		return nil, nil
	}
	path := threads.PathFor(o.user)
	if path == "" {
		return nil, nil
	}
	if _, err := os.Stat(path); err != nil {
		return nil, nil
	}
	if limit := locktimes.Get().ThreadLateMax; len(msgs) > limit {
		msgs = msgs[:limit]
	}
	user := o.user.Username
	// Headers are read before the lock, as a save captures its own: only the
	// append waits on the account's lock, never the disk.
	type late struct {
		guid string
		raw  []byte
	}
	todo := make([]late, 0, len(msgs))
	for _, m := range msgs {
		raw, err := o.readHeader(folder, m)
		if err != nil {
			slog.Debug(o.cfg.Protocol+": late thread: header unreadable", "user", user, "err", err)
			continue
		}
		todo = append(todo, late{mailbox.FormatObjectID(m.GUID), raw})
	}
	if len(todo) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(todo))
	wrote := false
	rec := func(context.Context) error {
		for _, l := range todo {
			guid, raw := l.guid, l.raw
			id, w, err := o.cfg.Threads.RecordNew(user, path, guid, raw)
			if err != nil {
				return err
			}
			out[guid] = id
			if w {
				wrote = true
				metricThreadLate.Inc()
			}
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), o.cfg.Protocol+"-threads-late"), locktimes.Get().ThreadLateWait)
	defer cancel()
	var err error
	if o.cfg.Locker != nil {
		err = locks.WithLock(ctx, o.cfg.Locker, locks.ThreadsKey(user),
			locks.Owner(user, o.user.LockID()), threadLockTTL(), threadLockRenew(), rec)
	} else {
		err = rec(ctx)
	}
	if err != nil {
		slog.Debug(o.cfg.Protocol+": late thread: not recorded this time", "user", user, "err", err)
	}
	if wrote {
		locks.EmitBest(o.cfg.Locker, locks.ThreadsKey(user), locks.EventThreads, "")
		o.mergeThreads(user, path)
	}
	return out, err
}

// readHeader reads a stored message up to the end of its header block.
func (o *Ops) readHeader(folder string, m *mailbox.MessageMeta) ([]byte, error) {
	rc, err := o.box.OpenMessage(folder, m)
	if err != nil {
		return nil, err
	}
	defer rc.Close() //nolint:errcheck
	var h headerCapture
	buf := make([]byte, 32<<10)
	for !h.done {
		n, err := rc.Read(buf)
		h.Write(buf[:n]) //nolint:errcheck,gosec // headerCapture never fails
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return h.buf, nil
}

// maxThreadHeader bounds what a save keeps for threading: the conversation is
// read from the header block, and a body is never held for it.
const maxThreadHeader = 256 << 10

// headerCapture keeps the bytes written to it up to the end of the header
// block, the first empty line, or maxThreadHeader.
type headerCapture struct {
	buf  []byte
	done bool
}

func (h *headerCapture) Write(p []byte) (int, error) {
	if h.done {
		return len(p), nil
	}
	start := max(len(h.buf)-3, 0)
	h.buf = append(h.buf, p...)
	if i := bytes.Index(h.buf[start:], []byte("\r\n\r\n")); i >= 0 {
		h.buf, h.done = h.buf[:start+i+4], true
	} else if i := bytes.Index(h.buf[start:], []byte("\n\n")); i >= 0 {
		h.buf, h.done = h.buf[:start+i+2], true
	}
	if len(h.buf) > maxThreadHeader {
		h.buf, h.done = h.buf[:maxThreadHeader], true
	}
	return len(p), nil
}

// incompleteSaid holds the accounts this process said once have a GUID store
// not marked whole (#2839).
var incompleteSaid sync.Map

// leaveSeam runs inside LeaveConversations' hold, between the copies being
// read and the X records written, for a test that copies a message there.
var leaveSeam func()

// LeaveConversations takes out of their conversations the messages of box,
// the user's own store, whose last copy in the account is gone (#2839). Under
// one hold of the account's thread lock it reads which of them the GUID store
// still records a copy of, and writes an X for the rest in one append; a COPY
// records its message's conversation under the same lock, after its copy is
// in the GUID store, so it either is counted here or puts the message back
// after. A store without a GUID store decides nothing, and nothing is
// written. onRead marks the recovery a read makes, counted apart. It answers
// the messages taken out.
func (o *Ops) LeaveConversations(box mailbox.Box, guids [][16]byte, onRead bool) map[[16]byte]bool {
	if o.cfg.Threads == nil || o.user == nil || box == nil || box.Username() != o.user.Username {
		return nil
	}
	path := threads.PathFor(o.user)
	if path == "" {
		return nil
	}
	want := map[[16]byte]bool{}
	for _, g := range guids {
		if g != ([16]byte{}) {
			want[g] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	user := o.user.Username
	// without is the messages of want the GUID store records no copy of; "no
	// copy" counts only from a store marked whole, and a store that is not
	// decides nothing (THREADS-STORE.md, "A message leaves").
	without := func() (map[[16]byte]bool, error) {
		if !box.GUIDStoreComplete(nil) {
			if onRead {
				// A read asks again at every read; only an expunge's skip is
				// a message whose leaving went unrecorded (reviewer,
				// 2026-12-07).
				return nil, nil
			}
			metricThreadLeaveSkipped.WithLabelValues("guid_store_incomplete").Add(float64(len(want)))
			if _, said := incompleteSaid.LoadOrStore(user, true); !said {
				slog.Debug(o.cfg.Protocol+": expunged messages stay in their conversations until rebuild-guid-store marks the account's GUID store whole",
					"user", user)
			}
			return nil, nil
		}
		ask := make([][16]byte, 0, len(want))
		for g := range want {
			ask = append(ask, g)
		}
		copies, err := box.GUIDCopies(ask)
		if err != nil {
			if errors.Is(err, mailbox.ErrNoGUIDStore) {
				return nil, nil
			}
			return nil, err
		}
		kept := map[[16]byte]bool{}
		for _, c := range copies {
			kept[c.GUID] = true
		}
		out := map[[16]byte]bool{}
		for g := range want {
			if !kept[g] {
				out[g] = true
			}
		}
		return out, nil
	}
	// Asked first without the lock: a batch, or a read, whose messages all
	// keep a copy takes no hold at all.
	if first, err := without(); err != nil || len(first) == 0 {
		return nil
	}
	var gone map[[16]byte]bool
	run := func(context.Context) error {
		// Asked again under the hold, where it counts.
		var err error
		if gone, err = without(); err != nil {
			return err
		}
		ids := make([]string, 0, len(gone))
		for g := range gone {
			ids = append(ids, mailbox.FormatObjectID(g))
		}
		sort.Strings(ids)
		if leaveSeam != nil {
			leaveSeam()
		}
		if _, err = o.cfg.Threads.Leave(user, path, ids); err != nil {
			return err
		}
		// The count summary rides on this hold, as on a save's: the batch
		// takes the thread lock once.
		if box == o.box {
			timeCountsWrite(countsThreadHold, o.writeCounts)
		}
		return nil
	}
	var err error
	if o.cfg.Locker != nil {
		ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), o.cfg.Protocol+"-threads-leave"), threadLockTimeout())
		defer cancel()
		err = withThreadLock(ctx, o.cfg.Locker, user, locks.Owner(user, o.user.LockID()), run)
	} else {
		err = run(context.Background())
	}
	if err != nil {
		// A later read finds the message without a copy and takes it out.
		metricThreadLeaveFailed.Inc()
		slog.Debug(o.cfg.Protocol+": expunged messages left in their conversation", "user", user, "err", err)
		return nil
	}
	if onRead {
		metricThreadLeftOnRead.Add(float64(len(gone)))
	}
	return gone
}
