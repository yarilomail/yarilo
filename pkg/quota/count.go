package quota

import (
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// FolderVSizer is the slice of the index a count needs: a folder's aggregate
// virtual size. The folder is opened through the box (#1715).
type FolderVSizer interface {
	FolderVSize(folderID uint64) (bytes uint64, messages uint32, err error)
}

// CountUsage sums the index-derived aggregate virtual size and message count
// across the given folders - the authoritative quota usage (the count backend).
// Folders configured as "ignore" by limits are skipped so their messages do not
// count toward quota. Unreadable or absent folders are skipped rather than
// failing the whole read, mirroring how the aggregate self-heals: a transient
// per-folder error must not deny service on the user-wide total.
func CountUsage(box mailbox.Box, folders []string, limits Limits) Usage {
	// Counting settles nothing: it needs the folder's id and the index behind
	// it, and a session box would walk the store for every folder it opens.
	box = mailbox.Counting(box)
	var u Usage
	for _, name := range folders {
		if _, ignore := limits.EffectiveLimits(name); ignore {
			continue
		}
		MetricFoldersOpened.Inc()
		bytes, msgs, ok := folderUsage(box, name)
		if !ok {
			continue
		}
		u.StorageBytes += int64(bytes)
		u.Messages += int64(msgs)
	}
	return u
}

// folderUsage reads one folder's size and count, in one read of its index
// where the box can (#2722).
func folderUsage(box mailbox.Box, name string) (uint64, uint32, bool) {
	if c, ok := box.(mailbox.FolderCounter); ok {
		fc, err := c.CountFolder(name)
		return fc.VSize, fc.Messages, err == nil
	}
	f, err := box.Folder(name, 0)
	if err != nil {
		return 0, 0, false
	}
	md, err := box.Metadata(f.ID)
	if err != nil {
		return 0, 0, false
	}
	return md.VSize, md.Messages, true
}
