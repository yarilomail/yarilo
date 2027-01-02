package mailboxbase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Box is the shared base every driver's mailbox embeds: the rules that need the
// store and the index together live here, once (#1715).
type Box struct {
	store mailbox.UserMailbox
	index mailbox.UserIndex
	// mode is what an open owes the folder: settle, read, or only add (#1778).
	mode openMode
	// auto is the namespace's configured mailboxes, made on any open (#2005).
	auto *Auto
}

// openMode is what a box's Folder does besides opening the index.
type openMode uint8

const (
	// openSession settles the folder; the other two do not.
	openSession openMode = iota
	// openReadOnly writes nothing at all.
	openReadOnly
	// openSaveOnly is a delivery: the save writes its own row, so the walk
	// buys nothing and costs a hold (#1706).
	openSaveOnly
)

// Open pairs the two halves of one account.
func Open(store mailbox.UserMailbox, index mailbox.UserIndex, opts ...BoxOption) *Box {
	b := &Box{store: store, index: index}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// Store is the half that holds bodies, for the storage side alone (#1805).
func (b *Box) Store() mailbox.UserMailbox { return b.store }

// Index is the half that holds records, on the same terms.
func (b *Box) Index() mailbox.UserIndex { return b.index }

// Username is whose mail this is.
func (b *Box) Username() string { return b.store.Username() }

// Folder opens one folder's index, settling what the store holds first. Only a
// session open settles; the other modes read the folder as it is.
func (b *Box) Folder(name string, uidValidity uint32) (*mailbox.Folder, error) {
	b.makeConfigured(name)
	f, err := b.index.OpenFolder(name, uidValidity)
	if err != nil || b.mode != openSession {
		return f, err
	}
	moved, err := b.settle(name, f)
	if err != nil {
		return nil, err
	}
	if !moved {
		return f, nil
	}
	// The record set moved, so the handle in hand is stale: UIDNEXT and
	// HIGHESTMODSEQ are what the caller reports.
	refreshed, rerr := b.index.OpenFolder(name, f.UIDValidity)
	if rerr != nil {
		// The handle in hand describes a folder that no longer exists; handing
		// it back would have the caller report a stale UIDNEXT as its own.
		return nil, fmt.Errorf("mailbox/open: %s reopen %q after settling: %w",
			b.store.Username(), name, rerr)
	}
	return refreshed, nil
}

// RecordDelivered records a saved body: the name reaches storage first, so a
// failed name leaves no record behind (#1745).
func (b *Box) RecordDelivered(f *mailbox.Folder, folder, saved string, m *mailbox.MessageMeta) error {
	// One save section: the row is not seen without the record (#2184).
	return inSaveSection(b.store, folder, func() error {
		if err := nameSavedHeld(b.store, folder, saved, m); err != nil {
			return fmt.Errorf("mailbox/deliver: name %q: %w", saved, err)
		}
		if err := b.index.AppendMessage(f.ID, m); err != nil {
			return fmt.Errorf("mailbox/deliver: append uid %d: %w", m.UID, err)
		}
		return nil
	})
}

// FillSizeless gives the records that carry no size the one their storage holds,
// so a sum over the folder is taken on mail and not on zeros (#1728).
func (b *Box) FillSizeless(f *mailbox.Folder) (int, error) {
	return FillSizelessRecords(b.index, b.store, f)
}

// FillSizelessUIDs is FillSizeless for records a CountFolder already named.
func (b *Box) FillSizelessUIDs(f *mailbox.Folder, uids []uint32) (int, error) {
	return FillSizelessUIDs(b.index, b.store, f, uids)
}

// CountFolder is what a quota count reads of one folder: one read where the
// index can answer it so, else the open and the size as before, without the
// sizeless list, which a count does not need (#2722). A session box settles on
// open, so it keeps that path.
func (b *Box) CountFolder(name string) (mailbox.FolderCount, error) {
	if c, ok := b.index.(mailbox.FolderCounter); ok && b.mode != openSession {
		b.makeConfigured(name)
		return c.CountFolder(name)
	}
	f, err := b.Folder(name, 0)
	if err != nil {
		return mailbox.FolderCount{}, err
	}
	vsize, msgs, err := b.index.FolderVSize(f.ID)
	if err != nil {
		return mailbox.FolderCount{}, err
	}
	return mailbox.FolderCount{Folder: f, VSize: vsize, Messages: msgs}, nil
}

// Readable reports whether a record resolves to a body at all: one that does
// not is reported, never handed to a client as an empty message.
func (b *Box) Readable(m *mailbox.MessageMeta) bool { return Readable(b.store, m) }

// MessagePath is the file a record names.
func (b *Box) MessagePath(folder string, m *mailbox.MessageMeta) (string, error) {
	return MessagePath(b.store, folder, m)
}

// OpenMessage opens the body a record names. A body the store no longer has,
// for a record the index no longer has either, is an expunge (ErrExpunged).
func (b *Box) OpenMessage(folder string, m *mailbox.MessageMeta) (io.ReadCloser, error) {
	rc, err := OpenMessage(b.store, folder, m)
	if err != nil {
		if moved := b.movedRecord(folder, m, err); moved != nil {
			if rc, err = OpenMessage(b.store, folder, moved); err == nil {
				return rc, nil
			}
		}
		return nil, b.expungedMeanwhile(folder, m, err)
	}
	return rc, nil
}

// RawMessage is OpenMessage without decryption and CRLF: the bytes as stored,
// for re-encryption, under the same rule for a vanished body.
func (b *Box) RawMessage(folder string, m *mailbox.MessageMeta) (mailbox.RawBody, error) {
	rr, ok := mailbox.Driver(b.store).(mailbox.RawReader)
	if !ok {
		return nil, fmt.Errorf("mailbox: %T reads no raw records", mailbox.Driver(b.store))
	}
	raw, err := rr.RawRecord(folder, m)
	if err != nil {
		if moved := b.movedRecord(folder, m, err); moved != nil {
			if raw, err = rr.RawRecord(folder, moved); err == nil {
				return raw, nil
			}
		}
		return nil, b.expungedMeanwhile(folder, m, err)
	}
	return raw, nil
}

// movedRecord is m as the folder's index names it now, when a read that found
// no record (gone, expunged or corrupt) or could not open it may have come
// from a storage key the record has since left: an mdbox record split per folder by the re-encryption job
// (MAILCRYPT §14.9) moves the folder's entry to a new map_uid, and a session
// listed before that still holds the old one. The index row is read once;
// nil when it names the same key, or none.
func (b *Box) movedRecord(folder string, m *mailbox.MessageMeta, err error) *mailbox.MessageMeta {
	if m.MapUID == 0 || !(errors.Is(err, mailbox.ErrExpunged) || errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, mailbox.ErrCorruptStorage) || errors.Is(err, mailcrypt.ErrNoKey)) {
		return nil
	}
	f, ferr := b.index.OpenFolder(folder, 0)
	if ferr != nil {
		return nil
	}
	recs, gerr := b.index.GetMessages(f.ID, mailbox.SeqSet{{From: m.UID, To: m.UID}})
	if gerr != nil {
		return nil
	}
	for _, r := range recs {
		if r.UID == m.UID && r.GUID == m.GUID && r.MapUID != m.MapUID {
			moved := *m
			moved.MapUID, moved.SaveDate = r.MapUID, r.SaveDate
			return &moved
		}
	}
	return nil
}

