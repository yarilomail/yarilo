package mailboxbase

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/msgcache"
	"github.com/yarilomail/yarilo/v2/internal/storage/idxrebuild"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// boxTx remembers the modseq each record was read at, so a change applies to
// the record as read and is skipped once it moved (#1805).
type boxTx struct {
	b        *Box
	folderID uint64
	tx       mailbox.IndexTx
	seen     map[uint32]uint64
	expected map[uint32]bool
}

// Begin opens one command's changes to a folder; nothing is held until Commit.
func (b *Box) Begin(folderID uint64) (mailbox.BoxTx, error) {
	tx, err := b.index.Begin(folderID)
	if err != nil {
		return nil, err
	}
	return &boxTx{b: b, folderID: folderID, tx: tx, seen: map[uint32]uint64{}, expected: map[uint32]bool{}}, nil
}

// Messages reads under the folder's lock, as a read that decides a write must
// (#1249), and holds nothing after it.
func (t *boxTx) Messages(set mailbox.SeqSet) ([]*mailbox.MessageMeta, error) {
	msgs, err := t.b.index.GetMessages(t.folderID, set)
	for _, m := range msgs {
		t.seen[m.UID] = m.ModSeq
	}
	return msgs, err
}

// expect ties the changes on uid to the modseq it was read at, once.
func (t *boxTx) expect(uid uint32) {
	if ms, ok := t.seen[uid]; ok && !t.expected[uid] {
		t.tx.Expect(uid, ms)
		t.expected[uid] = true
	}
}

func (t *boxTx) UpdateFlags(uid uint32, upd mailbox.FlagsUpdate) {
	t.expect(uid)
	t.tx.UpdateFlags(uid, upd)
}

func (t *boxTx) Expunge(uid uint32) {
	t.expect(uid)
	t.tx.Expunge(uid)
}

func (t *boxTx) Append(m *mailbox.MessageMeta)     { t.tx.Append(m) }
func (t *boxTx) MarkDirty(uid uint32, dirty bool)  { t.tx.MarkDirty(uid, dirty) }
func (t *boxTx) Commit() (mailbox.TxResult, error) { return t.tx.Commit() }
func (t *boxTx) Rollback()                         { t.tx.Rollback() }

// CarryDirTimes passes the stamp's carry to an index transaction that takes it.
func (t *boxTx) CarryDirTimes(pre, post mailbox.DirTimes) {
	if c, ok := t.tx.(mailbox.DirCarryTx); ok {
		c.CarryDirTimes(pre, post)
	}
}

// unlockedReader is an index whose files prove their own freshness, so a read
// that only answers a client skips the cross-process lock (#1249).
type unlockedReader interface {
	KeywordsUnlocked(folderID uint64) ([]string, error)
}

// Vanished decides and reads under the index's folder lock: a fold between a
// floor check and the read would shorten an answer marked whole (#2664).
func (b *Box) Vanished(folderID uint64, sinceModSeq uint64) ([]uint32, bool, error) {
	return b.index.Vanished(folderID, sinceModSeq)
}

func (b *Box) Keywords(folderID uint64) ([]string, error) {
	if u, ok := b.index.(unlockedReader); ok {
		return u.KeywordsUnlocked(folderID)
	}
	return b.index.Keywords(folderID)
}

// CreateFolder writes the index with the folder, so the first open is not taken
// for a lost one; an index not written now is written by that open (#1608).
func (b *Box) CreateFolder(name string, uidValidity uint32) {
	fc, ok := b.index.(mailbox.FolderCreator)
	if !ok {
		return
	}
	if _, err := fc.CreateFolder(name, uidValidity); err != nil {
		slog.Warn("mailbox: folder index not created with the folder", "user", b.store.Username(), "folder", name, "err", err)
	}
}

// Delete removes the folder and then its index state: the folder is gone once
// the store says so, and an index left behind is logged, not returned.
func (b *Box) Delete(name string) error {
	if d, ok := b.index.(mailbox.AfterStoreDeleter); ok {
		return d.DeleteFolderAfter(name, func() error { return b.store.Delete(name) })
	}
	if err := b.store.Delete(name); err != nil {
		return err
	}
	if err := b.index.DeleteFolder(name); err != nil {
		slog.Warn("mailbox: folder index left after delete", "user", b.store.Username(), "folder", name, "err", err)
	}
	return nil
}

