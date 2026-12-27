package file

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailindex"
	"github.com/yarilomail/yarilo/v2/pkg/filelock"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The per-user GUID store: one record per copy, opened by its own name so no
// folder walk can reach it (#1711, INTERNALS.md §35).
const (
	GUIDIndexFileName = "yarilo.guid.index"
	extNameGUIDMap    = "guidmap"
	guidMapRecSize    = 56
	// extNameGUIDComplete holds the unix time of the rebuild from the folders
	// that made the store whole; absent or zero, it may lack older mail.
	extNameGUIDComplete = "guidcomplete"
	guidCompleteHdrSize = 8
	// extNameGUIDMissed is a folder index header: the unix time the store first
	// missed a command of this folder, set under the folder's own hold.
	extNameGUIDMissed = "guidmissed"
	guidMissedHdrSize = 8
)

// guidMapRec is the record extension, laid out from the second reference's
// key and value.
type guidMapRec struct {
	GUID         [16]byte
	FolderGUID   [16]byte
	UID          uint32
	Flags        uint32
	InternalDate int64
	CID          uint64
}

func encodeGUIDMapRec(r guidMapRec) []byte {
	b := make([]byte, guidMapRecSize)
	copy(b[0:16], r.GUID[:])
	copy(b[16:32], r.FolderGUID[:])
	binary.LittleEndian.PutUint32(b[32:36], r.UID)
	binary.LittleEndian.PutUint32(b[36:40], r.Flags)
	binary.LittleEndian.PutUint64(b[40:48], uint64(r.InternalDate))
	binary.LittleEndian.PutUint64(b[48:56], r.CID)
	return b
}

func decodeGUIDMapRec(b []byte) (guidMapRec, bool) {
	if len(b) < guidMapRecSize {
		return guidMapRec{}, false
	}
	var r guidMapRec
	copy(r.GUID[:], b[0:16])
	copy(r.FolderGUID[:], b[16:32])
	r.UID = binary.LittleEndian.Uint32(b[32:36])
	r.Flags = binary.LittleEndian.Uint32(b[36:40])
	r.InternalDate = int64(binary.LittleEndian.Uint64(b[40:48]))
	r.CID = binary.LittleEndian.Uint64(b[48:56])
	return r, true
}

// guidStore is the open handle, one per user index.
type guidStore struct {
	mu sync.Mutex
	id uint64
	// lookup is the open lookup file (guidlookup.go).
	lookup *lookupRef
	// rebuilding: a rebuild of this process holds the store, and a writer here
	// would pass that hold as its own; it fails and marks its folder instead.
	rebuilding atomic.Bool
}

// errGUIDRebuilding is a store write refused while this process rebuilds it.
var errGUIDRebuilding = errors.New("fileindex/guid: the store is being rebuilt")

// GUIDStorePath is where the store lives: the index root the folders use, so
// INDEX= moves it with them.
func (u *userIndex) GUIDStorePath() string {
	return filepath.Join(u.indexRootDir(), GUIDIndexFileName)
}

// openGUIDStore opens or creates it, by file name rather than by folder.
func (u *userIndex) openGUIDStore() (uint64, error) { return u.openGUIDStoreWhole(false) }

