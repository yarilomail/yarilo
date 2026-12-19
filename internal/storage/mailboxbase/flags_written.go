package mailboxbase

import (
	"log/slog"
	"slices"
	"sort"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// FlagsWritten records settled flags where the driver keeps them, marking a
// record dirty when its write does not land. Best effort (#1724).
//
// What lands is the set the index holds when the write is made, not the set
// the caller committed: two changes of one message commit in order, but their
// writes to storage need not run in that order, and the later write must not
// put back the earlier set (#2937).
func FlagsWritten(idx mailbox.UserIndex, box mailbox.UserMailbox, folderID uint64, folder string, writes []mailbox.FlagWrite) []mailbox.FlagWriteResult {
	named := make([]mailbox.FlagWrite, 0, len(writes))
	for _, w := range writes {
		if w.Filename != "" {
			named = append(named, w)
		}
	}
	if len(named) == 0 {
		return nil
	}
	write := flagStoreWrite(mailbox.Driver(box), folder)
	if write == nil {
		return nil
	}
	pre, stamped := dirTimes(box, folder)
	results := writeInCommitOrder(idx, folderID, folder, named, write)
	// One transaction for the command's marks: a call per message took the
	// index lock per message, which was 1633 of 3318 acquisitions (#1809).
	tx, terr := idx.Begin(folderID)
	if terr != nil {
		slog.Warn("mailbox: could not open the index to record which flags landed",
			"folder", folder, "err", terr)
	}
	for _, res := range results {
		if res.Err != nil {
			slog.Warn("mailbox: could not record flags in storage",
				"user", box.Username(), "folder", folder, "uid", res.UID, "err", res.Err)
		}
		if terr == nil {
			tx.MarkDirty(res.UID, res.Err != nil)
		}
	}
	if terr == nil {
		carryInTx(box, folder, tx, pre, stamped)
		defer tx.Rollback()
		if _, cerr := tx.Commit(); cerr != nil {
			slog.Warn("mailbox: could not record which flags landed",
				"folder", folder, "err", cerr)
		}
	}
	return results
}

// flagStoreWrite is the driver's write of a batch of flag sets, or nil when
// the driver keeps flags in the index alone.
func flagStoreWrite(driver any, folder string) func([]mailbox.FlagWrite) []mailbox.FlagWriteResult {
	switch w := driver.(type) {
	case mailbox.FlagWriterMulti:
		// The batch form takes the folder lock once, not once per message (#1623).
		return func(writes []mailbox.FlagWrite) []mailbox.FlagWriteResult { return w.WriteFlagsMulti(folder, writes) }
	case mailbox.FlagWriter:
		return func(writes []mailbox.FlagWrite) []mailbox.FlagWriteResult {
			out := make([]mailbox.FlagWriteResult, len(writes))
			for i, fw := range writes {
				name, err := w.WriteFlags(folder, fw.Filename, fw.Flags, fw.Keywords)
				out[i] = mailbox.FlagWriteResult{UID: fw.UID, Filename: name, Err: err}
			}
			return out
		}
	}
	return nil
}

// beforeFlagStoreWrite is a test seam: it runs before each write to storage,
// so a test can put two writers' writes in the order it wants.
var beforeFlagStoreWrite func(folder string)

// writeInCommitOrder writes each message's set as the index holds it, then
// reads the index again and writes once more any message whose set moved
// meanwhile. A change that commits after a write is read is either seen by
// that read's check or written by its own writer afterwards, so the last
// write of every message carries the last committed set, in whatever order
// the writers reach storage. The index is read with no store lock held, so
// the lock order stays the one every path keeps. A message the index no
// longer holds is not written. If the index cannot be read, the caller's own
// sets are written, as before.
func writeInCommitOrder(idx mailbox.UserIndex, folderID uint64, folder string, named []mailbox.FlagWrite,
	write func([]mailbox.FlagWrite) []mailbox.FlagWriteResult) []mailbox.FlagWriteResult {
	uids := make([]uint32, len(named))
	for i, w := range named {
		uids[i] = w.UID
	}
	now, err := indexedSets(idx, folderID, uids)
	if err != nil {
		slog.Warn("mailbox: could not read the index before writing flags to storage, writing the committed sets",
			"folder", folder, "err", err)
		if beforeFlagStoreWrite != nil {
			beforeFlagStoreWrite(folder)
		}
		return write(named)
	}
	last := make(map[uint32]mailbox.FlagWriteResult, len(named))
	pending := named
	for len(pending) > 0 {
		batch := make([]mailbox.FlagWrite, 0, len(pending))
		for _, w := range pending {
			if m, ok := now[w.UID]; ok {
				w.Flags, w.Keywords = m.Flags, m.Keywords
				batch = append(batch, w)
			}
		}
		if len(batch) == 0 {
			break
		}
		if beforeFlagStoreWrite != nil {
			beforeFlagStoreWrite(folder)
		}
		for _, res := range write(batch) {
			last[res.UID] = res
		}
		after, err := indexedSets(idx, folderID, uids)
		if err != nil {
			slog.Warn("mailbox: could not read the index after writing flags to storage",
				"folder", folder, "err", err)
			break
		}
		var moved []mailbox.FlagWrite
		for _, w := range batch {
			m, ok := after[w.UID]
			if !ok || sameSet(m, w) {
				continue
			}
			if res := last[w.UID]; res.Err == nil && res.Filename != "" {
				w.Filename = res.Filename
			}
			moved = append(moved, w)
		}
		pending, now = moved, after
	}
	out := make([]mailbox.FlagWriteResult, 0, len(last))
	for _, w := range named {
		if res, ok := last[w.UID]; ok {
			out = append(out, res)
		}
	}
	return out
}

// indexedSets is each uid's record as the index holds it now.
func indexedSets(idx mailbox.UserIndex, folderID uint64, uids []uint32) (map[uint32]*mailbox.MessageMeta, error) {
	sorted := slices.Clone(uids)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var set mailbox.SeqSet
	for _, u := range sorted {
		if n := len(set); n > 0 && set[n-1].To+1 >= u {
			if u > set[n-1].To {
				set[n-1].To = u
			}
			continue
		}
		set = append(set, mailbox.SeqRange{From: u, To: u})
	}
	metas, err := idx.GetMessages(folderID, set)
	if err != nil {
		return nil, err
	}
	out := make(map[uint32]*mailbox.MessageMeta, len(metas))
	for _, m := range metas {
		out[m.UID] = m
	}
	return out, nil
}

// sameSet reports whether the record holds the flags and keywords w wrote.
func sameSet(m *mailbox.MessageMeta, w mailbox.FlagWrite) bool {
	eq := func(a, b []string) bool {
		a, b = slices.Clone(a), slices.Clone(b)
		slices.Sort(a)
		slices.Sort(b)
		return slices.Equal(a, b)
	}
	return eq(m.Flags, w.Flags) && eq(m.Keywords, w.Keywords)
}

// SetTestBeforeFlagStoreWrite sets the seam that runs before each write of
// flags to storage and answers the restore. Tests only.
func SetTestBeforeFlagStoreWrite(fn func(folder string)) func() {
	prev := beforeFlagStoreWrite
	beforeFlagStoreWrite = fn
	return func() { beforeFlagStoreWrite = prev }
}