// expungedMeanwhile decides a read that found no body. The store and the index
// meet here, so this is where it is decided, once for every reader: the index
// is asked for the record by its uid and GUID (a uid alone is reused). A
// record it no longer has was expunged after the caller read it: ErrExpunged,
// with nothing in the chain that marks the folder corrupt. A record still
// there keeps the store's error. A store says "no body" as a missing file, or
// as corruption (maildir: a uid in no list entry; sdbox: a vanished u.<uid>);
// any other error is returned as it is, without asking.
//
// A store that removes the body before the record (maildir, #2667) does both
// under its folder hold, so a read between the two finds no file and the
// record still there. That record is asked about once more under the hold,
// after the expunge in progress has finished, as the reference syncs the
// folder under its list lock before it decides. A reader never holds the
// folder when it reads a body (ExpungeMarked and ExpungeMoved read names, not
// bodies), so the hold does not wait on itself.
func (b *Box) expungedMeanwhile(folder string, m *mailbox.MessageMeta, err error) error {
	if errors.Is(err, mailbox.ErrExpunged) ||
		!(errors.Is(err, fs.ErrNotExist) || errors.Is(err, mailbox.ErrCorruptStorage)) {
		return err
	}
	gone, ok := b.recordGone(folder, m)
	if ok && !gone {
		if bf, isBF := mailbox.Driver(b.store).(mailbox.BodyFirstExpunger); isBF && bf.ExpungesBodyFirst() {
			if testBeforeHeldRecheck != nil {
				testBeforeHeldRecheck()
			}
			_ = b.HoldFolder(folder, "read-recheck", func() error {
				gone, ok = b.recordGone(folder, m)
				return nil
			})
		}
	}
	if !ok || !gone {
		return err
	}
	return fmt.Errorf("mailbox: %q uid %d: %w (the store said: %v)", folder, m.UID, mailbox.ErrExpunged, err)
}