// openGUIDStoreWhole is openGUIDStore that, when it creates the store, marks
// it whole in the same first write as the record extension's declaration:
// no second rewrite of the base under the caller's holds (#2839).
func (u *userIndex) openGUIDStoreWhole(whole bool) (uint64, error) {
	u.guid.mu.Lock()
	defer u.guid.mu.Unlock()
	if u.guid.id != 0 {
		return u.guid.id, nil
	}
	dir := u.indexRootDir()
	path := u.GUIDStorePath()
	if u.b.noCreate {
		if _, err := os.Stat(path); err != nil {
			return 0, fmt.Errorf("fileindex/guid: no store at %s: %w", path, err)
		}
	} else if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, fmt.Errorf("fileindex/guid: mkdir: %w", err)
	}

	u.mu.Lock()
	u.next++
	id := u.next
	u.mu.Unlock()

	// A store that exists is opened, not created: a reader must not take the
	// lock a creation needs.
	intent := intentCreate
	if _, err := os.Stat(path); err == nil {
		intent = intentOpen
	}
	fs := &folderState{
		user:       u.username,
		folder:     "",
		indexDir:   dir,
		indexPath:  path,
		intent:     intent,
		lockMethod: u.b.lockMethod,
		fsync:      u.b.fsync,
		driver:     u.driver,
	}
	// UIDVALIDITY 1: the record uid here is a sequence number of copies, not a
	// message uid, and nothing outside this file reads it.
	if err := u.loadOrInit(fs, 1); err != nil {
		return 0, err
	}
	if err := u.declareGUIDExtWhole(fs, whole && intent == intentCreate); err != nil {
		return 0, err
	}
	u.mu.Lock()
	u.open[id] = fs
	u.mu.Unlock()
	u.guid.id = id
	return id, nil
}

// errGUIDStoreStale says the store on disk carries an older record shape. It
// is derived, so it is refused rather than reinterpreted, and rebuilt (#1711).
var errGUIDStoreStale = errors.New("fileindex/guid: store written in an older record shape")

// declareGUIDExtWhole declares the record extension of a store that lacks
// it, marking the store whole in the same rewrite when whole says so.
func (u *userIndex) declareGUIDExtWhole(fs *folderState, whole bool) error {
	if ext := findExt(fs.file.Extensions, extNameGUIDMap); ext != nil {
		if ext.RecordSize != guidMapRecSize {
			metricGUIDStoreStale.Inc()
			return fmt.Errorf("%w: records are %d bytes, this build writes %d",
				errGUIDStoreStale, ext.RecordSize, guidMapRecSize)
		}
		return nil
	}
	if err := fs.file.AddRecordExtension(extNameGUIDMap, nil, guidMapRecSize, 8, fs.file.Header.UIDValidity); err != nil {
		return fmt.Errorf("fileindex/guid: declare extension: %w", err)
	}
	if whole && fs.recordCount() == 0 {
		data := make([]byte, guidCompleteHdrSize)
		binary.LittleEndian.PutUint64(data, uint64(nowUnix()))
		if err := fs.file.AddHeaderExtension(extNameGUIDComplete, data, 8, fs.file.Header.UIDValidity); err != nil {
			return fmt.Errorf("fileindex/guid: add the complete mark: %w", err)
		}
	}
	return fs.flush()
}

// AppendGUIDRecord records one copy of one message.
func (u *userIndex) AppendGUIDRecord(r mailbox.GUIDRecord) error {
	id, err := u.openGUIDStore()
	if err != nil {
		return err
	}
	return u.withFolderSite(id, lockSiteGUIDAppend, func(fs *folderState) error {
		uid := fs.file.Header.NextUID
		if uid == 0 {
			uid = 1
		}
		fs.file.Header.NextUID = uid + 1
		m := &mailbox.MessageMeta{UID: uid}
		rec, err := fs.appendLockedWith(m, map[string][]byte{extNameGUIDMap: encodeGUIDMapRec(guidMapRec{
			GUID: r.GUID, FolderGUID: r.FolderGUID, UID: r.UID,
			Flags: r.Flags, InternalDate: r.InternalDate, CID: r.CID,
		})})
		if err != nil {
			return err
		}
		if err := fs.flushAppend(rec); err != nil {
			return err
		}
		u.compactLogIfNeeded(fs)
		return nil
	})
}

// GUIDRecords reads every copy the store holds. A store in an older shape
// reads as empty: it is derived, and its folder field is a number.
func (u *userIndex) GUIDRecords() ([]mailbox.GUIDRecord, error) {
	id, err := u.openGUIDStore()
	if errors.Is(err, errGUIDStoreStale) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []mailbox.GUIDRecord
	err = u.withFolderROUnlocked(id, func(fs *folderState) error {
		out = out[:0]
		if err := fs.loadRecords(); err != nil {
			return err
		}
		for i := range fs.recordCount() {
			v, _ := fs.recExt(i, extNameGUIDMap)
			r, ok := decodeGUIDMapRec(v)
			if !ok {
				continue
			}
			out = append(out, mailbox.GUIDRecord{
				GUID: r.GUID, FolderGUID: r.FolderGUID, UID: r.UID,
				Flags: r.Flags, InternalDate: r.InternalDate, CID: r.CID,
			})
		}
		return nil
	})
	return out, err
}

