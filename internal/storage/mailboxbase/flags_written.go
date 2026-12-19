package mailboxbase

import (
	"log/slog"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// FlagsWritten records settled flags where the driver keeps them, marking a
// record dirty when its write does not land. Best effort (#1724).
//
// On a store that offers it, reading each message's set, renaming to it and
// clearing the dirty mark are one critical section under the index hold:
// a later commit marks the record dirty again and its own writer follows, so
// the mark is never cleared for a set the name does not carry, and a sync
// never meets an older name over a clean record (#2937). The store's own
// locks come first and the index last, the order a save and a sync keep.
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
	if beforeFlagStoreWrite != nil {
		beforeFlagStoreWrite(folder)
	}
	driver := mailbox.Driver(box)
	if held, ok := driver.(mailbox.FlagWriterHeld); ok {
		if results, ok := flagsWrittenHeld(idx, box, held, folderID, folder, named); ok {
			return results
		}
	}
	return flagsWrittenAfter(idx, box, driver, folderID, folder, named)
}

// flagsWrittenHeld is the one critical section; ok is false when the index
// cannot hold one, and the caller falls back.
func flagsWrittenHeld(idx mailbox.UserIndex, box mailbox.UserMailbox, held mailbox.FlagWriterHeld,
	folderID uint64, folder string, named []mailbox.FlagWrite) ([]mailbox.FlagWriteResult, bool) {
	tx, err := idx.Begin(folderID)
	if err != nil {
		slog.Warn("mailbox: could not open the index to write flags to storage",
			"folder", folder, "err", err)
		return nil, true
	}
	defer tx.Rollback()
	htx, ok := tx.(mailbox.HeldCommitTx)
	if !ok {
		return nil, false
	}
	var results []mailbox.FlagWriteResult
	werr := held.WriteFlagsHeld(folder, func(write func([]mailbox.FlagWrite) []mailbox.FlagWriteResult) error {
		_, cerr := htx.CommitHeld(func(current func(uint32) ([]string, []string, bool)) error {
			pre, stamped := dirTimes(box, folder)
			batch := make([]mailbox.FlagWrite, 0, len(named))
			for _, w := range named {
				// A message the index no longer holds is not written.
				if flags, keywords, ok := current(w.UID); ok {
					w.Flags, w.Keywords = flags, keywords
					batch = append(batch, w)
				}
			}
			if inFlagStoreWrite != nil {
				inFlagStoreWrite(folder)
			}
			results = write(batch)
			for _, res := range results {
				if res.Err != nil {
					slog.Warn("mailbox: could not record flags in storage",
						"user", box.Username(), "folder", folder, "uid", res.UID, "err", res.Err)
				}
				tx.MarkDirty(res.UID, res.Err != nil)
			}
			carryInTx(box, folder, tx, pre, stamped)
			return nil
		})
		return cerr
	})
	if werr != nil {
		slog.Warn("mailbox: could not write flags to storage", "folder", folder, "err", werr)
	}
	return results, true
}

// flagsWrittenAfter is the write for a store with no held form: the caller's
// sets, then the marks in a transaction of their own.
func flagsWrittenAfter(idx mailbox.UserIndex, box mailbox.UserMailbox, driver any,
	folderID uint64, folder string, named []mailbox.FlagWrite) []mailbox.FlagWriteResult {
	pre, stamped := dirTimes(box, folder)
	var results []mailbox.FlagWriteResult
	switch w := driver.(type) {
	case mailbox.FlagWriterMulti:
		// The batch form takes the folder lock once, not once per message (#1623).
		results = w.WriteFlagsMulti(folder, named)
	case mailbox.FlagWriter:
		results = make([]mailbox.FlagWriteResult, len(named))
		for i, fw := range named {
			name, err := w.WriteFlags(folder, fw.Filename, fw.Flags, fw.Keywords)
			results[i] = mailbox.FlagWriteResult{UID: fw.UID, Filename: name, Err: err}
		}
	default:
		return nil
	}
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

// beforeFlagStoreWrite and inFlagStoreWrite are test seams: the first runs
// before a write takes any lock, so a test can order two writers; the second
// inside the held section, after the sets are read and before the renames.
var beforeFlagStoreWrite, inFlagStoreWrite func(folder string)

// SetTestBeforeFlagStoreWrite sets the first seam and answers the restore.
// Tests only.
func SetTestBeforeFlagStoreWrite(fn func(folder string)) func() {
	prev := beforeFlagStoreWrite
	beforeFlagStoreWrite = fn
	return func() { beforeFlagStoreWrite = prev }
}

// SetTestInFlagStoreWrite sets the second seam and answers the restore.
// Tests only.
func SetTestInFlagStoreWrite(fn func(folder string)) func() {
	prev := inFlagStoreWrite
	inFlagStoreWrite = fn
	return func() { inFlagStoreWrite = prev }
}
