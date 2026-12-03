package mailops

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/yarilomail/yarilo/v2/internal/storage/foldercounts"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The count summary (#2812): a write that changes a personal folder's count
// marks it, and the marks are written as rows once per command, under the
// account's thread lock, each row read again from the index under the lock so
// it never goes back to a state a later writer replaced.

func storeRoot(box mailbox.Box) string {
	if r, ok := box.(interface{ StoreRoot() string }); ok {
		return r.StoreRoot()
	}
	return ""
}

// markCounted notes a count-changing commit to a folder of the user's own box.
func (o *Ops) markCounted(box mailbox.Box, folder string, ev locks.EventType) {
	if ev != locks.EventDelivered && ev != locks.EventExpunged {
		return
	}
	if box == nil || box != o.box || folder == "" {
		return
	}
	if o.counted == nil {
		o.counted = map[string]bool{}
	}
	o.counted[folder] = true
}

// markDropped notes a deleted folder, whose row must go.
func (o *Ops) markDropped(box mailbox.Box, folder string) {
	if box != o.box {
		return
	}
	if o.dropped == nil {
		o.dropped = map[string]bool{}
	}
	o.dropped[folder] = true
}

// markRenamed drops the whole summary: a rename moves the folder's children
// too, whose names it cannot spell without the separator, and renames are rare.
func (o *Ops) markRenamed(box mailbox.Box) {
	if box == o.box {
		o.dropAll = true
	}
}

// FlushCounts writes the marked folders' rows under the account's thread lock;
// a command calls it once at its end. Nothing marked costs nothing.
func (o *Ops) FlushCounts() {
	if len(o.counted) == 0 && len(o.dropped) == 0 && !o.dropAll {
		return
	}
	if o.cfg.Locker == nil || o.user == nil {
		o.writeCounts()
		return
	}
	user := o.user.Username
	ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), o.cfg.Protocol+"-counts"), threadLockTimeout)
	defer cancel()
	err := withThreadLock(ctx, o.cfg.Locker, user, locks.Owner(user, o.user.LockID()), func(context.Context) error {
		o.writeCounts()
		return nil
	})
	if err != nil {
		// The rows stay as they were: a folder whose row is behind is right
		// again at its next write, and a recount sets every row.
		slog.Warn(o.cfg.Protocol+": folder count summary not updated", "user", user, "err", err)
		o.counted, o.dropped, o.dropAll = nil, nil, false
	}
}

// writeCounts writes the marks; the caller holds the account's thread lock.
func (o *Ops) writeCounts() {
	counted, dropped, dropAll := o.counted, o.dropped, o.dropAll
	o.counted, o.dropped, o.dropAll = nil, nil, false
	dir := storeRoot(o.box)
	if dir == "" {
		return
	}
	if dropAll {
		if err := foldercounts.Drop(dir); err != nil {
			slog.Warn(o.cfg.Protocol+": folder count summary not dropped", "dir", dir, "err", err)
		}
		return
	}
	counter, ok := mailbox.Counting(o.box).(mailbox.FolderCounter)
	set := map[string]*foldercounts.Row{}
	for f := range dropped {
		set[f] = nil
	}
	for f := range counted {
		set[f] = nil
		if !ok {
			continue
		}
		fc, err := counter.CountFolder(f)
		// A folder whose aggregate does not vouch for every record is counted
		// from its index, fill included, until a write finds it whole.
		if err != nil || !fc.SizelessListed || len(fc.Sizeless) > 0 || fc.Folder == nil {
			continue
		}
		var highest uint32
		if fc.Folder.NextUID > 0 {
			highest = fc.Folder.NextUID - 1
		}
		set[f] = &foldercounts.Row{VSize: fc.VSize, Messages: fc.Messages, HighestUID: highest}
	}
	if err := foldercounts.Update(dir, set); err != nil {
		slog.Warn(o.cfg.Protocol+": folder count summary not written", "dir", dir, "err", err)
	}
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