// trackAppendedGUID records one copy written outside a transaction: delivery
// and APPEND settle the uid in folder.go, not in indexTx (#1986).
func (u *userIndex) trackAppendedGUID(fs *folderState, m *mailbox.MessageMeta) {
	if m == nil || m.GUID == ([16]byte{}) {
		return
	}
	u.applyGUIDTracking(fs, guidBatch{add: []mailbox.GUIDRecord{{
		GUID:         m.GUID,
		FolderGUID:   fs.hdr.MailboxGUID,
		UID:          m.UID,
		InternalDate: m.InternalDate.Unix(),
	}}})
}

// trackStampedGUIDs records copies whose identity was settled after the record
// was written; until the store knows one, no search can name it (#1986).
func (u *userIndex) trackStampedGUIDs(fs *folderState, recs []mailbox.GUIDRecord) {
	if len(recs) == 0 {
		return
	}
	u.applyGUIDTracking(fs, guidBatch{add: recs})
}

// trackReplacedFolder makes the store hold exactly what the folder now holds:
// a rebuild replaces records and their identities in one command.
func (u *userIndex) trackReplacedFolder(fs *folderState, recs []mailbox.GUIDRecord) {
	folder := fs.hdr.MailboxGUID
	u.applyGUIDTracking(fs, guidBatch{goneFolder: &folder, add: recs})
}

// trackDeletedFolder retracts a gone folder's copies. A miss leaves extra
// copies, which a lookup refuses on reading; no folder is left to mark.
func (u *userIndex) trackDeletedFolder(folder string, folderGUID [16]byte) {
	if folderGUID == ([16]byte{}) {
		return
	}
	if err := u.applyGUIDBatch(guidBatch{goneFolder: &folderGUID}); err != nil {
		metricGUIDTrackFailed.Inc()
		slog.Warn("fileindex: the guid store did not take this command; it is derived and rebuildable",
			"user", u.username, "folder", folder, "err", err)
	}
}

// trackExpungedGUID retracts one copy written outside a transaction.
func (u *userIndex) trackExpungedGUID(fs *folderState, uid uint32) {
	u.applyGUIDTracking(fs, guidBatch{gone: []guidCopy{{folderGUID: fs.hdr.MailboxGUID, uid: uid}}})
}

// applyGUIDTracking is the shared tail: the store is derived, so a failure is
// counted and logged rather than failing mail that is already written.
func (u *userIndex) applyGUIDTracking(fs *folderState, b guidBatch) {
	b.from = fs
	if err := u.applyGUIDBatch(b); err != nil {
		u.guidTrackFailed(fs, err)
	}
}

// guidTrackFailed marks the folder its caller holds, so a store it could not
// take still leaves the mark (INTERNALS §35).
func (u *userIndex) guidTrackFailed(fs *folderState, err error) {
	metricGUIDTrackFailed.Inc()
	slog.Warn("fileindex: the guid store did not take this command; it is derived and rebuildable",
		"user", u.username, "folder", fs.folder, "err", err)
	if merr := fs.markGUIDMissedLocked(); merr != nil {
		slog.Error("fileindex: the guid store missed a command and the folder could not say so",
			"user", u.username, "folder", fs.folder, "err", merr)
	}
}

func (fs *folderState) markGUIDMissedLocked() error {
	if ext := findExt(fs.file.Extensions, extNameGUIDMissed); ext != nil && hdrStamp(ext.HdrData) != 0 {
		return nil
	}
	return fs.setGUIDMissedLocked(uint64(nowUnix()))
}