// recordGone asks the index whether the record m was is gone; ok is false when
// the index could not answer, which is never taken for an expunge.
func (b *Box) recordGone(folder string, m *mailbox.MessageMeta) (gone, ok bool) {
	if testBeforeExpungeCheck != nil {
		testBeforeExpungeCheck()
	}
	f, ferr := b.index.OpenFolder(folder, 0)
	if ferr != nil {
		return false, false
	}
	recs, gerr := b.index.GetMessages(f.ID, mailbox.SeqSet{{From: m.UID, To: m.UID}})
	if gerr != nil {
		return false, false
	}
	for _, r := range recs {
		if r.UID == m.UID && (m.GUID == [16]byte{} || r.GUID == m.GUID) {
			return false, true
		}
	}
	return true, true
}

// testBeforeExpungeCheck runs before each index ask about a vanished body.
// Test seam: it counts the asks.
var testBeforeExpungeCheck func()

// testBeforeHeldRecheck runs before the hold is taken for the second ask.
// Test seam: a reader signals it is about to wait on an expunge in progress.
var testBeforeHeldRecheck func()

// RFC822Size is the size a client is told: the record's own, or the driver's
// answer from storage when it has none (#1726).
func (b *Box) RFC822Size(folder string, m *mailbox.MessageMeta) uint32 {
	return RFC822SizeOf(b.store, folder, m)
}

// FillResponseSizes fills a slice in memory for one response; nothing reaches
// disk, where the index's own StampSizes is what persists a size (#1728).
func (b *Box) FillResponseSizes(folder string, msgs []*mailbox.MessageMeta) {
	FillSizes(b.store, folder, msgs)
}

// WriteFlags settles flag changes in storage and marks those that did not
// reach it: a change kept in the index alone leaves the store stale (#1601).
func (b *Box) WriteFlags(f *mailbox.Folder, folder string, writes []mailbox.FlagWrite) []mailbox.FlagWriteResult {
	return FlagsWritten(b.index, b.store, f.ID, folder, writes)
}

// Save writes a body under the driver's own name; nothing records it yet.
func (b *Box) Save(folder string, r io.Reader, uid uint32, size int64, flags, keywords []string, guid [16]byte) (string, uint32, [16]byte, error) {
	return b.store.Save(folder, r, uid, size, flags, keywords, guid)
}

// SaveReceived is Save with the INTERNALDATE kept in storage.
func (b *Box) SaveReceived(folder string, r io.Reader, uid uint32, size int64, flags, keywords []string, guid [16]byte, received time.Time) (string, uint32, [16]byte, error) {
	return b.store.SaveReceived(folder, r, uid, size, flags, keywords, guid, received)
}

// Discard removes a saved body whose record did not land; m is the record the
// cycle tried, nil when none began.
func (b *Box) Discard(folder, saved string, m *mailbox.MessageMeta) error {
	if d, ok := mailbox.Driver(b.store).(mailbox.SaveDiscarder); ok {
		return d.DiscardSaved(folder, saved, m)
	}
	return b.store.Remove(folder, saved)
}

// Restore puts a moved body back under its source name. A failure is the one
// case a message ends up outside its record, so it is never silent.
func (b *Box) Restore(srcFolder, orig, dstFolder, moved string, m *mailbox.MessageMeta) error {
	err := errNoRestore
	if r, ok := mailbox.Driver(b.store).(mailbox.MoveRestorer); ok {
		err = r.RestoreMoved(srcFolder, orig, dstFolder, moved, m)
	}
	if err != nil {
		metricMoveRestoreFailed.WithLabelValues(mailbox.DriverNameOf(b.store)).Inc()
		slog.Warn("mailbox: a moved body did not return to its source", "user", b.Username(),
			"src", srcFolder, "orig", orig, "dst", dstFolder, "moved", moved, "err", err)
	}
	return err
}

