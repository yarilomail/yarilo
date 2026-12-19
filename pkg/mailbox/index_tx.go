package mailbox

// IndexTx accumulates one command's changes and writes them once: one hold, one
// record set in the log, one modseq bump, all or nothing (#1827).
type IndexTx interface {
	// Expunge removes the record for uid. A uid the folder does not hold is
	// not an error: another session may have expunged it first.
	Expunge(uid uint32)

	// Append records a message. A zero m.UID is allocated at commit, in the
	// same hold, and written back into m.
	Append(m *MessageMeta)

	// UpdateFlags queues one message's flag change. The resulting set is
	// resolved at commit against the record the hold finds, and reported back.
	UpdateFlags(uid uint32, upd FlagsUpdate)

	// Expect makes the ops on uid apply only while its record holds modseq;
	// otherwise they are skipped and named in TxResult.Skipped.
	Expect(uid uint32, modseq uint64)

	// MarkDirty flags a record whose flags did not reach storage, or clears
	// the mark. Part of the flag update, not a write after it (#1809).
	MarkDirty(uid uint32, dirty bool)

	// Commit writes everything queued, or nothing.
	Commit() (TxResult, error)

	// Rollback discards the transaction. Safe after Commit, where it does
	// nothing, so a deferred Rollback is the ordinary shape.
	Rollback()
}

// TxResult is the folder's modseq after the write and the settled flags of
// every message the transaction changed, which a delta is known by only then.
type TxResult struct {
	ModSeq uint64
	Flags  map[uint32]FlagsResult
	// Skipped are the uids whose ops were dropped: the record was gone or had
	// moved past the modseq the transaction read it at.
	Skipped []uint32
}

// HeldCommitTx is an IndexTx whose commit runs section inside its hold,
// before its ops apply. section reads each record's flag set as the hold
// finds it and may queue more ops on the transaction, which the same hold
// writes: what is read, what is done with it and what is recorded about it
// are one critical section for every process (#2937).
type HeldCommitTx interface {
	IndexTx
	CommitHeld(section func(current func(uid uint32) (flags, keywords []string, ok bool)) error) (TxResult, error)
}