// setGUIDMissedLocked writes the folder's mark by a base rewrite: the mark is
// a header, and the log carries no header of an extension declared earlier.
func (fs *folderState) setGUIDMissedLocked(at uint64) error {
	data := make([]byte, guidMissedHdrSize)
	binary.LittleEndian.PutUint64(data, at)
	if ext := findExt(fs.file.Extensions, extNameGUIDMissed); ext != nil {
		ext.HdrData, ext.HdrSize = data, guidMissedHdrSize
	} else if at == 0 {
		return nil
	} else if err := fs.file.AddHeaderExtension(extNameGUIDMissed, data, 8, fs.file.Header.UIDValidity); err != nil {
		return fmt.Errorf("fileindex/guid: add the missed mark: %w", err)
	}
	return fs.flush()
}

// accountHoldsOnly reports whether the account's mail is the n copies the
// command in from adds: from holds no more, and no other folder's index has a
// record in its base. Anything it cannot read answers no, and the store is
// left for a rebuild to mark. A folder whose mail is in an unfolded log alone
// is not seen; what that costs is told in THREADS-STORE.md (#2839).
func (u *userIndex) accountHoldsOnly(from *folderState, n int) bool {
	if from == nil || from.recordCount() > n {
		return false
	}
	empty := true
	err := filepath.WalkDir(u.indexRootDir(), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != IndexFileName || path == from.indexPath {
			return nil
		}
		f, _, oerr := mailindex.OpenLazy(path)
		if oerr != nil {
			return oerr
		}
		if f.Header.MessagesCount > 0 {
			empty = false
			return filepath.SkipAll
		}
		return nil
	})
	return err == nil && empty
}

func hdrStamp(b []byte) uint64 {
	if len(b) != 8 {
		return 0
	}
	return binary.LittleEndian.Uint64(b)
}

// GUIDStoreComplete: a rebuild marked the store and none of these folders
// missed a command since; both marks read from the bases (INTERNALS §35).
func (u *userIndex) GUIDStoreComplete(folderIDs []uint64) (bool, error) {
	exts, err := peekExtHeaders(u.GUIDStorePath())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("fileindex/guid: read the completeness mark: %w", err)
	}
	if m := findExt(exts, extNameGUIDMap); m == nil || m.RecordSize != guidMapRecSize {
		return false, nil // no store this build can read
	}
	if c := findExt(exts, extNameGUIDComplete); c == nil || hdrStamp(c.HdrData) == 0 {
		return false, nil
	}
	for _, id := range folderIDs {
		fs, err := u.state(id)
		if err != nil {
			return false, err
		}
		fexts, err := peekExtHeaders(fs.indexPath)
		if errors.Is(err, os.ErrNotExist) {
			continue // no base yet: nothing written, nothing missed
		}
		if err != nil {
			return false, fmt.Errorf("fileindex/guid: read %q's missed mark: %w", fs.folder, err)
		}
		if m := findExt(fexts, extNameGUIDMissed); m != nil && hdrStamp(m.HdrData) != 0 {
			return false, nil
		}
	}
	return true, nil
}

