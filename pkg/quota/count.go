package quota

import (
	"github.com/yarilomail/yarilo/v2/internal/storage/foldercounts"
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
//
// A folder with a row in the account's count summary is taken from the row
// (#2812): every reader of the quota counts the same way as the delivery.
func CountUsage(box mailbox.Box, folders []string, limits Limits) Usage {
	return countUsage(box, folders, limits, SummaryRows(box))
}

// CountUsageWithRows is CountUsage over rows the caller read with SummaryRows
// and took out of it the folders whose rows it knows to be behind.
func CountUsageWithRows(box mailbox.Box, folders []string, limits Limits, rows map[string]foldercounts.Row) Usage {
	u, _ := countUsageMissing(box, folders, limits, rows)
	return u
}

// CountUsageMissing is CountUsageWithRows that also names the folders it
// counted from their index, having no row, so the caller can have their rows
// written (#2814).
func CountUsageMissing(box mailbox.Box, folders []string, limits Limits, rows map[string]foldercounts.Row) (Usage, []string) {
	return countUsageMissing(box, folders, limits, rows)
}

// CountUsageFromIndexes is CountUsage without the summary, for a recount that
// rebuilds the folders' aggregates and must answer what they now hold.
func CountUsageFromIndexes(box mailbox.Box, folders []string, limits Limits) Usage {
	return countUsage(box, folders, limits, nil)
}

// SummaryRows is box's folder count summary, empty where the store keeps none.
func SummaryRows(box mailbox.Box) map[string]foldercounts.Row {
	if r, ok := box.(interface{ StoreRoot() string }); ok && r.StoreRoot() != "" {
		return foldercounts.Read(r.StoreRoot())
	}
	return nil
}

func countUsage(box mailbox.Box, folders []string, limits Limits, rows map[string]foldercounts.Row) Usage {
	u, _ := countUsageMissing(box, folders, limits, rows)
	return u
}

func countUsageMissing(box mailbox.Box, folders []string, limits Limits, rows map[string]foldercounts.Row) (Usage, []string) {
	// Counting settles nothing: it needs the folder's id and the index behind
	// it, and a session box would walk the store for every folder it opens.
	box = mailbox.Counting(box)
	var u Usage
	var missing []string
	fromRows := 0
	defer func() { foldercounts.Counted(fromRows, len(folders)-fromRows) }()
	for _, name := range folders {
		if _, ignore := limits.EffectiveLimits(name); ignore {
			continue
		}
		if r, ok := rows[name]; ok {
			fromRows++
			u.StorageBytes += int64(r.VSize)
			u.Messages += int64(r.Messages)
			continue
		}
		MetricFoldersOpened.Inc()
		bytes, msgs, ok := folderUsage(box, name)
		if !ok {
			continue
		}
		u.StorageBytes += int64(bytes)
		u.Messages += int64(msgs)
		missing = append(missing, name)
	}
	return u, missing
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