var errNoRestore = errors.New("mailbox: the driver cannot put a moved body back")

// RecordSaved records a body already written into a folder - an APPEND, a
// fileinto, a copy - settling its name before its record (#1745).
func (b *Box) RecordSaved(f *mailbox.Folder, folder, saved string, m *mailbox.MessageMeta) error {
	return RecordSaved(b.index, b.store, f.ID, folder, saved, m)
}

// RecordSavedNamed is RecordSaved with the name the record cycle settled.
func (b *Box) RecordSavedNamed(f *mailbox.Folder, folder, saved string, m *mailbox.MessageMeta) (string, error) {
	return RecordSavedNamed(b.index, b.store, f.ID, folder, saved, m)
}

// NameSaved settles the name of a body saved under a uid the caller already
// holds, as a delivery that reserved one does.
func (b *Box) NameSaved(folder, saved string, m *mailbox.MessageMeta) error {
	return NameSaved(b.store, folder, saved, m)
}

// MessageSize is both numbers a record reports, from the record or from the
// driver when it carries none (#1726).
func (b *Box) MessageSize(folder string, m *mailbox.MessageMeta) (size, vsize uint32, err error) {
	return MessageSize(b.store, folder, m)
}

// RemoveMessage unlinks the body a record names, leaving the record to the
// caller: an operator tool removing one is not an expunge.
func (b *Box) RemoveMessage(folder string, m *mailbox.MessageMeta) error {
	return RemoveMessage(b.store, folder, m)
}

// Create makes a folder in the store; CreateFolder writes its index.
func (b *Box) Create(name string) error {
	if err := b.ClearDeleted(name); err != nil {
		return err
	}
	return b.store.Create(name)
}

// Remove unlinks a body by name, for a record already gone.
func (b *Box) Remove(folder, name string) error {
	return b.store.Remove(folder, name)
}

// Move relocates a body to another folder of this store, keeping guid.
func (b *Box) Move(srcFolder, dstFolder, name string, guid [16]byte) (string, [16]byte, error) {
	return b.store.Move(srcFolder, dstFolder, name, guid)
}

// Messages reads records with the driver's fill-ins applied.
func (b *Box) Messages(folderID uint64, set mailbox.SeqSet) ([]*mailbox.MessageMeta, error) {
	return ReadMessages(b.index, folderID, set)
}

// CountingBox is this box's folders opened as they are: a count reads the
// index and never needs the store settled first (#1875, as the reference does).
func (b *Box) CountingBox() mailbox.Box {
	if b.mode == openReadOnly {
		return b
	}
	cp := *b
	cp.mode = openReadOnly
	return &cp
}

// BoxOption tunes a box at Open time.
type BoxOption func(*Box)

// ReadOnly opens folders as they are: no adoption, no reconcile, nothing
// written. For a diagnostic, which reads an account and does not settle it.
func ReadOnly() BoxOption {
	return func(b *Box) { b.mode = openReadOnly }
}

// SaveOnly opens folders for a delivery: it adds a message and settles nothing,
// so the account is adopted at its first session instead (#1778).
func SaveOnly() BoxOption {
	return func(b *Box) { b.mode = openSaveOnly }
}

// ExpungeMarked removes messages under one hold and returns what went: a call
// out of the hold re-enters it and waits on itself (#1794, #1853).
func (b *Box) ExpungeMarked(f *mailbox.Folder, folder string, msgs []*mailbox.MessageMeta) (removed []*mailbox.MessageMeta, failed int, err error) {
	herr := b.HoldFolder(folder, "expunge", func() error {
		removed, failed = b.expungeEach(f, folder, msgs)
		return nil
	})
	if herr != nil {
		herr = GoneIfDeleted(b, folder, herr)
		if !FolderGone(FolderGoneExpungeHold, b.store.Username(), folder, herr) {
			slog.Error("mailbox/expunge: the folder could not be held, so nothing was removed",
				"user", b.store.Username(), "folder", folder, "err", herr)
		}
		return nil, len(msgs), herr
	}
	return removed, failed, nil
}