// RebuildGUIDStore holds the store's journal from the first folder read to the
// write, then marks it whole; a delivery waits or marks its folder (§35).
func (u *userIndex) RebuildGUIDStore(folderIDs []uint64) (int, error) {
	id, err := u.openGUIDStore()
	if err != nil && !errors.Is(err, errGUIDStoreStale) {
		return 0, err
	}
	// Set before the lock is taken and cleared before it goes: a writer of this
	// process that reaches the store meanwhile fails and marks its folder.
	u.guid.rebuilding.Store(true)
	defer u.guid.rebuilding.Store(false)
	if err == nil {
		store, serr := u.state(id)
		if serr != nil {
			return 0, serr
		}
		release, herr := u.holdGUIDStoreForRebuild(store)
		if herr != nil {
			return 0, herr
		}
		defer release()
		// Folder marks are cleared as they are read: a rebuild stopping halfway
		// must not leave the old store marked whole.
		if err := u.withFolderSite(id, lockSiteGUIDRebuild, func(fs *folderState) error {
			ext := findExt(fs.file.Extensions, extNameGUIDComplete)
			if ext == nil {
				return nil
			}
			ext.HdrData = make([]byte, guidCompleteHdrSize)
			return fs.flush()
		}); err != nil {
			return 0, err
		}
	}
	var copies []mailbox.GUIDRecord
	for _, fid := range folderIDs {
		err := u.withFolderSite(fid, lockSiteGUIDRebuild, func(fs *folderState) error {
			for seq := range fs.recordCount() {
				gb, _ := fs.recExt(seq, extNameGUID)
				g := decodeGUIDRec(gb)
				if g == ([16]byte{}) {
					continue // a record with no GUID names no id
				}
				r := mailbox.GUIDRecord{GUID: g, FolderGUID: fs.hdr.MailboxGUID, UID: fs.recUID(seq)}
				if data, ok := fs.recExt(seq, extNameInternalDate); ok {
					r.InternalDate = decodeIdateRec(data).Unix()
				}
				copies = append(copies, r)
			}
			return fs.setGUIDMissedLocked(0)
		})
		var gone *mailbox.FolderGoneError
		if errors.As(err, &gone) {
			continue // deleted meanwhile: its copies are not wanted
		}
		if err != nil {
			return 0, err
		}
	}
	guidRebuildBetween()
	if err := u.replaceGUIDStore(copies, true); err != nil {
		return 0, err
	}
	return len(copies), nil
}

// holdGUIDStoreForRebuild locks on a descriptor of its own, so a writer of this
// process inside the store finishes first; its own write then skips the wait.
func (u *userIndex) holdGUIDStoreForRebuild(store *folderState) (func(), error) {
	h, err := filelock.Take(store.indexPath+".lock", store.lockMethod, locktimes.Get().IndexGUIDRebuildWait)
	if err != nil {
		return nil, fmt.Errorf("fileindex/guid-rebuild: lock the store: %w", err)
	}
	store.mu.Lock()
	store.journalHeld = true
	store.mu.Unlock()
	return func() {
		store.mu.Lock()
		store.journalHeld = false
		store.mu.Unlock()
		// The flag goes first: a writer that takes the lock next writes the new store.
		u.guid.rebuilding.Store(false)
		if rerr := h.Release(); rerr != nil {
			slog.Warn("fileindex: releasing the guid store after a rebuild", "user", u.username, "err", rerr)
		}
	}, nil
}

// guidRebuildBetween runs after the folders are read and before the write; a
// test delivers there.
var guidRebuildBetween = func() {}

// guidCopy names one copy: the folder and the uid inside it.
type guidCopy struct {
	folderGUID [16]byte
	uid        uint32
}

// guidBatch is one command's worth of changes to the store.
type guidBatch struct {
	add  []mailbox.GUIDRecord
	gone []guidCopy
	// from is the folder the command is in, held by the caller: a store
	// created for its first copy is whole when the account held nothing
	// else (#2839).
	from *folderState
	// goneFolder retracts every copy a folder holds, for the commands that
	// take the folder away rather than one message (#1986).
	goneFolder *[16]byte
}

