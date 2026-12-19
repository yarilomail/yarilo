package file

import (
	"fmt"
	"log/slog"
	"sort"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Begin opens a transaction on one folder. Nothing is written until Commit, and
// then under one hold, as one record set in the log (#1827).
func (u *userIndex) Begin(folderID uint64) (mailbox.IndexTx, error) {
	if _, err := u.state(folderID); err != nil {
		return nil, err
	}
	return &indexTx{idx: u, folderID: folderID}, nil
}

// txOp is one queued change. The kind decides which fields carry meaning.
type txOp struct {
	kind  txKind
	uid   uint32
	meta  *mailbox.MessageMeta
	upd   mailbox.FlagsUpdate
	dirty bool
}

type txKind uint8

const (
	opExpunge txKind = iota
	opAppend
	opUpdateFlags
	opMarkDirty
)

// indexTx accumulates one command's changes. Queueing touches nothing on disk.
type indexTx struct {
	idx      *userIndex
	folderID uint64
	ops      []txOp
	done     bool
	// expect is the modseq each read record had; its ops apply only on that.
	expect map[uint32]uint64
	// carry moves the maildir stamp's directory times in the same hold.
	carry *[2]mailbox.DirTimes
}

// CarryDirTimes carries the stamp in this commit: see userIndex.CarryDirTimes.
func (t *indexTx) CarryDirTimes(pre, post mailbox.DirTimes) {
	t.carry = &[2]mailbox.DirTimes{pre, post}
}

func (t *indexTx) Expunge(uid uint32) {
	t.ops = append(t.ops, txOp{kind: opExpunge, uid: uid})
}

func (t *indexTx) Append(m *mailbox.MessageMeta) {
	t.ops = append(t.ops, txOp{kind: opAppend, meta: m})
}

func (t *indexTx) UpdateFlags(uid uint32, upd mailbox.FlagsUpdate) {
	t.ops = append(t.ops, txOp{kind: opUpdateFlags, uid: uid, upd: upd})
}

func (t *indexTx) MarkDirty(uid uint32, dirty bool) {
	t.ops = append(t.ops, txOp{kind: opMarkDirty, uid: uid, dirty: dirty})
}

// Expect makes the ops on uid apply only while its record still holds modseq;
// otherwise they are skipped and reported, and the rest still commit.
func (t *indexTx) Expect(uid uint32, modseq uint64) {
	if t.expect == nil {
		t.expect = make(map[uint32]uint64)
	}
	t.expect[uid] = modseq
}

func (t *indexTx) Rollback() { t.done = true }

// Commit writes every queued change, or none: the records reach the log in one
// append, so a torn transaction cannot be read back, and a write the log refuses
// leaves the folder as it was (#1831).
func (t *indexTx) Commit() (mailbox.TxResult, error) {
	return t.commit(nil)
}

// CommitHeld is Commit with section run first inside the same hold; see
// mailbox.HeldCommitTx.
func (t *indexTx) CommitHeld(section func(current func(uid uint32) (flags, keywords []string, ok bool)) error) (mailbox.TxResult, error) {
	return t.commit(section)
}

func (t *indexTx) commit(section func(current func(uid uint32) (flags, keywords []string, ok bool)) error) (mailbox.TxResult, error) {
	var out mailbox.TxResult
	if t.done {
		return out, fmt.Errorf("fileindex/tx: already finished")
	}
	t.done = true
	if section == nil && len(t.ops) == 0 && t.carry == nil {
		return out, nil
	}
	var gone uint32
	err := t.idx.withFolderSite(t.folderID, lockSiteTransaction, func(fs *folderState) error {
		if section != nil {
			if err := fs.loadRecords(); err != nil {
				return err
			}
			if err := section(fs.flagSetLocked); err != nil {
				return err
			}
			if len(t.ops) == 0 && t.carry == nil {
				return nil
			}
		}
		// The ops apply to fs.file before the log takes them, so the pre-image
		// is what a refused write is put back to (#1831).
		undo := fs.snapshotForTx(t.ops)
		defer undo.settle()
		fs.cacheGone = 0
		out.Skipped = t.dropUnmet(fs)
		if len(t.ops) > 0 {
			if err := t.applyAll(fs, &out); err != nil {
				fs.restore(undo)
				out = mailbox.TxResult{}
				return err
			}
			if len(out.Flags) > 0 && testInFlagCommit != nil {
				testInFlagCommit()
			}
		}
		gone = fs.cacheGone
		if t.carry != nil {
			// The ops are journalled already; a stamp left stale costs a walk.
			if cerr := fs.carryDirTimesLocked(t.carry[0], t.carry[1]); cerr != nil {
				slog.Warn("fileindex: the maildir stamp was not carried", "folder", fs.folder, "err", cerr)
			}
		}
		t.idx.compactLogIfNeeded(fs)
		return nil
	})
	if err != nil {
		return mailbox.TxResult{}, err
	}
	t.idx.noteCacheExpunged(t.folderID, gone)
	return out, nil
}

// dropUnmet removes the ops on every uid whose record is gone or moved past
// the modseq it was read at, and returns those uids, as the reference merges.
func (t *indexTx) dropUnmet(fs *folderState) []uint32 {
	if len(t.expect) == 0 {
		return nil
	}
	now := make(map[uint32]uint64, len(t.expect))
	for uid := range t.expect {
		if seq, ok := fs.recSeqOfUID(uid); ok {
			data, _ := fs.recExt(seq, extNameModSeq)
			now[uid] = decodeModseqRec(data)
		}
	}
	var skipped []uint32
	unmet := make(map[uint32]bool)
	for uid, want := range t.expect {
		if have, ok := now[uid]; !ok || have != want {
			unmet[uid] = true
			skipped = append(skipped, uid)
		}
	}
	if len(skipped) == 0 {
		return nil
	}
	kept := t.ops[:0]
	for _, op := range t.ops {
		if op.kind == opAppend || !unmet[op.uid] {
			kept = append(kept, op)
		}
	}
	t.ops = kept
	sort.Slice(skipped, func(i, j int) bool { return skipped[i] < skipped[j] })
	return skipped
}

// applyAll applies every queued op and writes them as one group. Anything it
// returns an error from leaves fs half-applied; Commit puts it back.
func (t *indexTx) applyAll(fs *folderState, out *mailbox.TxResult) error {
	var err error
	out.ModSeq, err = fs.bumpModSeqHeader()
	if err != nil {
		return err
	}
	var records [][]byte
	// Flag changes go as one batch: each message keeps its own modseq,
	// which is what CONDSTORE addresses them by.
	flags := make(map[uint32]mailbox.FlagsUpdate)
	for i := range t.ops {
		if t.ops[i].kind == opUpdateFlags {
			flags[t.ops[i].uid] = t.ops[i].upd
		}
	}
	if len(flags) > 0 {
		out.Flags = make(map[uint32]mailbox.FlagsResult, len(flags))
		recs, ferr := fs.flagsMultiLocked(flags, out.Flags)
		if ferr != nil {
			return ferr
		}
		records = append(records, recs...)
	}
	for i := range t.ops {
		op := &t.ops[i]
		if op.kind == opUpdateFlags {
			continue
		}
		recs, oerr := t.applyLocked(fs, op, out.ModSeq)
		if oerr != nil {
			return oerr
		}
		records = append(records, recs...)
	}
	if len(records) == 0 {
		return nil
	}
	if err := fs.appendMutLog(records...); err != nil {
		return err
	}
	// After the folder's write, never before it: a refused folder write must
	// leave the store without the copy (#1711, as the second reference does).
	t.trackGUIDs(fs)
	return nil
}

// trackGUIDs records this command's copies in the per-user store, in one hold:
// a transaction takes the folder once, and the store once (#1827).
func (t *indexTx) trackGUIDs(fs *folderState) {
	// The folder's own identity, not its number: the number is assigned per
	// process and names a different folder in the next one.
	folderGUID := fs.hdr.MailboxGUID
	var b guidBatch
	for i := range t.ops {
		op := &t.ops[i]
		switch op.kind {
		case opAppend:
			if op.meta.GUID == ([16]byte{}) {
				continue
			}
			b.add = append(b.add, mailbox.GUIDRecord{
				GUID:         op.meta.GUID,
				FolderGUID:   folderGUID,
				UID:          op.meta.UID,
				InternalDate: op.meta.InternalDate.Unix(),
			})
		case opExpunge:
			b.gone = append(b.gone, guidCopy{folderGUID: folderGUID, uid: op.uid})
		}
	}
	// The store is derived: a failure is logged and rebuilt, never returned,
	// because the mail is written and the client was told so.
	if err := t.idx.applyGUIDBatch(b); err != nil {
		t.idx.guidTrackFailed(fs, err)
	}
}

func (t *indexTx) applyLocked(fs *folderState, op *txOp, modseq uint64) ([][]byte, error) {
	switch op.kind {
	case opExpunge:
		return fs.expungeLocked(op.uid, modseq)
	case opAppend:
		next := fs.file.Header.NextUID
		if next == 0 {
			next = 1
		}
		if op.meta.UID == 0 {
			if next > mailbox.MaxUID {
				return nil, fmt.Errorf("fileindex/tx: next uid %d: %w", next, mailbox.ErrUIDSpaceFull)
			}
			fs.file.Header.NextUID = next + 1
			op.meta.UID = next
		} else if err := t.idx.claimIssued(fs, t.folderID, op.meta.UID); err != nil {
			return nil, err
		}
		rec, err := fs.appendLockedWith(op.meta, nil)
		if err != nil {
			return nil, err
		}
		return fs.appendLogRecords(rec)
	case opMarkDirty:
		return fs.markDirtyLocked(op.uid, op.dirty)
	}
	return nil, fmt.Errorf("fileindex/tx: unknown operation %d", op.kind)
}

// Begin on the session handle stamps the folder the way every other write does,
// then opens the transaction on the shared index beneath it.
func (h *userHandle) Begin(folderID uint64) (mailbox.IndexTx, error) {
	return h.stamped(folderID).Begin(folderID)
}

// testInFlagCommit runs inside a flag change's commit, under the folder's
// journal lock, after the records are written. Test seam.
var testInFlagCommit func()

// SetTestInFlagCommit sets the seam and returns a function clearing it.
func SetTestInFlagCommit(fn func()) func() {
	testInFlagCommit = fn
	return func() { testInFlagCommit = nil }
}

// flagSetLocked is uid's flags and keywords as the held record has them.
func (fs *folderState) flagSetLocked(uid uint32) (flags, keywords []string, ok bool) {
	i, ok := fs.recSeqOfUID(uid)
	if !ok {
		return nil, nil, false
	}
	flags = indexFlagsToIMAP(uint8(fs.recFlags(i)))
	if data, ok := fs.recExt(i, extNameKeywords); ok {
		keywords = keywordsFromBitmask(fs.keywords, decodeKeywordsRec(data))
	}
	return flags, keywords, true
}