// ClearDeleted removes what an interrupted delete left in the index of a folder
// the store does not have, before its name is used again (#3152).
func (b *Box) ClearDeleted(name string) error {
	c, ok := b.index.(mailbox.DeletedClearer)
	if !ok {
		return nil
	}
	return c.ClearDeleted(name, func() (bool, error) { return b.store.FolderExists(name) })
}

// DeleteEmpty removes the folder only while it holds no message: the store's
// save hold, then the index's, then the count, then the removal of both, so
// a save lands before the count or fails after the removal (#2838). It
// answers ErrFolderNotEmpty when a message is there. A store or index
// without the holds deletes as Delete does.
func (b *Box) DeleteEmpty(f *mailbox.Folder, name string) error {
	sec, sok := mailbox.Driver(b.store).(mailbox.DeleteSectioner)
	del, dok := b.index.(mailbox.EmptyFolderDeleter)
	if !sok || !dok || f == nil {
		return b.Delete(name)
	}
	return sec.DeleteSection(name, func(remove func() error) error {
		return del.DeleteFolderIfEmpty(f.ID, name, remove)
	})
}

// Rename moves the folder and then its index state and identity; once the
// store has moved it, an index left behind is logged, not returned.
// Rename renames one folder in the store and the index. A child its parent's
// rename already moved in a store that nests it is where it goes on disk; its
// index still is not, and goes now (#2929).
func (b *Box) Rename(oldName, newName string) error {
	if err := b.ClearDeleted(newName); err != nil {
		return err
	}
	if err := b.store.Rename(oldName, newName); err != nil && !b.movedWithParent(oldName, newName) {
		return err
	}
	if err := b.index.RenameFolder(oldName, newName); err != nil {
		slog.Warn("mailbox: folder index not moved with the folder", "user", b.store.Username(),
			"from", oldName, "to", newName, "err", err)
		return nil
	}
	b.stampRename(newName)
	return nil
}

// stampRename records when the folder was renamed, as the reference does on
// every rename: an expunge rule counts a message's age from it, so a folder
// renamed into a rule's place is not emptied at once.
func (b *Box) stampRename(name string) {
	rs, ok := b.index.(mailbox.RenameStamped)
	if !ok {
		return
	}
	f, err := b.index.OpenFolder(name, 0)
	if err == nil {
		err = rs.SetRenameStamp(f.ID, uint32(renameNow().Unix()))
	}
	if err != nil {
		slog.Warn("mailbox: folder rename not stamped in its index", "user", b.store.Username(),
			"folder", name, "err", err)
	}
}

// renameNow is the rename's time. Test seam.
var renameNow = time.Now

// RenameStamp is when the folder was last renamed, from an index that keeps it.
func (b *Box) RenameStamp(folderID uint64) (uint32, bool) {
	if rs, ok := b.index.(mailbox.RenameStamped); ok {
		return rs.RenameStamp(folderID)
	}
	return 0, false
}

// SetRenameStamp records it, for an index that keeps it.
func (b *Box) SetRenameStamp(folderID uint64, at uint32) error {
	if rs, ok := b.index.(mailbox.RenameStamped); ok {
		return rs.SetRenameStamp(folderID, at)
	}
	return nil
}