// applyGUIDBatch takes the store once and writes the command's copies: per-op
// holds cost a transaction one acquisition per record (#1827).
func (u *userIndex) applyGUIDBatch(b guidBatch) error {
	if len(b.add) == 0 && len(b.gone) == 0 && b.goneFolder == nil {
		return nil
	}
	// Nothing to remove from a store that was never written: an expunge must
	// not be what creates it.
	_, statErr := os.Stat(u.GUIDStorePath())
	if len(b.add) == 0 && statErr != nil {
		return nil
	}
	// A store made for an account that held no mail misses nothing: it is
	// created whole, as a rebuild would mark it (#2839). Decided before the
	// store exists, so the mark goes in its first write.
	whole := statErr != nil && u.accountHoldsOnly(b.from, len(b.add))
	id, err := u.openGUIDStoreWhole(whole)
	if err != nil {
		return err
	}
	return u.withFolderSite(id, lockSiteGUIDAppend, func(fs *folderState) error {
		if u.guid.rebuilding.Load() {
			return errGUIDRebuilding
		}
		// Removals search the store's records: those load its chunks. An add
		// alone, what a delivery makes, reads none.
		if len(b.gone) > 0 || b.goneFolder != nil {
			if err := fs.loadWriterRecords(); err != nil {
				return err
			}
		}
		// Journalled like a folder's command: a base rewrite here cost every
		// delivery the whole account's copies (#2617).
		var logRecs [][]byte
		if b.goneFolder != nil {
			for i := fs.recordCount() - 1; i >= 0; i-- {
				data, _ := fs.recExt(i, extNameGUIDMap)
				r, ok := decodeGUIDMapRec(data)
				if !ok || r.FolderGUID != *b.goneFolder {
					continue
				}
				recs, eerr := fs.expungeLocked(fs.recUID(i), 0)
				if eerr != nil {
					return eerr
				}
				logRecs = append(logRecs, recs...)
			}
		}
		for _, c := range b.gone {
			for i := range fs.recordCount() {
				data, _ := fs.recExt(i, extNameGUIDMap)
				r, ok := decodeGUIDMapRec(data)
				if !ok || r.FolderGUID != c.folderGUID || r.UID != c.uid {
					continue
				}
				recs, eerr := fs.expungeLocked(fs.recUID(i), 0)
				if eerr != nil {
					return eerr
				}
				logRecs = append(logRecs, recs...)
				break
			}
		}
		for _, r := range b.add {
			rec, err := appendGUIDLocked(fs, r)
			if err != nil {
				return err
			}
			recs, err := fs.appendLogRecords(rec)
			if err != nil {
				return err
			}
			logRecs = append(logRecs, recs...)
		}
		if len(logRecs) == 0 {
			return nil
		}
		// Folded by the thresholds a folder's journal is (#2617).
		if err := fs.appendMutLog(logRecs...); err != nil {
			return err
		}
		u.compactLogIfNeeded(fs)
		return nil
	})
}

func appendGUIDLocked(fs *folderState, r mailbox.GUIDRecord) ([]byte, error) {
	uid := fs.file.Header.NextUID
	if uid == 0 {
		uid = 1
	}
	fs.file.Header.NextUID = uid + 1
	return fs.appendLockedWith(&mailbox.MessageMeta{UID: uid}, map[string][]byte{extNameGUIDMap: encodeGUIDMapRec(guidMapRec{
		GUID: r.GUID, FolderGUID: r.FolderGUID, UID: r.UID,
		Flags: r.Flags, InternalDate: r.InternalDate, CID: r.CID,
	})})
}

// GUIDCopies answers from the store's lookup and its journal: no record is
// held in memory for it, and an append rebuilds nothing (INDEX-MEMORY.md §5a).
func (u *userIndex) GUIDCopies(guids [][16]byte) ([]mailbox.GUIDRecord, error) {
	if len(guids) == 0 {
		return nil, nil
	}
	// A lookup never creates the store: reading is not what brings a derived
	// file into being, and an empty answer sends the caller to the walk.
	if _, err := os.Stat(u.GUIDStorePath()); err != nil {
		return nil, nil
	}
	id, err := u.openGUIDStore()
	if errors.Is(err, errGUIDStoreStale) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		var out []mailbox.GUIDRecord
		err := u.withFolderHeaderUnlocked(id, func(fs *folderState) error {
			var ferr error
			out, ferr = u.guidCopiesFrom(fs, guids)
			return ferr
		})
		switch {
		case err == nil:
			return out, nil
		case errors.Is(err, errGUIDNoChunks), errors.Is(err, errGUIDBaseMoved) && attempt >= baseReadAttempts:
			return u.guidCopiesByScan(guids)
		case errors.Is(err, errGUIDBaseMoved):
			continue
		case errors.Is(err, errGUIDLookupUnread) && attempt == 0:
			u.dropGUIDLookup()
			continue
		default:
			return nil, err
		}
	}
}

