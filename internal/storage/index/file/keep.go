package file

import (
	"container/list"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// KeepIdle is how a user's index outlives its last handle (#2766). A delivery
// is that index's only holder, so without it every delivery opens every folder
// the quota counts from disk again. Zero Timeout closes at the last handle.
type KeepIdle struct {
	// Timeout is how long an index nobody holds stays for the next open.
	Timeout time.Duration
	// Users caps the indexes kept idle at once, oldest closed first.
	Users int
	// Folders caps the folder states those indexes hold together: each holds
	// up to two fds and its header, so this is the bound on both.
	Folders int
}

// SetKeepIdle is WithKeepIdle for a Backend already built, before its first
// handle closes: one process opts in to what its index is shared by.
func (b *Backend) SetKeepIdle(k KeepIdle) {
	b.usersMu.Lock()
	b.keep = k
	b.usersMu.Unlock()
}

// WithKeepIdle keeps a user's index open for k.Timeout after its last handle
// closes, within k.Users and k.Folders.
func WithKeepIdle(k KeepIdle) Option {
	return func(b *Backend) { b.keep = k }
}

var (
	metricKeptUsers = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "fileindex_kept_user_total",
		Help: "User indexes kept open after their last handle, by event: kept, reused, closed_timeout, closed_users, closed_folders, closed_stop.",
	}, []string{"event"})
	metricKeptIdle = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "fileindex_kept_users_idle",
		Help: "User indexes kept open that no handle holds now.",
	})
	// metricOpenedFromDisk counts folder states built from disk: the first
	// open of a folder by a user index, which a kept index spares the next
	// delivery.
	metricOpenedFromDisk = promauto.NewCounter(prometheus.CounterOpts{
		Name: "fileindex_folder_opened_from_disk_total",
		Help: "Folder index states built from disk: a folder's first open by a user index.",
	})
)

// idleEntry is where a kept index waits: its place in the idle list, since
// when, and how many folder states it held when its last handle closed.
type idleEntry struct {
	elem    *list.Element
	since   time.Time
	folders int
}

// release is the last handle of key closing: the index is kept idle, or closed
// at once when keeping is off. It returns what the caller closes outside
// usersMu; the lock is held on entry and released here.
func (b *Backend) release(key string, ref *refUserIndex) []*userIndex {
	if b.keep.Timeout <= 0 {
		delete(b.users, key)
		b.usersMu.Unlock()
		return []*userIndex{ref.ui}
	}
	ref.ui.mu.Lock()
	n := len(ref.ui.open)
	ref.ui.mu.Unlock()
	ref.idle = &idleEntry{since: b.clock(), folders: n}
	ref.idle.elem = b.idle.PushBack(key)
	b.idleFolders += n
	metricKeptUsers.WithLabelValues("kept").Inc()
	metricKeptIdle.Set(float64(b.idle.Len()))
	closing := b.evictLocked()
	b.armSweepLocked()
	b.usersMu.Unlock()
	return closing
}

// reuseLocked takes a kept index back for a new handle.
func (b *Backend) reuseLocked(ref *refUserIndex) {
	if ref.idle == nil {
		return
	}
	b.idle.Remove(ref.idle.elem)
	b.idleFolders -= ref.idle.folders
	ref.idle = nil
	metricKeptUsers.WithLabelValues("reused").Inc()
	metricKeptIdle.Set(float64(b.idle.Len()))
}

// dropLocked removes the oldest idle index from the cache and returns it.
func (b *Backend) dropLocked(reason string) *userIndex {
	key := idleKey(b.idle.Front())
	b.idle.Remove(b.idle.Front())
	ref := b.users[key]
	delete(b.users, key)
	b.idleFolders -= ref.idle.folders
	ref.idle = nil
	metricKeptUsers.WithLabelValues(reason).Inc()
	metricKeptIdle.Set(float64(b.idle.Len()))
	return ref.ui
}

// evictLocked closes, oldest first, what is past its time or over a bound.
func (b *Backend) evictLocked() []*userIndex {
	var out []*userIndex
	now := b.clock()
	for b.idle.Len() > 0 {
		front := b.users[idleKey(b.idle.Front())]
		switch {
		case now.Sub(front.idle.since) >= b.keep.Timeout:
			out = append(out, b.dropLocked("closed_timeout"))
		case b.keep.Users > 0 && b.idle.Len() > b.keep.Users:
			out = append(out, b.dropLocked("closed_users"))
		case b.keep.Folders > 0 && b.idleFolders > b.keep.Folders:
			out = append(out, b.dropLocked("closed_folders"))
		default:
			return out
		}
	}
	return out
}

// armSweepLocked sets the one timer that closes the oldest idle index when its
// time is up; the timer re-arms itself for the next one.
func (b *Backend) armSweepLocked() {
	if b.idle.Len() == 0 || b.sweepArmed {
		return
	}
	front := b.users[idleKey(b.idle.Front())]
	b.sweepArmed = true
	b.timer(b.keep.Timeout-b.clock().Sub(front.idle.since), b.sweep)
}

func (b *Backend) sweep() {
	b.usersMu.Lock()
	b.sweepArmed = false
	closing := b.evictLocked()
	b.armSweepLocked()
	b.usersMu.Unlock()
	closeAll(closing)
}

// CloseIdle closes every kept index nobody holds, for a process that stops.
func (b *Backend) CloseIdle() {
	b.usersMu.Lock()
	var closing []*userIndex
	for b.idle.Len() > 0 {
		closing = append(closing, b.dropLocked("closed_stop"))
	}
	b.usersMu.Unlock()
	closeAll(closing)
}

func (b *Backend) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

func (b *Backend) timer(d time.Duration, f func()) {
	if b.after != nil {
		b.after(d, f)
		return
	}
	time.AfterFunc(d, f)
}

// idleKey is the cache key an idle list element holds.
func idleKey(e *list.Element) string {
	k, _ := e.Value.(string)
	return k
}

func closeAll(uis []*userIndex) {
	for _, ui := range uis {
		_ = ui.Close()
	}
}