// HoldFolder runs fn under the storage's own folder hold: an option each
// protocol passes is one the next protocol forgets (#1794).
func (b *Box) HoldFolder(folder, site string, fn func() error) error {
	h, ok := mailbox.Driver(b.store).(mailbox.FolderHolder)
	if !ok {
		return fmt.Errorf("mailbox/hold: %T cannot hold a folder", mailbox.Driver(b.store))
	}
	return h.HoldFolder(folder, site, fn)
}

// expungeEach reads the names, removes the records, then the bodies: a stop
// between the last two leaves a file, never a record with no file (#1690).
func (b *Box) expungeEach(f *mailbox.Folder, folder string, msgs []*mailbox.MessageMeta) (removed []*mailbox.MessageMeta, failed int) {
	// Counted over every record in the folder, not only the doomed ones: a
	// record that stays behind still names its body (#1693).
	all, aerr := ReadMessages(b.index, f.ID, mailbox.SeqSet{})
	if aerr != nil {
		if !FolderGone(FolderGoneExpungeRead, b.store.Username(), folder, aerr) {
			slog.Error("mailbox/expunge: the folder's records could not be read, so nothing was removed",
				"user", b.store.Username(), "folder", folder, "err", aerr)
		}
		return nil, len(msgs)
	}
	refs := newBodyRefs(bodyNames(b.store, folder, all))

	// A message another session expunged since the caller read it is not
	// there to remove: taken as removed, its size would leave the quota a
	// second time and its expunge be announced twice.
	present := make(map[uint32]struct{}, len(all))
	for _, m := range all {
		present[m.UID] = struct{}{}
	}

	// Every name is read before any record goes: a driver named by uid reads
	// it out of the record this command is about to remove (#1712).
	list := make([]doomed, 0, len(msgs))
	for _, m := range msgs {
		if _, ok := present[m.UID]; !ok {
			continue
		}
		name, nameErr := MessagePath(b.store, folder, m)
		if nameErr != nil {
			name = ""
		}
		list = append(list, doomed{msg: m, name: name, err: nameErr})
	}

	if bf, ok := mailbox.Driver(b.store).(mailbox.BodyFirstExpunger); ok && bf.ExpungesBodyFirst() {
		return b.expungeBodyFirst(f, folder, list, refs)
	}

	tx, terr := b.index.Begin(f.ID)
	if terr != nil {
		slog.Error("mailbox/expunge: the folder could not be opened for writing, so nothing was removed",
			"user", b.store.Username(), "folder", folder, "err", terr)
		return nil, len(msgs)
	}
	defer tx.Rollback()
	for _, d := range list {
		tx.Expunge(d.msg.UID)
	}
	if _, cerr := tx.Commit(); cerr != nil {
		slog.Error("mailbox/expunge: the records could not be removed, so no body was",
			"user", b.store.Username(), "folder", folder, "err", cerr)
		return nil, len(msgs)
	}
	for _, d := range list {
		removed = append(removed, d.msg)
	}
	if testAfterRecordExpunged != nil {
		testAfterRecordExpunged()
	}

	// Gathered, then removed in one call: a driver that locks something
	// user-wide per body makes an expunge N round trips under the hold (#1884).
	free := make([]string, 0, len(list))
	for _, d := range list {
		switch refs.fate(d.name) {
		case bodyNameless:
			slog.Log(context.Background(), namelessLevel(d.err), "mailbox/expunge: the record named no file; its body, if any, stays",
				"user", b.store.Username(), "folder", folder, "uid", d.msg.UID, "err", d.err)
		case bodyShared:
			slog.Warn("mailbox/expunge: the body stays, another record still names it",
				"user", b.store.Username(), "folder", folder, "uid", d.msg.UID, "file", d.name)
		case bodyFree:
			free = append(free, d.name)
		}
	}
	if err := b.RemoveManyHeld(folder, free); err != nil {
		slog.Error("mailbox/expunge: bodies", "user", b.store.Username(),
			"folder", folder, "count", len(free), "err", err)
	}
	return removed, failed
}

type doomed struct {
	msg  *mailbox.MessageMeta
	name string
	err  error
}