// guidCopiesByScan reads every copy: a view without chunks, or a base that
// kept moving under the lookup.
func (u *userIndex) guidCopiesByScan(guids [][16]byte) ([]mailbox.GUIDRecord, error) {
	recs, err := u.GUIDRecords()
	if err != nil {
		return nil, err
	}
	var out []mailbox.GUIDRecord
	for _, g := range guids {
		for _, r := range recs {
			if r.GUID == g {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// replaceGUIDStore writes the store from scratch: the file is derived, so this
// is how one that is behind, refused or missing comes back (#1711).
func (u *userIndex) replaceGUIDStore(copies []mailbox.GUIDRecord, whole bool) error {
	dir := u.indexRootDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("fileindex/guid-rebuild: mkdir: %w", err)
	}
	// The set a fresh store is created with, plus ours: a file carrying only
	// the guidmap extension refuses the next append, which loses the copy.
	complete := make([]byte, guidCompleteHdrSize)
	if whole {
		binary.LittleEndian.PutUint64(complete, uint64(nowUnix()))
	}
	exts := append(defaultExtensions(1, [16]byte{}), mailindex.Extension{
		Name: extNameGUIDMap, RecordSize: guidMapRecSize, RecordAlign: 8, ResetID: 1,
	}, mailindex.Extension{
		Name: extNameGUIDComplete, HdrSize: guidCompleteHdrSize, HdrData: complete, RecordAlign: 8, ResetID: 1,
	}, mailindex.Extension{
		// Written in uid order and saying so, as a flush does: a base without
		// the mark is read whole to be ordered in memory (#2632).
		Name: extNameLineage, HdrSize: lineageHdrSize, RecordAlign: lineageRecordAlign,
		HdrData: encodeLineageHdr(lineageHdr{Lineage: legacyLogLineage + 1, Flags: lineageInUIDOrder}),
	})
	layout, err := mailindex.ComputeRecordLayout(exts)
	if err != nil {
		return fmt.Errorf("fileindex/guid-rebuild: layout: %w", err)
	}
	extBytes, err := mailindex.EncodeExtHeaders(layout.Extensions)
	if err != nil {
		return fmt.Errorf("fileindex/guid-rebuild: extension headers: %w", err)
	}
	hdr := mailindex.NewHeader(uint32(nowUnix()))
	hdr.UIDValidity = 1
	hdr.RecordSize = layout.RecordSize
	hdr.HeaderSize = uint32(mailindex.HeaderMinSize) + uint32(len(extBytes))
	hdr.NextUID = uint32(len(copies)) + 1

	// The records as bytes of the layout, as a base goes to disk.
	mapID, _ := layout.ExtID(extNameGUIDMap)
	at := layout.Extensions[mapID].RecordOffset
	size := int(layout.RecordSize)
	raw := make([]byte, len(copies)*size)
	for i, c := range copies {
		rec := raw[i*size : (i+1)*size]
		binary.LittleEndian.PutUint32(rec, uint32(i+1))
		copy(rec[at:], encodeGUIDMapRec(guidMapRec{
			GUID: c.GUID, FolderGUID: c.FolderGUID, UID: c.UID,
			Flags: c.Flags, InternalDate: c.InternalDate, CID: c.CID,
		}))
	}

	u.guid.mu.Lock()
	defer u.guid.mu.Unlock()
	if _, err := mailindex.Recreate(mailindex.RecreateInput{
		Path: u.GUIDStorePath(), Header: hdr, Extensions: layout.Extensions,
		RecordBytes: raw,
	}); err != nil {
		return fmt.Errorf("fileindex/guid-rebuild: write: %w", err)
	}
	// Hygiene, not correctness: the new file has its own index id and the old
	// log is not folded into it, but a log naming a file nobody has is litter.
	if err := os.Remove(u.GUIDStorePath() + ".log"); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("fileindex/guid-rebuild: drop log: %w", err)
	}
	// The handle and the map built from the file that is gone: a reader that
	// keeps them answers from a store nobody has any more (#1986).
	id := u.guid.id
	u.guid.id = 0
	u.guid.retireLookupLocked()
	if id != 0 {
		u.mu.Lock()
		if fs := u.open[id]; fs != nil {
			fs.unpinImage()
		}
		delete(u.open, id)
		u.mu.Unlock()
	}
	metricGUIDRebuilt.Inc()
	return nil
}