// OldestMessages reads the folder's first n records in uid order; an index
// that cannot read part of a folder reads all of it.
func (b *Box) OldestMessages(folderID uint64, n int) ([]*mailbox.MessageMeta, error) {
	if o, ok := b.index.(mailbox.OldestReader); ok {
		return o.OldestMessages(folderID, n)
	}
	msgs, err := ReadMessages(b.index, folderID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil || len(msgs) <= n {
		return msgs, err
	}
	return msgs[:n], nil
}

// movedWithParent reports a folder the store holds under newName and no
// longer under oldName.
func (b *Box) movedWithParent(oldName, newName string) bool {
	gone, err := b.store.FolderExists(oldName)
	if err != nil || gone {
		return false
	}
	there, err := b.store.FolderExists(newName)
	return err == nil && there
}

// HierarchySeparator is the store's (mailbox.HierarchySeparated); empty for a
// store that does not say.
func (b *Box) HierarchySeparator() string {
	if hs, ok := mailbox.Driver(b.store).(mailbox.HierarchySeparated); ok {
		return hs.HierarchySeparator()
	}
	return ""
}

func (b *Box) Metadata(folderID uint64) (mailbox.FolderMetadata, error) {
	vsize, msgs, err := b.index.FolderVSize(folderID)
	return mailbox.FolderMetadata{VSize: vsize, Messages: msgs}, err
}

// RecordExists reports whether the folder still holds uid; an unreadable index
// answers yes, so a real fault is not taken for an expunge.
func (b *Box) RecordExists(folderID uint64, uid uint32) bool {
	msgs, err := b.index.GetMessages(folderID, mailbox.SeqSet{{From: uid, To: uid}})
	if err != nil {
		return true
	}
	for _, m := range msgs {
		if m.UID == uid {
			return true
		}
	}
	return false
}

func (b *Box) RebuildFolder(f *mailbox.Folder) (int, error) {
	st, err := idxrebuild.RebuildFolder(b, b.index, f)
	return st.UIDsAssigned + st.UIDsPreserved, err
}

func (b *Box) BackfillGUIDs(f *mailbox.Folder, name string) error {
	return idxrebuild.BackfillGUIDs(b, b.index, f, name)
}

// EnvelopeCache opens the folder's cache; a nil handle answers every call as a
// miss, so none served is not an error to the protocol.
func (b *Box) EnvelopeCache(folderID uint64, opts mailbox.EnvelopeCacheOptions) mailbox.EnvelopeCache {
	lockUser := ""
	if ln, ok := mailbox.Driver(b.store).(mailbox.LockNamer); ok && ln.LockUser() != opts.User {
		lockUser = ln.LockUser()
	}
	return msgcache.Open(b.index, folderID, msgcache.Options{
		Locker: opts.Locker, User: opts.User, LockUser: lockUser, SessionID: opts.SessionID, Folder: opts.Folder,
		TraceID: opts.TraceID, DeferWrites: opts.DeferWrites, Shared: opts.Shared,
	})
}

// syncDerived runs a pass on a folder its store derives itself; a failed pass
// refuses the open, as a failed walk would leave its records unsaid.
func (b *Box) syncDerived(f *mailbox.Folder, open bool) (bool, error) {
	ss, ok := mailbox.Driver(b.store).(mailbox.SelfSyncing)
	if !ok {
		return false, nil
	}
	changed, err := ss.SyncFolder(b.index, f, open)
	if err != nil {
		slog.Error("mailbox: derived folder not updated", "user", b.store.Username(), "folder", f.Name, "err", err)
		return false, fmt.Errorf("mailbox/open: %s %q not updated: %w", b.store.Username(), f.Name, err)
	}
	return changed, nil
}

// Poll brings a derived folder up to date, as an open does; other folders
// have nothing to bring.
func (b *Box) Poll(f *mailbox.Folder) (*mailbox.Folder, error) {
	ss, ok := mailbox.Driver(b.store).(mailbox.SelfSyncing)
	if !ok {
		return nil, nil
	}
	changed, err := ss.SyncFolder(b.index, f, false)
	if err != nil || !changed {
		return nil, err
	}
	return b.index.OpenFolder(f.Name, f.UIDValidity)
}

// backingResolver is a store whose records name copies in other folders.
type backingResolver interface {
	ResolveBacking(idx mailbox.UserIndex, folderID uint64) (map[uint32]mailbox.BackingRef, error)
}

// Backing names where a virtual folder's copies live (mailbox.VirtualCopies).
func (b *Box) Backing(folderID uint64) (map[uint32]mailbox.BackingRef, error) {
	r, ok := mailbox.Driver(b.store).(backingResolver)
	if !ok {
		return nil, errors.New("mailbox: this folder holds no copies")
	}
	return r.ResolveBacking(b.index, folderID)
}

var _ mailbox.VirtualCopies = (*Box)(nil)

func (b *Box) VanishedGUIDs(folderID uint64, sinceModSeq uint64) ([]mailbox.ExpungedCopy, bool, error) {
	return b.index.VanishedGUIDs(folderID, sinceModSeq)
}

func (b *Box) ExpungeFloor(folderID uint64) (uint64, error) { return b.index.ExpungeFloor(folderID) }

func (b *Box) FolderStamp(name string) (mailbox.FolderStamp, error) { return b.index.FolderStamp(name) }

// GUIDStoreComplete is false when the store cannot say, so a caller walks.
func (b *Box) GUIDStoreComplete(folderIDs []uint64) bool {
	r, ok := b.index.(mailbox.GUIDResolver)
	if !ok {
		return false
	}
	complete, err := r.GUIDStoreComplete(folderIDs)
	return err == nil && complete
}

func (b *Box) GUIDCopies(guids [][16]byte) ([]mailbox.GUIDRecord, error) {
	r, ok := b.index.(mailbox.GUIDResolver)
	if !ok {
		return nil, mailbox.ErrNoGUIDStore
	}
	return r.GUIDCopies(guids)
}