// expungeBodyFirst removes the bodies, then the records of those that went: a
// stop between leaves a record with no file, which the next reconcile drops,
// never a file whose uid is gone (#2663). A body that stays keeps its record.
func (b *Box) expungeBodyFirst(f *mailbox.Folder, folder string, list []doomed, refs bodyRefs) (removed []*mailbox.MessageMeta, failed int) {
	pre, stamped := dirTimes(b.store, folder)
	going := make([]doomed, 0, len(list))
	for _, d := range list {
		switch refs.fate(d.name) {
		case bodyNameless:
			slog.Log(context.Background(), namelessLevel(d.err), "mailbox/expunge: the record named no file; its body, if any, stays",
				"user", b.store.Username(), "folder", folder, "uid", d.msg.UID, "err", d.err)
		case bodyShared:
			slog.Warn("mailbox/expunge: the body stays, another record still names it",
				"user", b.store.Username(), "folder", folder, "uid", d.msg.UID, "file", d.name)
		case bodyFree:
			if err := b.RemoveHeld(folder, d.name); err != nil {
				slog.Error("mailbox/expunge: the body could not be removed, so its record stays",
					"user", b.store.Username(), "folder", folder, "uid", d.msg.UID, "file", d.name, "err", err)
				failed++
				continue
			}
		}
		going = append(going, d)
	}
	if testAfterBodyRemoved != nil {
		testAfterBodyRemoved()
	}
	if len(going) == 0 {
		return nil, failed
	}
	tx, terr := b.index.Begin(f.ID)
	if terr != nil {
		slog.Error("mailbox/expunge: the bodies went but the records could not be opened; the next reconcile drops them",
			"user", b.store.Username(), "folder", folder, "err", terr)
		return nil, failed + len(going)
	}
	defer tx.Rollback()
	for _, d := range going {
		tx.Expunge(d.msg.UID)
	}
	carryInTx(b.store, folder, tx, pre, stamped)
	if _, cerr := tx.Commit(); cerr != nil {
		slog.Error("mailbox/expunge: the bodies went but the records stayed; the next reconcile drops them",
			"user", b.store.Username(), "folder", folder, "err", cerr)
		return nil, failed + len(going)
	}
	for _, d := range going {
		removed = append(removed, d.msg)
	}
	return removed, failed
}

// testAfterBodyRemoved runs between the bodies and the records of a body-first
// expunge. Test seam: the crash window that order is chosen for.
var testAfterBodyRemoved func()

// SetTestAfterBodyRemoved arms that seam and returns a function disarming it.
func SetTestAfterBodyRemoved(fn func()) func() {
	testAfterBodyRemoved = fn
	return func() { testAfterBodyRemoved = nil }
}

// testAfterRecordExpunged runs between the record and the body. Test seam: the
// crash window the order is chosen for.
var testAfterRecordExpunged func()

// SetTestAfterRecordExpunged arms that seam and returns a function disarming it.
func SetTestAfterRecordExpunged(fn func()) func() {
	testAfterRecordExpunged = fn
	return func() { testAfterRecordExpunged = nil }
}

// Close releases both halves. A half that will not close is logged and the
// other still closes: a session ending must not leave one handle open.
func (b *Box) Close() {
	if err := b.store.Close(); err != nil {
		slog.Warn("mailbox: closing the store", "user", b.store.Username(), "err", err)
	}
	if b.index == nil {
		return
	}
	if err := b.index.Close(); err != nil {
		slog.Warn("mailbox: closing the index", "user", b.store.Username(), "err", err)
	}
}

var _ mailbox.Box = (*Box)(nil)

// RemoveHeld unlinks a body while this folder is held: a driver whose Remove
// takes the same hold cannot be called from inside one (#1794).
// RemoveManyHeld unlinks every named body, in one operation where the driver
// offers it: mdbox locks the whole user's map for each one otherwise (#1884).
func (b *Box) RemoveManyHeld(folder string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	if r, ok := mailbox.Driver(b.store).(mailbox.BatchRemover); ok {
		return r.RemoveManyHeld(folder, names)
	}
	var firstErr error
	for _, name := range names {
		if err := b.RemoveHeld(folder, name); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (b *Box) RemoveHeld(folder, name string) error {
	if r, ok := mailbox.Driver(b.store).(mailbox.HeldRemover); ok {
		return r.RemoveHeld(folder, name)
	}
	return b.store.Remove(folder, name)
}

// namelessLevel is the level of a record expunged with no file: a file another
// session already removed is not an error, as the reference's maildir expunge
// takes ENOENT for done and drops the record silently. Any other lookup error
// stays WARN.
func namelessLevel(err error) slog.Level {
	if errors.Is(err, fs.ErrNotExist) {
		return slog.LevelDebug
	}
	return slog.LevelWarn
}
