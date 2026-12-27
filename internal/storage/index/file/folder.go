package file

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxmetrics"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailindex"
	"github.com/yarilomail/yarilo/v2/pkg/filelock"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

var errLogIndexIDMismatch = errors.New("fileindex: log IndexID does not match base index")

// openIntent says why a folder is being opened. The two answers differ in what
// a missing index means: for a folder being created it means "make one", and
// for a folder being opened it means "something that existed is not here".
// One call site was answering both, and it answered as if every folder were
// new (#1608).
type openIntent int

const (
	intentOpen openIntent = iota
	intentCreate
	// intentRebuild is the storage-wide rebuild's open: a lost index is
	// taken as empty, under a new UIDVALIDITY, since the rebuild files its
	// records back under new UIDs.
	intentRebuild
)

// OpenFolder opens or creates the per-folder index; uidValidity applies only to
// a fresh folder. A legacy .index is migrated on first open, leaving a backup.
func (u *userIndex) OpenFolder(folder string, uidValidity uint32, traceID string) (*mailbox.Folder, error) {
	return u.openFolder(folder, uidValidity, traceID, intentOpen)
}

// CreateFolder makes a folder's index, and says so. It never looks for another
// implementation's index: a folder being created has no past to adopt.
func (u *userIndex) CreateFolder(folder string, uidValidity uint32, traceID string) (*mailbox.Folder, error) {
	return u.openFolder(folder, uidValidity, traceID, intentCreate)
}

// OpenFolderForRebuild opens folder for the storage-wide rebuild: a lost
// index opens empty instead of being refused (mailbox.LostIndexOpener).
func (u *userIndex) OpenFolderForRebuild(folder string, traceID string) (*mailbox.Folder, error) {
	return u.openFolder(folder, 0, traceID, intentRebuild)
}

func (u *userIndex) openFolder(folder string, uidValidity uint32, traceID string, intent openIntent) (*mailbox.Folder, error) {
	indexDir := u.indexDir(folder)
	indexPath := indexPathFor(indexDir)

	// Reuse an already-open folderState for the same (user, folder);
	// reload first so the snapshot reflects writes from other sessions.
	u.mu.Lock()
	if id, ok := u.byDir[indexDir]; ok {
		fsDedup := u.open[id]
		u.mu.Unlock()
		if traceID != "" && fsDedup != nil {
			fsDedup.mu.Lock()
			fsDedup.traceID = traceID
			fsDedup.mu.Unlock()
		}
		// Re-opening what this index holds: the lock-free read FolderVSize
		// makes, with the locked one as its own fallback (#1639).
		var snap *mailbox.Folder
		err := u.withFolderHeaderUnlocked(id, func(fs *folderState) error {
			var sErr error
			snap, sErr = fs.snapshot(id)
			return sErr
		})
		if !errors.Is(err, mailbox.ErrFolderGone) {
			return snap, err
		}
		// Deleted elsewhere: this call opens the folder as it is now.
		u.mu.Lock()
	}
	u.next++
	id := u.next
	u.mu.Unlock()

	// indexDir depends on u.driver: a mismatch computes a different path for
	// one folder and registers a disconnected folderState.
	slog.Debug("fileindex: openfolder first-open, computing layout",
		"trace_id", traceID, "folder", folder, "driver", u.driver, "index_dir", indexDir)

	if u.b.noCreate {
		// Before any mkdir: a no-create open must leave the filesystem as it
		// found it, or a mis-resolved path still gets a directory chain.
		if _, statErr := os.Stat(indexPath); statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return nil, fmt.Errorf("fileindex/openfolder: no index at %s for folder %q: %w",
					indexPath, folder, os.ErrNotExist)
			}
			return nil, fmt.Errorf("fileindex/openfolder: stat %s: %w", indexPath, statErr)
		}
	} else if err := os.MkdirAll(indexDir, 0o700); err != nil {
		return nil, fmt.Errorf("fileindex/openfolder: mkdir: %w", err)
	}
	switch err := migrateLegacyFilenames(indexDir); {
	case errors.Is(err, errForeignIndexPresent):
		// Theirs, under a name that was ours once. A dbox folder is converted
		// from it and keeps it until then; maildir is served from its own files
		// and never reads it, so there it is dead weight (#1593).
		if u.driver == "maildir" {
			removeForeignIndexFiles(indexDir)
		}
	case err != nil:
		return nil, err
	}

	fs := &folderState{
		user:        u.username,
		folder:      folder,
		indexDir:    indexDir,
		indexPath:   indexPath,
		volatileDir: u.folderVolatileDir(folder),
		traceID:     traceID,
		intent:      intent,
		lockMethod:  u.b.lockMethod,
		fsync:       u.b.fsync,
		driver:      u.driver,
		log2MaxAge:  u.b.log2MaxAge,
	}
	if err := u.loadOrInit(fs, uidValidity); err != nil {
		return nil, err
	}
	metricOpenedFromDisk.Inc()
	if err := u.stampLineage(fs); err != nil {
		return nil, err
	}
	snap, err := fs.snapshot(id)
	if err != nil {
		return nil, err
	}
	u.mu.Lock()
	u.open[id] = fs
	if u.byDir == nil {
		u.byDir = make(map[string]uint64)
	}
	u.byDir[indexDir] = id
	u.mu.Unlock()
	return snap, nil
}

// errRecordsLeft refuses a base write from a handle holding the header only:
// it would write a folder with no records over the folder's index.
var errRecordsLeft = errors.New("fileindex/flush: the handle holds no records; reload before writing")

// leaveRecordsOnDisk drops the handle's records once a lazy view serves its
// reads; the next locked use reads the base in full (INDEX-MEMORY.md §3).
func (fs *folderState) leaveRecordsOnDisk() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.file == nil || fs.recordsLeft || fs.headerFixed {
		return
	}
	header := *fs.file
	header.Records = nil
	fs.file, fs.recs = &header, nil
	fs.recordsLeft = true
}

// stampLineage gives a folder written before the lineage extension one, on the
// first open after the upgrade -- without it a read-only folder never flushes
// and stays unable to prove freshness forever, falling back to the locked path
// on every read. Exactly what the first measurement showed: adopt zero,
// acquisitions unchanged (#1229). One flush per folder, under the exclusive
// lock, announced once so the one-time cost does not read as a mystery.
func (u *userIndex) stampLineage(fs *folderState) error {
	fs.mu.RLock()
	known := fs.lineage.Lineage != lineageUnknown || fs.file == nil
	fs.mu.RUnlock()
	if known {
		return nil
	}
	return u.withFolderLockSite(fs, lockSiteStampLineage, func() error {
		// Re-check under the lock: a racer may have stamped it, and a second
		// flush would rewrite a base nobody needed rewritten.
		if fs.lineage.Lineage != lineageUnknown {
			return nil
		}
		// Flush only: truncating here would lose a concurrent writer's committed
		// entries. The flush folds the log in and records how far it reached.
		if err := fs.flush(); err != nil {
			return fmt.Errorf("fileindex/stamp: flush: %w", err)
		}
		// A log that holds nothing but its own header can be reissued under the
		// new lineage: there are no entries to lose, and we hold the exclusive
		// lock, so nobody is appending. Without this a folder whose log is a
		// bare stub -- written before the base was stamped, so announcing
		// nothing -- would stay unprovable until a compaction that a read-only
		// workload never performs. That is the same trap this whole change
		// exists to get out of.
		if lg, lerr := openLogRead(fs.indexPath); lerr == nil {
			headerOnly := lg.f != nil && lg.size <= int64(mailindex.LogHeaderSize)
			stale := lg.lineage() != fs.lineage.Lineage
			lg.close()
			// No floor stamp: this log is a header and nothing else, so raising
			// the floor would cost a resync for a truncate that lost nothing.
			if headerOnly && stale {
				if err := truncateLogLineage(fs.indexPath, fs.file.Header.IndexID, fs.lineage.Lineage, fs.logStartModSeq()); err != nil {
					return fmt.Errorf("fileindex/stamp: reissue empty log: %w", err)
				}
				fs.logSize = 0
			}
		}
		metricLineageStamped.Inc()
		slog.Warn("fileindex: folder index written before the lineage extension, stamping it once",
			"user", u.username, "folder", fs.folder, "lineage", fs.lineage.Lineage)
		return nil
	})
}

// loadOrInit populates fs.file from the existing .index, a legacy migration or
// a fresh file. The initial stat is unlocked: only ErrNotExist needs the lock.
func (u *userIndex) loadOrInit(fs *folderState, uidValidity uint32) error {
	st, err := os.Stat(fs.indexPath)
	// Log every stat outcome so cross-process stat-history for a path can
	// be reconstructed from the logs.
	if err != nil {
		slog.Debug("fileindex: loadOrInit stat", "trace_id", fs.traceID, "folder", fs.folder,
			"index_path", fs.indexPath, "exists", false, "err", err.Error())
	} else {
		slog.Debug("fileindex: loadOrInit stat", "trace_id", fs.traceID, "folder", fs.folder,
			"index_path", fs.indexPath, "exists", true, "size", st.Size(), "mod_time", st.ModTime().UnixNano())
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return u.loadOrInitMissing(fs, uidValidity)
	case err != nil:
		return fmt.Errorf("fileindex/openfolder: stat: %w", err)
	}
	_ = st
	if err := u.loadExisting(fs); err != nil {
		// An unreadable format is the state of the data, not a fault here, and
		// it stops at one folder -- named so the layers above can say which.
		return asCorrupt(fs.folder, err)
	}
	return nil
}

// loadOrInitMissing handles ErrNotExist under the lock: two openers can both see
// it unlocked, and without the re-stat the loser's createFresh resets NextUID.
func (u *userIndex) loadOrInitMissing(fs *folderState, uidValidity uint32) error {
	// A first open is held on the volume: two processes that both find no index
	// each create one, and the later flush resets NextUID to 1 (#644, #1840).
	release, err := fs.holdJournal(lockSiteOpenProbe)
	if err != nil {
		return err
	}
	defer release()
	return u.withDistLock(fs, false, lockSiteOpenProbe, func() error {
		st, err := os.Stat(fs.indexPath)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if u.b.noCreate {
				return fmt.Errorf("fileindex/openfolder: no index at %s for folder %q: %w",
					fs.indexPath, fs.folder, os.ErrNotExist)
			}
			// Before deciding this folder is new: another implementation may
			// have written it, and a fresh empty index would hide it (#1524).
			if fs.intent == intentCreate {
				// A folder being created has no past: nothing of theirs to
				// adopt into a name somebody just asked for.
				return fs.createFresh(u.newFolderUIDValidity(fs.folder, uidValidity), u.newFolderGUID(), true)
			}
			switch converted, cerr := u.convertForeignFolder(fs); {
			case cerr != nil:
				return cerr
			case converted:
				return nil
			}
			if fs.intent == intentRebuild {
				// The UIDs went with the index: the records filed back get new
				// ones, so the folder must look new to a client that cached the
				// old ones (RFC 3501 §2.3.1.1). Recorded for the next loss.
				v := u.newFolderUIDValidity(fs.folder, uint32(time.Now().Unix()))
				return fs.createFresh(v, u.newFolderGUID(), false)
			}
			if err := u.refuseIfIndexLost(fs); err != nil {
				return err
			}
			// Known to the identity record, the folder had an index that is
			// gone: not a first open.
			v, known := u.identityFor(fs.folder, uidValidity)
			return fs.createFresh(v, u.newFolderGUID(), !known)
		case err != nil:
			return fmt.Errorf("fileindex/openfolder: stat (locked recheck): %w", err)
		}
		_ = st
		return u.loadExisting(fs)
	})
}

// loadExisting populates fs.file from an index file already confirmed
// present on disk.
func (u *userIndex) loadExisting(fs *folderState) error {
	if _, isLegacy, err := detectAndDecodeLegacy(fs.indexPath); err != nil {
		return fmt.Errorf("fileindex/openfolder: legacy probe: %w", err)
	} else if isLegacy {
		// Legacy migration writes the index, so re-detect under the folder lock:
		// a racer that already migrated wins and we load its file.
		return u.withDistLock(fs, false, lockSiteOpenProbe, func() error {
			legacy, stillLegacy, err := detectAndDecodeLegacy(fs.indexPath)
			if err != nil {
				return fmt.Errorf("fileindex/openfolder: legacy probe (locked): %w", err)
			}
			if !stillLegacy {
				return u.loadModern(fs)
			}
			if err := fs.adoptLegacy(legacy); err != nil {
				return fmt.Errorf("fileindex/openfolder: adopt legacy: %w", err)
			}
			// Keep the old file as .legacy backup for manual rollback.
			backup := fs.indexPath + ".legacy"
			_ = os.Remove(backup)
			if err := os.Link(fs.indexPath, backup); err != nil {
				debugLog("legacy backup hardlink failed", "err", err)
			}
			if err := fs.flush(); err != nil {
				return fmt.Errorf("fileindex/openfolder: write migrated: %w", err)
			}
			return ensureLogStub(fs.indexPath, fs.volatileDir, fs.file.Header.IndexID, fs.lineage.Lineage, fs.logStartModSeq())
		})
	}
	return u.loadModern(fs)
}

// readBase opens the base into fs.file, records its identity and replays the
// log from where it meets the base, resetting a mismatched-IndexID one under
// the folder lock. The base, its identity and the log are one pair, read as a
// view reads them (imageAndItsLog): an existing index opens without the
// folder lock, and a fold between the reads paired a base with a log read at
// another moment.
func (u *userIndex) readBase(fs *folderState) error {
	img, lg, err := fs.imageAndItsLog("open")
	if err != nil {
		if errors.Is(err, errBaseMoving) {
			slog.Error("fileindex: the base and its log kept not pairing on open; the open fails",
				"user", fs.user, "folder", fs.folder)
			return fmt.Errorf("fileindex/openfolder: %s %s: %w", fs.user, fs.folder, err)
		}
		return fmt.Errorf("fileindex/openfolder: open: %w", err)
	}
	defer lg.close()
	mf, recs := cloneIndexFile(img.file), img.recs.Fork()
	fs.newBaseLoaded(mf)
	fs.file, fs.recs = mf, recs
	// Every path that loads a base learns its pairing here, so the lineage
	// question is answered by the file, not by which function loaded it.
	fs.lineage = readLineage(mf)
	// The identity of the base this read parsed, not of whatever is at the
	// path now: a later reload compares against it.
	fs.baseMod, fs.baseIdent = img.mod, img.ident
	fs.baseFrom = "open"
	fs.countersChecked = false
	// Unpaired here is only what staleWith lets through: it replays whole.
	from := int64(0)
	if off, paired := replayStart(fs.lineage, lg.lineage()); paired {
		from = off
	}
	// fs.logSize comes from applyLog's confirmed offset, never a stat: a
	// post-call stat over-reports an append it never parsed, wedging reload.
	if lg.f != nil {
		confirmedEnd, applyErr := fs.applyLogRange(lg, from, true)
		if errors.Is(applyErr, errLogIndexIDMismatch) {
			// Log belongs to a deleted/recreated mailbox; reset it under the
			// distributed lock so concurrent writers don't race the truncate.
			if lockErr := u.withFolderLockSite(fs, lockSiteResetLog, func() error {
				slog.Warn("fileindex: discarding log with mismatched IndexID on open",
					"folder", fs.folder)
				fs.closeFDs()
				// A zero lineage is intended, not a gap: a base may predate the
				// extension, and an unpaired log sends readers back to the lock.
				if truncErr := rotateLog(fs.indexPath, fs.file.Header.IndexID, fs.lineage.Lineage, fs.logStartModSeq(), false); truncErr != nil {
					return fmt.Errorf("fileindex/openfolder: truncate after indexid mismatch: %w", truncErr)
				}
				fs.logSize = 0
				return nil
			}); lockErr != nil {
				return lockErr
			}
		} else if applyErr != nil {
			return fmt.Errorf("fileindex/openfolder: applylog: %w", applyErr)
		} else {
			fs.logSize = confirmedEnd
		}
	}
	return nil
}

// loadModern populates fs from a modern (non-legacy) index already present on
// disk, repairing a zero UIDVALIDITY if needed.
func (u *userIndex) loadModern(fs *folderState) error {
	if err := u.readBase(fs); err != nil {
		return err
	}
	if fs.file.Header.UIDValidity == 0 {
		// The UIDVALIDITY repair writes the index, so re-read under the lock:
		// a racer that already repaired it wins.
		if err := u.withDistLock(fs, false, lockSiteOpenProbe, func() error {
			if err := u.readBase(fs); err != nil {
				return err
			}
			if fs.file.Header.UIDValidity != 0 {
				return nil // a racer already repaired it
			}
			fs.file.Header.UIDValidity = uint32(nowUnix())
			if err := fs.flush(); err != nil {
				return fmt.Errorf("fileindex/openfolder: fix uidvalidity: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := fs.refreshExtState(); err != nil {
		return err
	}
	fs.ensureVsizeLocked()
	return ensureLogStub(fs.indexPath, fs.volatileDir, fs.file.Header.IndexID, fs.lineage.Lineage, fs.logStartModSeq())
}

// createFresh initialises a brand-new folder state, used for first-ever
// OpenFolder and as the fallback after a corrupt file is moved aside. A folder
// with no past (first says so) is a Debug line; any other reset of NextUID to
// 1 is a WARN naming its caller, so an established folder's reset is traced.
func (fs *folderState) createFresh(uidValidity uint32, guid [16]byte, first bool) error {
	if pc, _, _, ok := runtime.Caller(1); ok {
		caller := "unknown"
		if fn := runtime.FuncForPC(pc); fn != nil {
			caller = fn.Name()
		}
		level := slog.LevelWarn
		if first {
			level = slog.LevelDebug
		}
		slog.Log(context.Background(), level, "fileindex: createFresh resetting NextUID to 1",
			"user", fs.user, "trace_id", fs.traceID, "folder", fs.folder, "caller", caller, "requested_uidvalidity", uidValidity,
			"first", first, "index_path", fs.indexPath, "index_dir", fs.indexDir)
	}
	if uidValidity == 0 {
		uidValidity = uint32(nowUnix())
	}
	indexID := uint32(nowUnix())
	exts := defaultExtensions(uidValidity, guid)
	mf, err := mailindex.NewFile(indexID, exts)
	if err != nil {
		return fmt.Errorf("fileindex/createfresh: NewFile: %w", err)
	}
	mf.Header.UIDValidity = uidValidity
	mf.Header.NextUID = 1
	fs.file = mf
	if err := fs.replaceRecords(nil); err != nil {
		return err
	}
	fs.hdr = dboxHdr{MailboxGUID: guid}
	fs.keywords = keywordsHdr{}
	if err := fs.flush(); err != nil {
		return err
	}
	return ensureLogStub(fs.indexPath, fs.volatileDir, indexID, fs.lineage.Lineage, fs.logStartModSeq())
}

// refreshExtStateFromDisk re-reads the base's extension HEADERS, never its
// records: for the path keeping the records it has but needing the headers.
func (fs *folderState) refreshExtStateFromDisk() error {
	exts, err := peekExtHeaders(fs.indexPath)
	if err != nil {
		return fmt.Errorf("fileindex/refresh: peek extension headers: %w", err)
	}
	if len(exts) == 0 {
		return nil
	}
	// The typed copies come from the fresh headers; fs.file keeps its own
	// list, describing the layout its records in memory are in.
	saved := fs.file.Extensions
	fs.file.Extensions = exts
	err = fs.refreshExtState()
	fs.file.Extensions = saved
	if err != nil {
		return err
	}
	// Every header is the disk's: a fold raises the expunge floor and mints a
	// lineage without touching a record. A header-only one joins the list.
	for _, d := range exts {
		if e := findExt(fs.file.Extensions, d.Name); e != nil {
			e.HdrData, e.HdrSize = d.HdrData, d.HdrSize
		} else if d.RecordSize == 0 {
			fs.file.Extensions = append(fs.file.Extensions, d)
		}
	}
	return nil
}

// refreshExtState re-parses the dbox-hdr and keywords extension headers
// into fs's typed copies after every open or re-read.
func (fs *folderState) refreshExtState() error {
	if ext := findExt(fs.file.Extensions, extNameDboxHdr); ext != nil {
		hdr, err := decodeDboxHdr(ext.HdrData)
		if err != nil {
			return fmt.Errorf("fileindex/refresh: dbox-hdr: %w", err)
		}
		fs.hdr = hdr
	}
	if ext := findExt(fs.file.Extensions, extNameKeywords); ext != nil {
		kw, err := decodeKeywordsHdr(ext.HdrData)
		if err != nil {
			return fmt.Errorf("fileindex/refresh: keywords: %w", err)
		}
		fs.keywords = kw
	}
	if ext := findExt(fs.file.Extensions, extNameHdrVsize); ext != nil && len(ext.HdrData) >= hdrVsizeSize {
		v, err := decodeHdrVsize(ext.HdrData)
		if err != nil {
			return fmt.Errorf("fileindex/refresh: hdr-vsize: %w", err)
		}
		fs.vsize = v
	}
	return nil
}

// recalcVsizeLocked recomputes the aggregate from the per-record vsize
// extension: every record at or below its highest uid has a size, so it stops
// before the first that has none, which the driver fills from storage and the
// next pass counts on (#1728, #2638).
func (fs *folderState) recalcVsizeLocked() {
	if fs.isGUIDStore() {
		// Its records name messages of other folders and carry no size.
		fs.vsize = hdrVsize{MessageCount: uint32(fs.recordCount())}
		if n := fs.file.Header.NextUID; n > 0 {
			fs.vsize.HighestUID = n - 1
		}
		return
	}
	fs.vsize = hdrVsize{}
	_ = fs.vsizeAddFrom(0, nil, nil)
}

// isGUIDStore says this state is the user's GUID store, not a folder.
func (fs *folderState) isGUIDStore() bool {
	return filepath.Base(fs.indexPath) == GUIDIndexFileName
}

// vsizeAddFrom extends the aggregate over the records from seq on and then the
// appends in pending, in uid order, stopping before the first without a size.
// Through them all, it reaches the folder's next uid less one: a uid with no
// record does not hold it.
func (fs *folderState) vsizeAddFrom(seq int, appends [][]byte, gone map[uint32]bool) (reached bool) {
	add := func(uid, size uint32) bool {
		if gone[uid] {
			return true
		}
		if size == 0 {
			fs.logVsizeStop(uid)
			return false
		}
		fs.vsize.Vsize += uint64(size)
		fs.vsize.MessageCount++
		fs.vsize.HighestUID = uid
		return true
	}
	for i := seq; i < fs.recordCount(); i++ {
		v, _ := fs.recExt(i, extNameVsize)
		if !add(fs.recUID(i), decodeVsizeRec(v)) {
			return false
		}
	}
	if !fs.vsizeAddAppends(appends, add) {
		return false
	}
	if n := fs.file.Header.NextUID; n > 0 && n-1 > fs.vsize.HighestUID {
		fs.vsize.HighestUID = n - 1
	}
	return true
}

// vsizeForget takes an expunged record out of the aggregate, once, in the
// replay every expunge goes through: only a record the aggregate counted.
func (fs *folderState) vsizeForget(seq int, uid uint32) {
	if uid > fs.vsize.HighestUID || fs.isGUIDStore() {
		return
	}
	v, _ := fs.recExt(seq, extNameVsize)
	fs.vsize.Vsize -= min(fs.vsize.Vsize, uint64(decodeVsizeRec(v)))
	if fs.vsize.MessageCount > 0 {
		fs.vsize.MessageCount--
	}
}

// logVsizeStop names the record that holds the aggregate: until its size is
// filled, every count reads the records above it. The folder fills it from
// the store on its own, so this is Debug with a counter, not a warning.
func (fs *folderState) logVsizeStop(uid uint32) {
	metricVsizeStopped.Inc()
	slog.Debug("fileindex: a record without a size holds the folder's size aggregate",
		"user", fs.user, "folder", fs.folder, "uid", uid)
}

// ensureVsizeView is ensureVsizeLocked for a view being built, which nobody
// reads yet.
func (fs *folderState) ensureVsizeView() error {
	return fs.catchUpVsize()
}

// vsizeCurrentBefore says the aggregate counts every record below uid. Called
// before the append's own replay, so the header does not count it yet.
func (fs *folderState) vsizeCurrentBefore(uid uint32) bool {
	return fs.vsize.HighestUID+1 == uid && fs.vsize.MessageCount == fs.file.Header.MessagesCount
}

func (fs *folderState) vsizeCurrent() bool {
	return fs.vsize.MessageCount == fs.file.Header.MessagesCount &&
		fs.vsize.HighestUID+1 == fs.file.Header.NextUID
}

// ensureVsizeLocked brings the aggregate up to the folder: the records above
// its highest uid are added, not the folder recounted. Holds fs.mu.
func (fs *folderState) ensureVsizeLocked() {
	if err := fs.catchUpVsize(); err != nil {
		slog.Warn("fileindex: vsize recount needs the records", "folder", fs.folder, "err", err)
	}
}

// catchUpVsize adds what lies above the aggregate's highest uid: the base's
// records there, by their chunks, and the appends still pending. An aggregate
// past the folder, or pending that changes records, is recounted whole.
func (fs *folderState) catchUpVsize() error {
	if fs.vsizeCurrent() || fs.recs == nil {
		return nil
	}
	if _, sized := fs.recs.Layout().ExtID(extNameVsize); !sized || fs.isGUIDStore() {
		return nil // a store whose records carry no size, as the GUID store's
	}
	h := fs.vsize
	if h.HighestUID >= fs.file.Header.NextUID {
		return fs.recountVsize()
	}
	var appends [][]byte
	var gone map[uint32]bool
	for _, rec := range fs.pending {
		hdr, err := mailindex.DecodeTxHeader(rec)
		if err != nil {
			return err
		}
		switch payload := rec[8:hdr.Size]; hdr.Type.Kind() {
		case mailindex.TxTypeAppend:
			appends = append(appends, payload)
		case mailindex.TxTypeExpungeGUID | mailindex.TxType(mailindex.TxExpungeProt):
			if gone == nil {
				gone = map[uint32]bool{}
			}
			for _, uid := range expungedUIDs(payload) {
				gone[uid] = true
			}
		case mailindex.TxTypeFlagUpdate, mailindex.TxTypeModseqUpdate, mailindex.TxTypeKeywordUpdate, mailindex.TxTypeKeywordReset,
			mailindex.TxTypeExtIntro, mailindex.TxTypeExtRecUpdate:
			// No size moves: a stamped size comes with the aggregate's own
			// header update, which applies at once.
		default:
			return fs.recountVsize()
		}
	}
	// What leaves the aggregate: an expunged record it counted, its size read
	// from the one chunk that holds it.
	for uid := range gone {
		if uid > h.HighestUID || isPendingUID(fs.pendingUIDs, uid) {
			continue
		}
		size, found, err := fs.baseVsizeOf(uid)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		fs.vsize.Vsize -= min(fs.vsize.Vsize, uint64(size))
		if fs.vsize.MessageCount > 0 {
			fs.vsize.MessageCount--
		}
	}
	// Past its expunges, an aggregate counting more than the folder holds is
	// not one to extend.
	if fs.vsize.MessageCount > fs.file.Header.MessagesCount {
		return fs.recountVsize()
	}
	seq, ok, err := fs.firstSeqAbove(h.HighestUID)
	if err != nil {
		return err
	}
	if !ok {
		return fs.recountVsize()
	}
	if err := fs.recs.Load(seq, fs.recordCount()); err != nil {
		return err
	}
	// Through to the end, the aggregate counts every message the header does;
	// any other count is one it was wrong about before, and is recounted.
	if fs.vsizeAddFrom(seq, appends, gone) && fs.vsize.MessageCount != fs.file.Header.MessagesCount {
		return fs.recountVsize()
	}
	return nil
}

// expungedUIDs reads an expunge record's uids, in either of its strides.
func expungedUIDs(payload []byte) []uint32 {
	stride := 20
	if len(payload) > 0 && len(payload)%28 == 0 && len(payload)%20 != 0 {
		stride = 28
	}
	var out []uint32
	for i := 0; i+stride <= len(payload); i += stride {
		out = append(out, binary.LittleEndian.Uint32(payload[i:]))
	}
	return out
}

func isPendingUID(m map[uint32]struct{}, uid uint32) bool {
	_, ok := m[uid]
	return ok
}

// baseVsizeOf is a base record's size, loading only the chunks a search for
// it lands in.
func (fs *folderState) baseVsizeOf(uid uint32) (uint32, bool, error) {
	if uid == 0 {
		return 0, false, nil
	}
	seq, ok, err := fs.firstSeqAbove(uid - 1)
	if err != nil || !ok || seq >= fs.recordCount() {
		return 0, false, err
	}
	if err := fs.recs.Load(seq, seq+1); err != nil {
		return 0, false, err
	}
	if fs.recUID(seq) != uid {
		return 0, false, nil
	}
	v, _ := fs.recExt(seq, extNameVsize)
	return decodeVsizeRec(v), true, nil
}

// recountVsize counts the folder whole, its pending applied first.
func (fs *folderState) recountVsize() error {
	if fs.isView {
		if err := fs.applyPendingLocked(); err != nil {
			return err
		}
	} else if err := fs.loadWriterRecords(); err != nil {
		return err
	}
	fs.recalcVsizeLocked()
	return nil
}

// vsizeAddAppends extends the aggregate over raw appended records with add;
// false once add stopped.
func (fs *folderState) vsizeAddAppends(appends [][]byte, add func(uid, size uint32) bool) bool {
	if len(appends) == 0 {
		return true
	}
	layout := fs.recs.Layout()
	id, has := layout.ExtID(extNameVsize)
	stride := int(layout.RecordSize)
	for _, payload := range appends {
		for i := 0; stride > 0 && i+stride <= len(payload); i += stride {
			uid := binary.LittleEndian.Uint32(payload[i:])
			if uid <= fs.vsize.HighestUID {
				continue
			}
			var size uint32
			if has {
				e := layout.Extensions[id]
				size = decodeVsizeRec(payload[i+int(e.RecordOffset) : i+int(e.RecordOffset+e.RecordSize)])
			}
			if !add(uid, size) {
				return false
			}
		}
	}
	return true
}

// persistVsizeLocked writes the cached aggregate into the hdr-vsize
// extension header. Caller holds fs.mu.
func (fs *folderState) persistVsizeLocked() {
	data := encodeHdrVsize(fs.vsize)
	if ext := findExt(fs.file.Extensions, extNameHdrVsize); ext != nil {
		ext.HdrData = data
		ext.HdrSize = uint32(len(data))
		return
	}
	// Backfill for base indexes predating hdr-vsize. AddHeaderExtension also
	// fixes Header.HeaderSize, which Recreate rejects on mismatch.
	if err := fs.file.AddHeaderExtension(extNameHdrVsize, data, 8, fs.file.Header.UIDValidity); err != nil {
		slog.Warn("fileindex: hdr-vsize backfill failed", "folder", fs.folder, "err", err)
	}
}

// extInventory renders the extension set for a log line: name, header size and
// record geometry, which is what a header-size disagreement is made of.
func extInventory(exts []mailindex.Extension) string {
	var b strings.Builder
	for i, e := range exts {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%s(hdr=%d,rec=%d,align=%d)", e.Name, e.HdrSize, e.RecordSize, e.RecordAlign)
	}
	return b.String()
}

// snapshot returns a mailbox.Folder describing the current state.
func (fs *folderState) snapshot(id uint64) (*mailbox.Folder, error) {
	highest, err := fs.highestModSeq()
	if err != nil {
		return nil, err
	}
	unseen := uint32(0)
	if fs.file.Header.MessagesCount > fs.file.Header.SeenMessagesCount {
		unseen = fs.file.Header.MessagesCount - fs.file.Header.SeenMessagesCount
	}
	first := fs.firstRecentUID()
	recent, err := fs.countFrom(first)
	if err != nil {
		return nil, err
	}
	return &mailbox.Folder{
		ID:             id,
		Name:           fs.folder,
		UIDValidity:    fs.file.Header.UIDValidity,
		NextUID:        fs.file.Header.NextUID,
		Messages:       fs.file.Header.MessagesCount,
		Unseen:         unseen,
		Deleted:        fs.file.Header.DeletedMessagesCount,
		HighestModSeq:  highest,
		FirstRecentUID: first,
		Recent:         recent,
		GUID:           fs.hdr.MailboxGUID,
		Fsckd:          fs.file.Header.Flags&mailindex.HdrFlagFsckd != 0,
	}, nil
}

// firstRecentUID reads the \Recent mark; 0, an index that never wrote one,
// makes every message recent once (RFC 3501 §2.3.2).
func (fs *folderState) firstRecentUID() uint32 {
	if fs.file.Header.FirstRecentUID == 0 {
		return 1
	}
	return fs.file.Header.FirstRecentUID
}

// countFrom counts the records at or above uid; records are in UID order. At
// NextUID there are none, and no record is read.
func (fs *folderState) countFrom(uid uint32) (uint32, error) {
	if uid >= fs.file.Header.NextUID {
		return 0, nil
	}
	if uid <= 1 {
		return fs.file.Header.MessagesCount, nil // every message is recent
	}
	if fs.recsDeferred() && !fs.pendingExpunge && fs.baseNextUID != 0 && uid >= fs.baseNextUID {
		// Above every base record: the recent ones are appends not loaded yet.
		var recent uint32
		for p := range fs.pendingUIDs {
			if p >= uid {
				recent++
			}
		}
		return recent, nil
	}
	if err := fs.ensureRecords(); err != nil {
		return 0, err
	}
	n := fs.recordCount()
	if fs.recs != nil && n > 0 {
		// The recent ones are the newest: the last chunk answers it alone, and
		// a mark at or below the first record says all, without the rest.
		last := (n - 1) / mailindex.ChunkRecords * mailindex.ChunkRecords
		if err := fs.recs.Load(last, n); err != nil {
			return 0, err
		}
		if uid >= fs.recUID(last) {
			i := last + sort.Search(n-last, func(i int) bool { return fs.recUID(last+i) >= uid })
			return uint32(n - i), nil
		}
		if err := fs.recs.Load(0, 1); err != nil {
			return 0, err
		}
		if uid <= fs.recUID(0) {
			return uint32(n), nil
		}
	}
	if err := fs.loadRecords(); err != nil {
		return 0, err
	}
	i := sort.Search(n, func(i int) bool { return fs.recUID(i) >= uid })
	return uint32(n - i), nil
}

// ClaimRecent moves the \Recent mark to the next UID under the folder hold, so
// of two sessions selecting at once exactly one gets each message.
func (u *userIndex) ClaimRecent(folderID uint64) (from, to uint32, err error) {
	err = u.withFolderSite(folderID, lockSiteClaimRecent, func(fs *folderState) error {
		from, to = fs.firstRecentUID(), fs.file.Header.NextUID
		if from >= to {
			from = to
			return nil
		}
		fs.file.Header.FirstRecentUID = to
		return fs.appendMutLog(encU32Update(48, to))
	})
	return from, to, err
}

// highestModSeq reads the modseq extension header.
func (fs *folderState) highestModSeq() (uint64, error) {
	ext := findExt(fs.file.Extensions, extNameModSeq)
	if ext == nil {
		return 0, nil
	}
	hdr, err := decodeModseqHdr(ext.HdrData)
	if err != nil {
		return 0, err
	}
	return hdr.HighestModSeq, nil
}

// bumpModSeqHeader increments highest_modseq and returns the new value; the
// caller flushes.
func (fs *folderState) bumpModSeqHeader() (uint64, error) {
	ext := findExt(fs.file.Extensions, extNameModSeq)
	if ext == nil {
		return 0, fmt.Errorf("fileindex: modseq extension missing")
	}
	hdr, err := decodeModseqHdr(ext.HdrData)
	if err != nil {
		return 0, err
	}
	hdr.HighestModSeq++
	ext.HdrData = encodeModseqHdr(hdr)
	return hdr.HighestModSeq, nil
}

// advanceModSeqAtLeast raises highest_modseq to target, for a caller that
// pre-allocated one: the header must reflect it without bumping past it.
func (fs *folderState) advanceModSeqAtLeast(target uint64) error {
	ext := findExt(fs.file.Extensions, extNameModSeq)
	if ext == nil {
		return fmt.Errorf("fileindex: modseq extension missing")
	}
	hdr, err := decodeModseqHdr(ext.HdrData)
	if err != nil {
		return err
	}
	if hdr.HighestModSeq < target {
		hdr.HighestModSeq = target
		ext.HdrData = encodeModseqHdr(hdr)
	}
	return nil
}

// flush rewrites the on-disk .index file from fs.file.
func (fs *folderState) flush() error {
	if fs.recordsLeft {
		return errRecordsLeft
	}
	// The base is written from every record: a writer's chunks all loaded.
	if err := fs.loadWriterRecords(); err != nil {
		return err
	}
	// flush persists Header.NextUID as ground truth and discards the log; name
	// the caller so a NextUID regression traces to the flush that wrote it.
	if pc, _, _, ok := runtime.Caller(1); ok {
		caller := "unknown"
		if fn := runtime.FuncForPC(pc); fn != nil {
			caller = fn.Name()
		}
		slog.Debug("fileindex: flush persisting header",
			"trace_id", fs.traceID, "folder", fs.folder, "caller", caller, "next_uid", fs.file.Header.NextUID,
			"messages_count", fs.file.Header.MessagesCount)
	}
	if fs.baseIdent != nil {
		// A loaded folder's directory is never made again: it was deleted.
		if _, err := os.Stat(fs.indexDir); errors.Is(err, os.ErrNotExist) {
			return fs.goneError()
		}
	} else if err := os.MkdirAll(fs.indexDir, 0o700); err != nil {
		return fmt.Errorf("fileindex/flush: mkdir: %w", err)
	}
	// Persisted as maintained, not re-derived: a record carrying no size summed
	// as zero costs the folder its quota on the first flush (#1728).
	fs.persistVsizeLocked()
	// Mint the lineage and record what this base absorbs before building it: a
	// crash before the truncation leaves a base that knows what it contains.
	prev := readLineage(fs.file)
	// Read from the log, not our own previous lineage: a pre-extension log
	// carries a constant, and assuming ours pairs a base with a foreign log.
	folded := prev.Lineage
	if lg, lerr := openLogRead(fs.indexPath); lerr == nil {
		if seq := lg.lineage(); seq != lineageUnknown {
			folded = seq
		}
		lg.close()
	}
	// Every base goes to disk in uid order, and says so (#2632).
	fs.orderRecords()
	next := lineageHdr{
		Lineage:       prev.Lineage + 1,
		FoldedLineage: folded,
		FoldedOffset:  uint64(fs.logSize),
		RecordsDigest: fs.digestRecords(),
		Flags:         lineageInUIDOrder,
	}
	// Lineages start above the pre-extension constant, so a stamped base cannot
	// claim such a log as its own and replay what it already absorbed.
	if next.Lineage < legacyLogLineage+1 {
		next.Lineage = legacyLogLineage + 1
	}
	if err := setLineage(fs.file, next); err != nil {
		return fmt.Errorf("fileindex/flush: lineage: %w", err)
	}
	// One truth for the header size, recomputed here: a path that grew an
	// extension without it produced a base Recreate refuses (#1285).
	if err := fs.syncHeaderSizeLocked(); err != nil {
		return err
	}
	fs.reconcileHeaderLocked()
	ri := fs.file.ToRecreateInput(fs.indexPath)
	if fs.recs != nil {
		// Chunks in another layout than the base will have go to it first.
		if err := fs.reencodeRecords(); err != nil {
			return err
		}
		ri.RecordBytes = fs.recs.Bytes()
	}
	if fs.volatileDir != "" {
		if err := os.MkdirAll(fs.volatileDir, 0o700); err != nil {
			return fmt.Errorf("fileindex/flush: mkdir volatile: %w", err)
		}
		ri.TmpDir = fs.volatileDir
	}
	// Durability off by default: the rename is atomic and a lost tail re-derives
	// from the log. Conversion removes the only other copy right after (#1524).
	ri.Fsync = fs.fsyncOnFlush
	if _, err := mailindex.Recreate(ri); err != nil {
		// A rejected base stays unwritable until someone sees WHY: the error
		// names a size disagreement, not which extension carries it (#1285).
		slog.Error("fileindex: base rewrite refused; the folder cannot be flushed",
			"folder", fs.folder, "err", err,
			"header_size", ri.Header.HeaderSize, "record_size", ri.Header.RecordSize,
			"extensions", extInventory(ri.Extensions),
			"keyword_names", len(fs.keywords.Names))
		return fmt.Errorf("fileindex/flush: recreate: %w", err)
	}
	// The base lists its extensions in layout order; an intro journalled after
	// this names one by its place there, so memory takes the same order: one
	// added since the last base sat elsewhere, and an update went to another
	// extension's header (#2645).
	if layout, lerr := mailindex.ComputeRecordLayout(fs.file.Extensions); lerr == nil {
		for i := range layout.Extensions {
			if e := findExt(fs.file.Extensions, layout.Extensions[i].Name); e != nil {
				layout.Extensions[i] = *e
			}
		}
		fs.file.Extensions = layout.Extensions
	}
	if fs.isGUIDStore() {
		fs.mergeGUIDLookup(prev, next, fs.logSize)
	}
	fs.lineage = next
	fs.baseFrom = "flush"
	fs.countersChecked = false
	fs.flushes++
	// Track base mtime+identity so the reload fast path fires after this flush.
	if st, _ := os.Stat(fs.indexPath); st != nil {
		fs.baseMod = st.ModTime()
		fs.baseIdent = st
	}
	return nil
}

// withFolder locks folderID's state, reloads and runs fn against the freshest
// committed state. A missing file is swallowed so the caller can createFresh.
// withFolderSite is withFolder with the caller recorded: a total naming no
// caller says how many acquisitions there were, not which to change (#1827).
func (u *userIndex) withFolderSite(folderID uint64, site string, fn func(*folderState) error) error {
	fs, err := u.state(folderID)
	if err != nil {
		return err
	}
	err = u.withFolderLockSite(fs, site, func() error {
		// The reload is inside the hold: two processes that read NextUID unheld
		// hand out the same uid (#1840). A refresh only reads.
		if site != lockSiteRefresh {
			release, err := fs.holdJournal(site)
			if err != nil {
				if gone := fs.missingBase(err); gone != nil {
					return gone
				}
				return err
			}
			defer release()
		}
		if err := fs.missingBase(fs.reload()); err != nil {
			return err
		}
		if site != lockSiteRefresh {
			if err := fs.verifyBaseLocked(site); err != nil {
				return err
			}
		}
		// A write may change any record: the writer's chunks are all loaded.
		// A delivery and the header's own changes read none (INDEX-MEMORY.md
		// §4): the deferred records wait for the next writer that does.
		if !headerOnlySite(site) {
			if err := fs.loadWriterRecords(); err != nil {
				return err
			}
			fs.verifyCountersLocked(site)
		}
		return fn(fs)
	})
	return u.evictIfGone(folderID, fs, err)
}

// missingBase lets a reload find no file only before anything is loaded; a
// loaded state whose base is gone is a folder another process deleted.
func (fs *folderState) missingBase(err error) error {
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if fs.file == nil {
		return nil
	}
	if _, serr := os.Stat(fs.indexPath); errors.Is(serr, os.ErrNotExist) {
		return fs.goneError()
	}
	return err
}

func (fs *folderState) goneError() error { return &mailbox.FolderGoneError{Folder: fs.folder} }

// state is folderID's open state; a deleted one answers ErrFolderGone until Close.
func (u *userIndex) state(folderID uint64) (*folderState, error) {
	u.mu.Lock()
	fs, ok := u.open[folderID]
	gone := ok && fs.gone
	u.mu.Unlock()
	switch {
	case !ok:
		return nil, fmt.Errorf("fileindex: folder %d not open", folderID)
	case gone:
		return nil, fs.goneError()
	}
	return fs, nil
}

// evictIfGone marks a deleted folder's state gone and drops its route, so the
// next open starts afresh while holders of the old id keep the same answer.
func (u *userIndex) evictIfGone(folderID uint64, fs *folderState, err error) error {
	if !errors.Is(err, mailbox.ErrFolderGone) {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.markGoneLocked(folderID, fs)
	return err
}

func (u *userIndex) markGoneLocked(folderID uint64, fs *folderState) {
	fs.closeFDs()
	fs.gone = true
	if u.byDir != nil && u.byDir[fs.indexDir] == folderID {
		delete(u.byDir, fs.indexDir)
	}
}

// reload rereads the on-disk state into fs. Caller MUST hold the folder
// lock (exclusive for writers, shared for readers), so a concurrent
// locked compaction cannot leave fs with a torn view. Stages:
//
//  1. Neither base .index nor .index.log changed: return immediately.
//  2. Base unchanged, log grew: apply only the new log entries.
//  3. Base changed: full re-read of base + remaining log.
func (fs *folderState) reload() error {
	if freezeReload && !fs.recordsLeft {
		// Test seam: the snapshot a process keeps when a reload decides nothing
		// changed. An explicit refresh sees through it, as it must.
		return nil
	}
	return fs.reloadNow()
}

// reloadNow is reload without the seam: what an explicit refresh asks for.
func (fs *folderState) reloadNow() error {
	// One wrapper for every path out of the read (#1344), naming the folder so
	// layers above answer per folder rather than per account.
	return asCorrupt(fs.folder, fs.reloadLocked())
}

// asCorrupt names the folder on an error meaning the disk holds what this
// version does not read -- the data's state, and it stops at one folder.
func asCorrupt(folder string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, mailindex.ErrMajorMismatch) || errors.Is(err, mailindex.ErrShortRead) ||
		errors.Is(err, mailindex.ErrEndian) {
		return &mailbox.CorruptIndexError{Folder: folder, Err: err}
	}
	return err
}

// reloadLocked reads the folder's change again. A base its open log does not
// pair with means the two were read at different moments: both are read
// again, a bounded number of times, and never paired by replaying the log
// whole, as the reference reopens its index on a map it cannot prove.
func (fs *folderState) reloadLocked() error {
	for attempt := 0; ; attempt++ {
		err := fs.reloadOnceLocked()
		if !errors.Is(err, errStalePair) {
			return err
		}
		if attempt >= baseReadAttempts {
			metricStalePair.WithLabelValues("reload", "failed").Inc()
			slog.Error("fileindex: the base and its log kept not pairing; the read fails",
				"user", fs.user, "folder", fs.folder, "attempts", attempt+1)
			return fmt.Errorf("fileindex/reload: %s %s: %w", fs.user, fs.folder, err)
		}
		metricStalePair.WithLabelValues("reload", "retried").Inc()
	}
}

func (fs *folderState) reloadOnceLocked() error {
	t0 := time.Now()
	nextUIDBefore := uint32(0)
	if fs.file != nil {
		nextUIDBefore = fs.file.Header.NextUID
	}
	baseStat, baseErr := os.Stat(fs.indexPath)

	// Open the log ONCE and take its identity, size, header and body from that
	// one descriptor. Reading the header by path and the body by another open
	// leaves a window: a sibling's compaction between the two makes the pairing
	// describe one file while the replay reads another, and the replay then
	// starts at an offset that means nothing in the file it is reading. The
	// lock used to exclude that; a lock-free reader has to exclude it by
	// construction.
	lg, lgErr := openLogRead(fs.indexPath)
	if lgErr != nil {
		return fmt.Errorf("fileindex/reload: log: %w", lgErr)
	}
	defer lg.close()
	if afterReloadLogOpen != nil {
		afterReloadLogOpen()
	}
	logStat := lg.stat
	newLogSize := lg.size
	logReplaced := false
	if fs.logFD != nil && logStat != nil && !fdMatchesFile(fs.logFD, logStat) {
		logReplaced = true
		slog.Debug("fileindex: .log replaced under open fd, dropping stale handle",
			"folder", fs.folder)
		fs.closeFDs()
	}

	var newBaseMod time.Time
	if baseStat != nil {
		newBaseMod = baseStat.ModTime()
	}

	// Identity, since coarse mtime resolution hides a same-tick replace. True
	// only when both stats are known and differ; unknown falls back to mtime.
	baseReplaced := fs.baseIdent != nil && baseStat != nil && !os.SameFile(fs.baseIdent, baseStat)

	// Fast path, never taken when the log was replaced: a concurrent compaction
	// rewrote the base too, and its new mtime may coincide with the cached one.
	if !logReplaced && !baseReplaced && !fs.recordsLeft && newBaseMod == fs.baseMod && newLogSize == fs.logSize {
		slog.Debug("fileindex: reload fast-path",
			"trace_id", fs.traceID, "folder", fs.folder,
			"log_size", fs.logSize,
			"base_mod", fs.baseMod.UnixNano(),
			"next_uid", nextUIDBefore,
			"dur_ms", time.Since(t0).Milliseconds())
		return nil
	}
	recordsBefore := 0
	if fs.file != nil {
		recordsBefore = fs.recordCount()
	}
	slog.Debug("fileindex: reload full",
		"trace_id", fs.traceID, "folder", fs.folder,
		"new_log_size", newLogSize,
		"old_log_size", fs.logSize,
		"new_base_mod", newBaseMod.UnixNano(),
		"old_base_mod", fs.baseMod.UnixNano(),
		"next_uid_before", nextUIDBefore,
		"dur_ms", time.Since(t0).Milliseconds())

	// Base file changed (or first open, or the log was replaced): full reload.
	if newBaseMod != fs.baseMod || baseReplaced || fs.file == nil || logReplaced || fs.recordsLeft {
		if baseErr != nil {
			return fmt.Errorf("fileindex/reload: %w", baseErr)
		}
		// A rewritten base often holds exactly what this handle holds -- a
		// compaction folding in the applied log. The digest proves it: several
		// paths fold the same log, so offsets agreeing is not enough (#1228).
		// Only a writer holding every record can prove the new base holds the
		// same: chunks it never loaded belong to a base that is gone.
		if fs.file != nil && !logReplaced && !fs.recordsLeft && (fs.recs == nil || fs.recs.AllLoaded()) {
			if h, perr := peekLineage(fs.indexPath); perr == nil && h.Lineage != lineageUnknown &&
				h.FoldedLineage == fs.lineage.Lineage && uint64(fs.logSize) >= h.FoldedOffset &&
				h.RecordsDigest == fs.digestRecords() {
				fs.lineage = h
				fs.baseMod = newBaseMod
				fs.baseIdent = baseStat
				fs.baseFrom = "adopt"
				fs.countersChecked = false
				fs.logSize = 0
				// The records are the ones we hold -- that is what the digest
				// proved -- but the extension HEADERS are not covered by it,
				// and a base is rewritten for them alone: registering a
				// keyword name changes no record. Keeping the stale registry
				// here made a bitmask bit set by another process decode to no
				// name at all, so a custom keyword set over IMAP was invisible
				// over JMAP (#1278).
				if err := fs.refreshExtStateFromDisk(); err != nil {
					return err
				}
				metricReload.WithLabelValues("adopt").Inc()
				return fs.applyLogTail(lg)
			}
		}
		mf, recs, err := openWriterBase(fs)
		if err != nil {
			return fmt.Errorf("fileindex/reload: %w", err)
		}
		if staleWith(readLineage(mf), mf.Header.IndexID, lg) {
			return errStalePair
		}
		fs.newBaseLoaded(mf)
		fs.file, fs.recs = mf, recs
		fs.recordsLeft = false
		if err := fs.refreshExtState(); err != nil {
			return err
		}
		fs.baseMod = newBaseMod
		fs.baseIdent = baseStat
		fs.lineage = readLineage(mf)
		fs.baseFrom = "reload"
		fs.countersChecked = false
		// Where to resume in the log the base did not fully absorb: without the
		// pairing this restarts from zero, relying on idempotence nobody declared.
		fs.logSize = 0
		if off, paired := replayStart(fs.lineage, lg.lineage()); paired {
			fs.logSize = off
		}
	}

	if err := fs.applyLogTail(lg); err != nil {
		return err
	}
	fs.ensureVsizeLocked()
	// Report how the record set changed so a "message not visible after
	// delivery" case shows whether the record was picked up.
	slog.Debug("fileindex: reload applied",
		"trace_id", fs.traceID, "folder", fs.folder,
		"records_before", recordsBefore,
		"records_after", fs.recordCount(),
		"next_uid_before", nextUIDBefore,
		"next_uid_after", fs.file.Header.NextUID,
		"log_size", fs.logSize,
		"dur_ms", time.Since(t0).Milliseconds())
	return nil
}

// applyLogTail folds in what the log gained past this handle -- both reload and
// adopt end here, since a new base's writer may already have appended to it.
func (fs *folderState) applyLogTail(lg *logReader) error {
	if lg.size > fs.logSize {
		// fs.logSize comes from applyLog's confirmed return, not the pre-call
		// stat: an append mid-read is re-applied by the next reload.
		if confirmedEnd, err := fs.applyLogFrom(lg, fs.logSize); errors.Is(err, errLogIndexIDMismatch) {
			// Stale log from a previous mailbox at this path: flush the
			// current base and reset the log.
			slog.Warn("fileindex: discarding log with mismatched IndexID, re-flushing base",
				"folder", fs.folder)
			// Conservative: those expunges were a different mailbox's, and
			// raising the floor costs a resync where leaving it costs a phantom.
			if floorErr := fs.stampExpungeFloorLocked(); floorErr != nil {
				return fmt.Errorf("fileindex/reload: stamp floor after indexid mismatch: %w", floorErr)
			}
			if flushErr := fs.flush(); flushErr != nil {
				return fmt.Errorf("fileindex/reload: flush after indexid mismatch: %w", flushErr)
			}
			if truncErr := rotateLog(fs.indexPath, fs.file.Header.IndexID, fs.lineage.Lineage, fs.logStartModSeq(), false); truncErr != nil {
				return fmt.Errorf("fileindex/reload: truncate after indexid mismatch: %w", truncErr)
			}
			fs.logSize = 0
		} else if err != nil {
			return err
		} else {
			fs.logSize = confirmedEnd
		}
	}
	return nil
}

// SaveFolder persists header-level mutations from f. Record-state changes are
// ignored; callers use AppendMessage, UpdateFlags or ExpungeMessage.
func (u *userIndex) SaveFolder(f *mailbox.Folder) error {
	return u.withFolderSite(f.ID, lockSiteSaveFolder, func(fs *folderState) error {
		return fs.flush()
	})
}

// AdoptUIDSpace sets UIDVALIDITY and next UID from a store that records them,
// refusing a folder that holds messages -- changing the UID space of a mailbox
// a session may have seen is what UIDVALIDITY exists to prevent.
func (u *userIndex) AdoptUIDSpace(folderID uint64, uidValidity, nextUID uint32) error {
	if uidValidity == 0 {
		return fmt.Errorf("fileindex/adopt: uid validity 0")
	}
	return u.withFolderSite(folderID, lockSiteAdoptUidSpace, func(fs *folderState) error {
		if n := fs.recordCount(); n > 0 {
			return fmt.Errorf("fileindex/adopt: folder %q holds %d messages: %w",
				fs.folder, n, mailbox.ErrUIDSpaceInUse)
		}
		slog.Info("fileindex: adopting a recorded uid space", "user", u.username,
			"folder", fs.folder, "uid_validity", uidValidity, "next_uid", nextUID,
			"was_uid_validity", fs.file.Header.UIDValidity)
		fs.file.Header.UIDValidity = uidValidity
		if nextUID > fs.file.Header.NextUID {
			fs.file.Header.NextUID = nextUID
		}
		u.rememberIdentity(fs.folder, uidValidity)
		return fs.flush()
	})
}

// AppendMessage records m as a new on-disk record; m.UID must already be
// assigned, by AllocateUID or by an external authority.
func (u *userIndex) AppendMessage(folderID uint64, m *mailbox.MessageMeta) error {
	if err := u.withFolderSite(folderID, lockSiteAppend, func(fs *folderState) error {
		// next_uid_before exposes a UID-reuse race: a commit below it means the
		// counter advanced past this UID since AllocateUID ran.
		slog.Debug("fileindex: committing pre-allocated uid", "trace_id", fs.traceID,
			"user", u.username, "folder", fs.folder, "uid", m.UID, "next_uid_before", fs.file.Header.NextUID)
		if err := u.claimIssued(fs, folderID, m.UID); err != nil {
			return err
		}
		rec, err := fs.appendLockedWith(m, nil)
		if err != nil {
			return err
		}
		if err := fs.flushAppend(rec); err != nil {
			return err
		}
		u.trackAppendedGUID(fs, m)
		u.compactLogIfNeeded(fs)
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// FolderVSize returns the aggregate the quota backend sums, from the hdr-vsize
// cache. A read, taken as one: through the write path it cost an exclusive lock
// per folder before every save (#1634).
func (u *userIndex) FolderVSize(folderID uint64) (bytes uint64, messages uint32, err error) {
	err = u.withFolderHeaderUnlocked(folderID, func(fs *folderState) error {
		bytes = fs.vsize.Vsize
		messages = fs.vsize.MessageCount
		return nil
	})
	return bytes, messages, err
}

// RecomputeVSize rebuilds the hdr-vsize aggregate from the per-record extension
// and persists it -- the admin path for a corrupt one; normal reads self-heal.
func (u *userIndex) RecomputeVSize(folderID uint64) error {
	return u.withFolderSite(folderID, lockSiteRecomputeVsize, func(fs *folderState) error {
		fs.recalcVsizeLocked()
		fs.persistVsizeLocked()
		return fs.flush()
	})
}

// GUIDBackfillNeeded reads the guid extension header; an index predating it
// decodes as pending, which is exactly the set still carrying zero GUIDs.
func (u *userIndex) GUIDBackfillNeeded(folderID uint64) (bool, error) {
	var need bool
	err := u.withFolderHeaderUnlocked(folderID, func(fs *folderState) error {
		ext := findExt(fs.file.Extensions, extNameGUID)
		need = ext == nil || decodeGUIDHdr(ext.HdrData) != guidStateComplete
		return nil
	})
	return need, err
}

// SetGUIDs stamps GUIDs onto records that have none and flips the header to
// complete, leaving existing ones alone -- so an interrupted pass resumes.
func (u *userIndex) SetGUIDs(folderID uint64, guids map[uint32][16]byte) error {
	var zero [16]byte
	return u.withFolderSite(folderID, lockSiteSetGuids, func(fs *folderState) error {
		var stamped []mailbox.GUIDRecord
		// An index written before the extension existed needs it added first;
		// existing records gain 16 zero bytes on the next write.
		if err := fs.declareRecordExtLocked(extNameGUID, encodeGUIDHdr(guidStatePending),
			guidRecSize, 1, fs.file.Header.UIDValidity); err != nil {
			return err
		}
		var upds []mailindex.TxExtRecUpdate
		for seq := range fs.recordCount() {
			uid := fs.recUID(seq)
			g, ok := guids[uid]
			if !ok || g == zero {
				continue
			}
			if have, _ := fs.recExt(seq, extNameGUID); decodeGUIDRec(have) != zero {
				continue // already stamped: never rewrite an assigned identity
			}
			upds = append(upds, mailindex.TxExtRecUpdate{UID: uid, Data: encodeGUIDRec(g)})
			stamped = append(stamped, mailbox.GUIDRecord{GUID: g, FolderGUID: fs.hdr.MailboxGUID, UID: uid})
		}
		recs, err := fs.extRecRecords(extNameGUID, upds)
		if err != nil {
			return err
		}
		// The header flips to complete after an intro that names the extension.
		if len(recs) == 0 {
			intro, ierr := fs.extIntroRecord(extNameGUID)
			if ierr != nil {
				return ierr
			}
			recs = [][]byte{intro}
		}
		recs = append(recs, encLogRec(mailindex.TxTypeExtHdrUpdate, 0,
			mailindex.EncodeTxExtHdrUpdatePayload(mailindex.TxExtHdrUpdate{Offset: 0, Data: encodeGUIDHdr(guidStateComplete)})))
		if err := fs.journalRecords(recs); err != nil {
			return err
		}
		u.trackStampedGUIDs(fs, stamped)
		return nil
	})
}

// AllocateUID reserves and persists the next UID for the caller to pass to Save
// and AppendMessage; a crash between them burns it, and the rebuild reconciles.
// One cross-process lock covers the read-modify-write window.
func (u *userIndex) AllocateUID(folderID uint64) (uint32, error) {
	var assigned uint32
	err := u.withFolderSite(folderID, lockSiteAllocateUid, func(fs *folderState) error {
		uid := fs.file.Header.NextUID
		if uid == 0 {
			uid = 1
		}
		if uid > mailbox.MaxUID {
			return fmt.Errorf("fileindex/allocate: next uid %d: %w", uid, mailbox.ErrUIDSpaceFull)
		}
		fs.file.Header.NextUID = uid + 1
		assigned = uid
		// Pairs with the "committing pre-allocated uid" log in AppendMessage;
		// the gap between them is the caller's Save() window.
		slog.Debug("fileindex: uid allocated", "trace_id", fs.traceID, "user", u.username, "folder", fs.folder, "uid", assigned)
		return fs.appendMutLog(encU32Update(28, fs.file.Header.NextUID))
	})
	if err == nil {
		u.issue(folderID, assigned)
	}
	return assigned, err
}

func (u *userIndex) AllocateAndAppend(folderID uint64, m *mailbox.MessageMeta) error {
	return u.AllocateAndAppendNamed(folderID, m, nil)
}

// AllocateAndAppendNamed settles the name inside the cycle that hands out the
// uid: a second cycle would take the folder key twice for one APPEND (#1704).
func (u *userIndex) AllocateAndAppendNamed(folderID uint64, m *mailbox.MessageMeta, name func(uint32) (string, error)) error {
	var stamped func(uint32) (string, *mailbox.MaildirStamp, error)
	if name != nil {
		stamped = func(uid uint32) (string, *mailbox.MaildirStamp, error) {
			n, err := name(uid)
			return n, nil, err
		}
	}
	return u.AllocateAndAppendStamped(folderID, m, stamped)
}

// AllocateAndAppendStamped is AllocateAndAppendNamed recording the uid list
// stamp the naming answered with, in the same hold (#2643).
func (u *userIndex) AllocateAndAppendStamped(folderID uint64, m *mailbox.MessageMeta, name func(uint32) (string, *mailbox.MaildirStamp, error)) error {
	var carried func(uint32) (string, *mailbox.MaildirStamp, *mailbox.DirCarry, error)
	if name != nil {
		carried = func(uid uint32) (string, *mailbox.MaildirStamp, *mailbox.DirCarry, error) {
			n, s, err := name(uid)
			return n, s, nil, err
		}
	}
	return u.AllocateAndAppendCarried(folderID, m, carried)
}

// AllocateAndAppendCarried is AllocateAndAppendStamped with the directory
// times the save moved carried in the same journal write (#2661).
func (u *userIndex) AllocateAndAppendCarried(folderID uint64, m *mailbox.MessageMeta, name func(uint32) (string, *mailbox.MaildirStamp, *mailbox.DirCarry, error)) error {
	if err := u.withFolderSite(folderID, lockSiteAppend, func(fs *folderState) error {
		next := fs.file.Header.NextUID
		if next == 0 {
			next = 1
		}
		if m.WantUID >= next && m.WantUID <= mailbox.MaxUID {
			next = m.WantUID
		}
		if next > mailbox.MaxUID {
			return fmt.Errorf("fileindex/append: next uid %d: %w", next, mailbox.ErrUIDSpaceFull)
		}
		fs.file.Header.NextUID = next + 1
		m.UID = next
		var stamp *mailbox.MaildirStamp
		if name != nil {
			_, s, carry, nerr := name(m.UID)
			if nerr != nil {
				return nerr
			}
			stamp = s
			if carry != nil {
				if was, ok := fs.maildirStampLocked(); ok && was.HasDirs() {
					base := was
					if s != nil {
						base = fs.keepDirsOf(*s)
					}
					c := carriedStamp(base, carry.Pre, carry.Post)
					stamp = &c
				}
			}
		}
		rec, err := fs.appendLockedWith(m, nil)
		if err != nil {
			return err
		}
		records, err := fs.appendLogRecords(rec)
		if err != nil {
			return err
		}
		// The stamp goes in the append's journal write, as the reference
		// commits both in one transaction; a first one registers it after.
		registered := true
		if stamp != nil {
			srecs, ok, serr := fs.maildirStampRecords(*stamp)
			if serr != nil {
				return serr
			}
			if registered = ok; ok && len(srecs) > 0 {
				if err := fs.applyRecords(srecs); err != nil {
					return err
				}
				records = append(records, srecs...)
			}
		}
		if err := fs.appendMutLog(records...); err != nil {
			return err
		}
		if !registered {
			if err := fs.addMaildirStampLocked(*stamp); err != nil {
				return err
			}
		}
		u.trackAppendedGUID(fs, m)
		u.compactLogIfNeeded(fs)
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// appendLocked is the in-memory half of AppendMessage; caller holds the folder
// lock. A non-zero m.ModSeq is pre-allocated and recorded as-is; zero bumps the
// counter and writes the new value back into m.
func (fs *folderState) appendLocked(m *mailbox.MessageMeta) error {
	_, err := fs.appendLockedWith(m, nil)
	return err
}

// appendLockedWith appends m with extra record extensions set, and returns the
// record as journalled. The record reaches memory through the one replay.
func (fs *folderState) appendLockedWith(m *mailbox.MessageMeta, extra map[string][]byte) ([]byte, error) {
	if m.UID == 0 {
		return nil, fmt.Errorf("fileindex/append: UID=0 (use AllocateUID first)")
	}
	if m.UID > mailbox.MaxUID {
		return nil, fmt.Errorf("fileindex/append: uid %d: %w", m.UID, mailbox.ErrUIDSpaceFull)
	}
	// One uid, one record: a second one hides a message from every client (#2083).
	if taken, err := fs.uidTaken(m.UID); err != nil {
		return nil, err
	} else if taken {
		return nil, fmt.Errorf("fileindex/append: uid %d: %w", m.UID, mailbox.ErrUIDInUse)
	}
	fs.debugSizelessAppend(m)
	var modseq uint64
	if m.ModSeq != 0 {
		modseq = m.ModSeq
		if err := fs.advanceModSeqAtLeast(modseq); err != nil {
			return nil, err
		}
	} else {
		var err error
		modseq, err = fs.bumpModSeqHeader()
		if err != nil {
			return nil, err
		}
	}
	prevKwCount := len(fs.keywords.Names)
	kwBits, kwReg, err := keywordsBitmaskFor(fs.keywords, m.Keywords)
	if err != nil {
		return nil, err
	}
	fs.keywords = kwReg
	if err := fs.persistKeywordRegistry(); err != nil {
		return nil, err
	}
	// The registry grew: persist the extension headers so a cross-pod reader
	// can decode the bitmasks. Rare -- first use of each name only.
	if len(fs.keywords.Names) > prevKwCount {
		if err := fs.flush(); err != nil {
			return nil, err
		}
	}
	flags := mailindex.MailFlag(imapFlagsToIndex(m.Flags))
	if m.AltTier {
		flags |= mailindex.FlagBackend
	}
	// The extensions first, then the record in the layout they leave.
	if m.MapUID != 0 || m.SaveDate != 0 {
		fs.ensureMdboxExtLocked()
	}
	if err := fs.ensureVsizeExtLocked(); err != nil {
		slog.Warn("fileindex: vsize extension not declared", "folder", fs.folder, "err", err)
	}
	rec, err := fs.newRecord(m.UID, flags)
	if err != nil {
		return nil, err
	}
	rec.set(extNameModSeq, encodeModseqRec(modseq))
	rec.set(extNameKeywords, encodeKeywordsRec(kwBits))
	rec.set(extNameInternalDate, encodeIdateRec(m.InternalDate))
	rec.set(extNameVsize, encodeVsizeRec(m.RFC822Size()))
	rec.set(extNameGUID, encodeGUIDRec(m.GUID))
	// mdbox's storage key and every store's save date (zero map_uid
	// elsewhere), so SAVED* read when the message was saved, not received.
	if m.MapUID != 0 || m.SaveDate != 0 {
		rec.set(extNameMdbox, encodeMdboxRec(m.MapUID, m.SaveDate))
	}
	if m.VirtualBacking != 0 {
		rec.set(extNameVirtual, encodeVirtualRec(m.VirtualBacking, m.VirtualRealUID))
	}
	for name, v := range extra {
		rec.set(name, v)
	}
	// The aggregate takes the record only when it is the next one and has a
	// size: anything else waits for the pass that counts above it (#2638).
	if size := m.RFC822Size(); size != 0 && fs.vsizeCurrentBefore(m.UID) {
		fs.vsize.Vsize += uint64(size)
		fs.vsize.MessageCount++
		fs.vsize.HighestUID = m.UID
	} else if size == 0 && findExt(fs.file.Extensions, extNameVsize) != nil && !fs.isGUIDStore() {
		fs.logVsizeStop(m.UID)
	}
	recs, err := fs.appendRecords(rec.raw)
	if err != nil {
		return nil, err
	}
	if err := fs.applyChecked(recs, true); err != nil {
		return nil, err
	}
	m.ModSeq = modseq
	return rec.raw, nil
}

// UpdateFlags replaces the flag set + keyword set for one UID.
// Bumps modseq for that record + the folder header.
func (u *userIndex) UpdateFlags(folderID uint64, uid uint32, flags, keywords []string) error {
	return u.writeFlags(folderID, uid, flags, keywords, flagsReplace)
}

// AddFlags unions flags and keywords against the record as the lock finds it,
// unlike UpdateFlags's absolute list, which overwrites changes since an earlier
// read -- the implicit \Seen of a non-PEEK FETCH being that caller (#1250).
func (u *userIndex) AddFlags(folderID uint64, uid uint32, flags, keywords []string) error {
	return u.writeFlags(folderID, uid, flags, keywords, flagsAdd)
}

// RemoveFlags clears flags and keywords, leaving the rest as the lock finds
// them: AddFlags's counterpart, since UpdateFlags needs a whole set read earlier.
func (u *userIndex) RemoveFlags(folderID uint64, uid uint32, flags, keywords []string) error {
	return u.writeFlags(folderID, uid, flags, keywords, flagsRemove)
}

// flagWriteMode selects what writeFlags does with the flags it is given.
type flagWriteMode int

const (
	flagsReplace flagWriteMode = iota
	flagsAdd
	flagsRemove
)

// writeFlags is the shared body: replace the flag set, union with it, or
// subtract from it.
func (u *userIndex) writeFlags(folderID uint64, uid uint32, flags, keywords []string, mode flagWriteMode) error {
	return u.withFolderSite(folderID, lockSiteWriteFlags, func(fs *folderState) error {
		modseq, err := fs.bumpModSeqHeader()
		if err != nil {
			return err
		}
		recs, werr := fs.writeFlagsLocked(uid, flags, keywords, mode, modseq)
		if werr != nil {
			return werr
		}
		if err := fs.appendMutLog(recs...); err != nil {
			return err
		}
		// Every write checks the thresholds, not only appends: a folder
		// written only by flag changes grew its log without bound (#2791).
		u.compactLogIfNeeded(fs)
		return nil
	})
}

// writeFlagsLocked is the in-memory half of a flag write, returning the log
// records it needs so a transaction can carry a command's worth (#1827).
func (fs *folderState) writeFlagsLocked(uid uint32, flags, keywords []string, mode flagWriteMode, modseq uint64) ([][]byte, error) {
	// The record's own keywords and flags under the lock: Add/Remove fold
	// into them, so one set since the caller's read is not dropped.
	seq, found := fs.recSeqOfUID(uid)
	var have []string
	var old mailindex.MailFlag
	if found {
		data, _ := fs.recExt(seq, extNameKeywords)
		have = keywordsFromBitmask(fs.keywords, decodeKeywordsRec(data))
		old = fs.recFlags(seq)
	}
	if mode == flagsAdd {
		keywords = unionStrings(have, keywords)
	} else if mode == flagsRemove {
		keywords = subtractStrings(have, keywords)
	}
	_, kwReg, err := keywordsBitmaskFor(fs.keywords, keywords)
	if err != nil {
		return nil, err
	}
	fs.keywords = kwReg
	if err := fs.persistKeywordRegistry(); err != nil {
		return nil, err
	}
	newFlags := mailindex.MailFlag(imapFlagsToIndex(flags))
	seen, deleted := fs.file.Header.SeenMessagesCount, fs.file.Header.DeletedMessagesCount
	if found {
		// Preserve the backend-private AltTier bit; IMAP STORE must not
		// clear a tier marker it knows nothing about.
		newFlags |= old & mailindex.FlagBackend
		switch mode {
		case flagsAdd:
			newFlags |= old
		case flagsRemove:
			newFlags = old &^ mailindex.MailFlag(imapFlagsToIndex(flags))
		}
		seen = moveCount(seen, old, newFlags, mailindex.FlagSeen)
		deleted = moveCount(deleted, old, newFlags, mailindex.FlagDeleted)
	}
	recs := [][]byte{
		encLogRec(mailindex.TxTypeModseqUpdate, 0, mailindex.EncodeTxModseqUpdatePayload([]mailindex.TxModseqUpdate{{
			UID: uid, ModSeqLow32: uint32(modseq), ModSeqHigh32: uint32(modseq >> 32),
		}})),
		encLogRec(mailindex.TxTypeFlagUpdate, 0, mailindex.EncodeTxFlagUpdatePayload([]mailindex.TxFlagUpdate{{
			UID1: uid, UID2: uid, AddFlags: newFlags, RemoveFlags: ^newFlags,
		}})),
	}
	recs = append(recs, keywordLogRecords(uid, have, keywords)...)
	recs = append(recs, encU32Update(40, seen), encU32Update(44, deleted))
	// The writer learns its own change from the records it journals, through
	// the one replay (INDEX-MEMORY.md §4).
	if err := fs.applyRecords(recs); err != nil {
		return nil, err
	}
	return recs, nil
}

// applyRecords applies journal records the writer is about to append, through
// the replay every reader of the journal uses.
func (fs *folderState) applyRecords(recs [][]byte) error { return fs.applyChecked(recs, false) }

// applyChecked is applyRecords for records whose appended uids the writer has
// already found absent, so the replay does not search for them again.
func (fs *folderState) applyChecked(recs [][]byte, checked bool) error {
	layout, err := mailindex.ComputeRecordLayout(fs.file.Extensions)
	if err != nil {
		return fmt.Errorf("fileindex/apply: record layout: %w", err)
	}
	if err := fs.reencodeRecords(); err != nil {
		return err
	}
	st := replayState{layout: layout, checked: checked}
	for _, rec := range recs {
		if replaySeam != nil {
			if err := replaySeam(); err != nil {
				return err
			}
		}
		hdr, err := mailindex.DecodeTxHeader(rec)
		if err != nil {
			return fmt.Errorf("fileindex/apply: %w", err)
		}
		if err := fs.applyRecord(hdr.Type.Kind(), rec[8:hdr.Size], &st, -1); err != nil {
			return err
		}
	}
	return nil
}

// MarkFolderCorrupt persists the FSCKD header flag (header offset 20) so
// the next open triggers a reactive rebuild. Idempotent.
func (u *userIndex) MarkFolderCorrupt(folderID uint64) error {
	return u.withFolderSite(folderID, lockSiteMarkCorrupt, func(fs *folderState) error {
		if fs.file.Header.Flags&mailindex.HdrFlagFsckd != 0 {
			return nil
		}
		fs.file.Header.Flags |= mailindex.HdrFlagFsckd
		return fs.appendMutLog(encU32Update(20, uint32(fs.file.Header.Flags)))
	})
}

// ClearFolderCorrupt clears the FSCKD marker after a successful rebuild.
func (u *userIndex) ClearFolderCorrupt(folderID uint64) error {
	return u.withFolderSite(folderID, lockSiteMarkCorrupt, func(fs *folderState) error {
		if fs.file.Header.Flags&mailindex.HdrFlagFsckd == 0 {
			return nil
		}
		fs.file.Header.Flags &^= mailindex.HdrFlagFsckd
		return fs.appendMutLog(encU32Update(20, uint32(fs.file.Header.Flags)))
	})
}

// flagsMultiLocked applies a batch of flag changes and returns its log records,
// bumping each UID's own modseq, which is what CONDSTORE addresses (#1827).
func (fs *folderState) flagsMultiLocked(updates map[uint32]mailbox.FlagsUpdate, result map[uint32]mailbox.FlagsResult) ([][]byte, error) {
	{
		// Collect all unique keyword sets across the batch to register them first.
		allKWs := make([]string, 0)
		seen := make(map[string]struct{})
		for _, upd := range updates {
			for _, kw := range upd.Keywords {
				if _, ok := seen[kw]; !ok {
					seen[kw] = struct{}{}
					allKWs = append(allKWs, kw)
				}
			}
		}
		if len(allKWs) > 0 {
			_, kwReg, err := keywordsBitmaskFor(fs.keywords, allKWs)
			if err != nil {
				return nil, err
			}
			fs.keywords = kwReg
			if err := fs.persistKeywordRegistry(); err != nil {
				return nil, err
			}
		}

		var modseqUpdates []mailindex.TxModseqUpdate
		var flagUpdates []mailindex.TxFlagUpdate
		var keywordRecs [][]byte
		seenCount, deleted := fs.file.Header.SeenMessagesCount, fs.file.Header.DeletedMessagesCount
		for seq := range fs.recordCount() {
			uid := fs.recUID(seq)
			upd, ok := updates[uid]
			if !ok {
				continue
			}
			old := fs.recFlags(seq)
			kwData, _ := fs.recExt(seq, extNameKeywords)
			modseq, err := fs.bumpModSeqHeader()
			if err != nil {
				return nil, err
			}
			// Add/Remove name only what changes, so the set is resolved here
			// against the held record -- the caller's would be as old as its read.
			kwWanted := upd.Keywords
			have := keywordsFromBitmask(fs.keywords, decodeKeywordsRec(kwData))
			if upd.Mode == mailbox.FlagsAdd {
				kwWanted = unionStrings(have, upd.Keywords)
			} else if upd.Mode == mailbox.FlagsRemove {
				kwWanted = subtractStrings(have, upd.Keywords)
			}
			_, kwReg2, err := keywordsBitmaskFor(fs.keywords, kwWanted)
			if err != nil {
				return nil, err
			}
			fs.keywords = kwReg2
			newFlags := mailindex.MailFlag(imapFlagsToIndex(upd.Flags))
			switch upd.Mode {
			case mailbox.FlagsAdd:
				newFlags |= old
			case mailbox.FlagsRemove:
				newFlags = old &^ newFlags
			}
			newFlags |= old & mailindex.FlagBackend
			keywordRecs = append(keywordRecs, keywordLogRecords(uid, have, kwWanted)...)
			seenCount = moveCount(seenCount, old, newFlags, mailindex.FlagSeen)
			deleted = moveCount(deleted, old, newFlags, mailindex.FlagDeleted)
			result[uid] = mailbox.FlagsResult{
				ModSeq:   modseq,
				Flags:    indexFlagsToIMAP(uint8(newFlags)),
				Keywords: kwWanted,
			}
			modseqUpdates = append(modseqUpdates, mailindex.TxModseqUpdate{
				UID: uid, ModSeqLow32: uint32(modseq), ModSeqHigh32: uint32(modseq >> 32),
			})
			flagUpdates = append(flagUpdates, mailindex.TxFlagUpdate{
				UID1: uid, UID2: uid, AddFlags: newFlags, RemoveFlags: ^newFlags,
			})
		}
		if len(modseqUpdates) == 0 {
			return nil, nil
		}
		recs := []([]byte){
			encLogRec(mailindex.TxTypeModseqUpdate, 0, mailindex.EncodeTxModseqUpdatePayload(modseqUpdates)),
			encLogRec(mailindex.TxTypeFlagUpdate, 0, mailindex.EncodeTxFlagUpdatePayload(flagUpdates)),
		}
		recs = append(recs, keywordRecs...)
		recs = append(recs, encU32Update(40, seenCount), encU32Update(44, deleted))
		if err := fs.applyRecords(recs); err != nil {
			return nil, err
		}
		return recs, nil
	}
}

// ExpungeMessage writes a TxTypeExpungeGUID log entry and drops the in-memory
// record; Vanished reads those entries later to satisfy QRESYNC.
func (u *userIndex) ExpungeMessage(folderID uint64, uid uint32) error {
	var gone uint32
	if err := u.withFolderSite(folderID, lockSiteExpunge, func(fs *folderState) error {
		modseq, err := fs.bumpModSeqHeader()
		if err != nil {
			return err
		}
		fs.cacheGone = 0
		recs, eerr := fs.expungeLocked(uid, modseq)
		if eerr != nil || len(recs) == 0 {
			return eerr
		}
		if err := fs.appendMutLog(recs...); err != nil {
			return err
		}
		// After the folder's write: a miss marks the folder by a base rewrite.
		u.trackExpungedGUID(fs, uid)
		gone = fs.cacheGone
		u.compactLogIfNeeded(fs)
		return nil
	}); err != nil {
		return err
	}
	u.noteCacheExpunged(folderID, gone)
	return nil
}

// expungeLocked removes one record and returns the log records the change
// needs, so a transaction can write a command's worth of them at once (#1827).
func (fs *folderState) expungeLocked(uid uint32, modseq uint64) ([][]byte, error) {
	seq, ok := fs.recSeqOfUID(uid)
	if !ok {
		return nil, nil // already expunged
	}
	flags := fs.recFlags(seq)
	if h := fs.file.Header; h.MessagesCount == 0 ||
		flags&mailindex.FlagSeen != 0 && h.SeenMessagesCount == 0 ||
		flags&mailindex.FlagDeleted != 0 && h.DeletedMessagesCount == 0 {
		// A counter the expunge would take below zero: the header was wrong
		// before it. Recounted from the records first, as the reference
		// sends a wrong counter to its check, so the journal never carries
		// a wrapped count.
		if err := fs.recountHeaderLocked(); err != nil {
			return nil, err
		}
		if seq, ok = fs.recSeqOfUID(uid); !ok {
			return nil, nil
		}
		flags = fs.recFlags(seq)
	}
	messages, seen, deleted := fs.file.Header.MessagesCount-1, fs.file.Header.SeenMessagesCount, fs.file.Header.DeletedMessagesCount
	if flags&mailindex.FlagSeen != 0 {
		seen--
	}
	if flags&mailindex.FlagDeleted != 0 {
		deleted--
	}
	if c, _ := fs.recExt(seq, extNameCache); decodeCacheRec(c) != 0 {
		fs.cacheGone++
	}

	// 28-byte payload: uid(4)+guid(16)+modseq(8). Compatible with
	// scanExpungesSince which reads the same layout.
	expPayload := make([]byte, 28)
	le := binary.LittleEndian
	le.PutUint32(expPayload[0:], uid)
	// The MESSAGE's GUID, the only place identity survives the record. The
	// mailbox GUID here once gave every expunge the same value -- invisible
	// to QRESYNC, unusable by anything addressing by id (#1216).
	g, _ := fs.recExt(seq, extNameGUID)
	msgGUID := decodeGUIDRec(g)
	copy(expPayload[4:20], msgGUID[:])
	le.PutUint64(expPayload[20:], modseq)
	recs := [][]byte{
		encLogRec(mailindex.TxTypeExpungeGUID, mailindex.TxExpungeProt, expPayload),
		encU32Update(32, messages),
		encU32Update(40, seen),
		encU32Update(44, deleted),
	}
	if err := fs.applyRecords(recs); err != nil {
		return nil, err
	}
	return recs, nil
}

// GetMessages returns every record whose UID falls in uids; empty uids
// means all records. Output is sorted by UID ascending.
func (u *userIndex) GetMessages(folderID uint64, uids mailbox.SeqSet) ([]*mailbox.MessageMeta, error) {
	return u.getMessages(folderID, uids)
}

// GetMessagesUnlocked answers without the cross-process lock where the files
// prove their own consistency: for readers answering a client and deciding
// nothing. A caller driving a write or delete must use GetMessages (#1249).
func (u *userIndex) GetMessagesUnlocked(folderID uint64, uids mailbox.SeqSet) ([]*mailbox.MessageMeta, error) {
	return u.getMessages(folderID, uids)
}

func (u *userIndex) getMessages(folderID uint64, uids mailbox.SeqSet) ([]*mailbox.MessageMeta, error) {
	var out []*mailbox.MessageMeta
	err := u.withFolderROUnlocked(folderID, func(fs *folderState) error {
		out = out[:0] // a read the base moved under runs again
		if err := fs.loadRecords(); err != nil {
			return err
		}
		fs.eachRecordIn(uids, func(i int) { out = append(out, fs.metaAt(i)) })
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out, nil
}

// eachRecordIn calls fn for every loaded record whose uid uids holds, once
// each and in uid order. A set naming uids is searched range by range, so a
// read of a few uids costs what they hold, not the folder; a set that means
// every uid walks them all.
func (fs *folderState) eachRecordIn(uids mailbox.SeqSet, fn func(i int)) {
	n := fs.recordCount()
	ranges, all := uidRanges(uids)
	if all {
		for i := range n {
			fn(i)
		}
		recordsRead.Add(int64(n))
		return
	}
	for _, r := range ranges {
		i, _ := fs.recSeqOfUID(r.lo)
		for ; i < n && fs.recUID(i) <= r.hi; i++ {
			fn(i)
			recordsRead.Add(1)
		}
	}
}

type uidRange struct{ lo, hi uint32 }

// uidRanges turns a set into sorted, disjoint ranges with the bounds
// seqSetContains gives it: To 0 is open-ended, a range whose start is past its
// end holds nothing. all is true for a set that holds every uid.
func uidRanges(s mailbox.SeqSet) (out []uidRange, all bool) {
	if len(s) == 0 {
		return nil, true
	}
	for _, r := range s {
		if r.From == 0 && r.To == 0 {
			return nil, true
		}
		hi := r.To
		if hi == 0 {
			hi = ^uint32(0)
		}
		if r.From > hi {
			continue
		}
		out = append(out, uidRange{lo: r.From, hi: hi})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].lo < out[j].lo })
	merged := out[:0]
	for _, r := range out {
		if k := len(merged) - 1; k >= 0 && (r.lo <= merged[k].hi || merged[k].hi != ^uint32(0) && r.lo == merged[k].hi+1) {
			if r.hi > merged[k].hi {
				merged[k].hi = r.hi
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged, false
}

// recordsRead counts the records reads of messages visited: what a reconcile
// costs the index, as a number a test asserts rather than a claim.
var recordsRead atomic.Int64

// RecordsRead is how many records reads of messages have visited since the
// process started. Test seam.
func RecordsRead() int64 { return recordsRead.Load() }

// metaAt decodes the loaded record at i.
func (fs *folderState) metaAt(i int) *mailbox.MessageMeta {
	uid, flags := fs.recUID(i), fs.recFlags(i)
	ext := func(name string) []byte { v, _ := fs.recExt(i, name); return v }
	backing, realUID := decodeVirtualRec(ext(extNameVirtual))
	mapUID, saveDate := decodeMdboxRec(ext(extNameMdbox))
	meta := &mailbox.MessageMeta{
		UID:            uid,
		MapUID:         mapUID,
		SaveDate:       saveDate,
		VirtualBacking: backing,
		VirtualRealUID: realUID,
		Flags:          indexFlagsToIMAP(uint8(flags)),
		FlagsDirty:     flags&mailindex.FlagDirty != 0,
		Size:           decodeVsizeRec(ext(extNameVsize)),
		VSize:          decodeVsizeRec(ext(extNameVsize)),
		AltTier:        flags&mailindex.FlagBackend != 0,
	}
	if data, ok := fs.recExt(i, extNameModSeq); ok {
		meta.ModSeq = decodeModseqRec(data)
	}
	if data, ok := fs.recExt(i, extNameKeywords); ok {
		meta.Keywords = keywordsFromBitmask(fs.keywords, decodeKeywordsRec(data))
	}
	if data, ok := fs.recExt(i, extNameCache); ok {
		meta.CacheOffset = decodeCacheRec(data)
		meta.CacheCRC = decodeCacheRec(ext(extNameCacheCRC))
	}
	if data, ok := fs.recExt(i, extNameInternalDate); ok {
		meta.InternalDate = decodeIdateRec(data)
	}
	if data, ok := fs.recExt(i, extNameGUID); ok {
		meta.GUID = decodeGUIDRec(data)
	}
	return meta
}

// Vanished returns every UID expunged with modseq above sinceModSeq, driving
// the QRESYNC VANISHED response (RFC 7162); reaches is false when the history
// no longer goes back that far, and the list is then not the whole answer.
func (u *userIndex) Vanished(folderID uint64, sinceModSeq uint64) (uids []uint32, reaches bool, err error) {
	err = u.withFolderSite(folderID, lockSiteVanishedGuids, func(fs *folderState) error {
		var herr error
		reaches, herr = fs.historyLocked(sinceModSeq, func(uid uint32, _ [16]byte) {
			uids = append(uids, uid)
		})
		return herr
	})
	return uids, reaches, err
}

// Keywords returns the current keyword registry.
func (u *userIndex) Keywords(folderID uint64) ([]string, error) {
	return u.keywords(folderID)
}

// KeywordsUnlocked is Keywords for SELECT: a keyword declared a moment later
// appears on the next command, the staleness the protocol accepts (#1249).
func (u *userIndex) KeywordsUnlocked(folderID uint64) ([]string, error) {
	return u.keywords(folderID)
}

func (u *userIndex) keywords(folderID uint64) ([]string, error) {
	var out []string
	err := u.withFolderHeaderUnlocked(folderID, func(fs *folderState) error {
		out = append([]string(nil), fs.keywords.Names...)
		return nil
	})
	return out, err
}

// ResetFolder replaces every record with the supplied set, preserving
// UIDValidity, folder GUID and indexID; NextUID is set past max(records.UID).
// Returns the dropped UIDs so the caller can invalidate their FTS documents.
// A surviving record keeps its own ModSeq, highest_modseq advances to the max
// carried in, and a record with none is stamped fresh -- a rebuild changing
// nothing leaves the header untouched, with nothing to signal QRESYNC.
func (u *userIndex) ResetFolder(folderID uint64, records []*mailbox.MessageMeta) ([]mailbox.ExpungedCopy, error) {
	var expunged []mailbox.ExpungedCopy
	err := u.withFolderSite(folderID, lockSiteResetFolder, func(fs *folderState) error {
		var rerr error
		expunged, rerr = u.resetFolderLocked(fs, records)
		return rerr
	})
	return expunged, err
}

// AlignUIDSpace takes the store's UID space, as the reference does: a different
// UIDVALIDITY over records is another generation, and they are dropped (#2083).
func (u *userIndex) AlignUIDSpace(folderID uint64, uidValidity, nextUID uint32) (uint32, bool, error) {
	var current uint32
	need := false
	if err := u.withFolderHeaderUnlocked(folderID, func(fs *folderState) error {
		current = fs.file.Header.UIDValidity
		need = (uidValidity != 0 && current != uidValidity) || nextUID > fs.file.Header.NextUID
		return nil
	}); err != nil {
		return 0, false, err
	}
	if !need {
		return current, false, nil
	}
	reset := false
	err := u.withFolderSite(folderID, lockSiteAlignUIDSpace, func(fs *folderState) error {
		was := fs.file.Header.UIDValidity
		if uidValidity == 0 {
			// No space of its own to take: only the uids its rows already hold.
			if nextUID > fs.file.Header.NextUID {
				fs.file.Header.NextUID = nextUID
			}
			current = was
			return fs.flush()
		}
		if was != uidValidity && fs.recordCount() > 0 {
			dropped := fs.recordCount()
			if _, err := u.resetFolderLocked(fs, nil); err != nil {
				return err
			}
			// Keyed by uid, so it names other messages now; it is rebuilt on demand.
			if err := os.Remove(filepath.Join(fs.indexDir, "pop3.uidl")); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("fileindex/align-uid-space: drop pop3.uidl: %w", err)
			}
			reset = true
			metricUIDSpaceReset.Inc()
			slog.Warn("fileindex: UIDVALIDITY changed; the folder's records are dropped and its messages come back as new",
				"trace_id", fs.traceID, "user", u.username, "folder", fs.folder,
				"was", was, "now", uidValidity, "dropped", dropped)
		}
		fs.file.Header.UIDValidity = uidValidity
		if nextUID > fs.file.Header.NextUID {
			fs.file.Header.NextUID = nextUID
		}
		current = uidValidity
		if was != uidValidity {
			u.rememberIdentity(fs.folder, uidValidity)
		}
		return fs.flush()
	})
	return current, reset, err
}

// resetFolderLocked is ResetFolder's body; the caller holds the folder.
func (u *userIndex) resetFolderLocked(fs *folderState, records []*mailbox.MessageMeta) ([]mailbox.ExpungedCopy, error) {
	var expunged []mailbox.ExpungedCopy
	err := func() error {
		highest, err := fs.highestModSeq()
		if err != nil {
			return err
		}
		// What the folder held before the reset, with each record's identity:
		// a dropped one is retracted from the search index by it (#1986).
		before := make(map[uint32][16]byte, fs.recordCount())
		for seq := range fs.recordCount() {
			g, _ := fs.recExt(seq, extNameGUID)
			before[fs.recUID(seq)] = decodeGUIDRec(g)
		}

		var raws [][]byte
		layout, err := fs.recordLayout()
		if err != nil {
			return err
		}
		fs.file.Header.MessagesCount = 0
		fs.file.Header.SeenMessagesCount = 0
		fs.file.Header.DeletedMessagesCount = 0

		var maxUID uint32
		fresh := highest     // fresh modseq counter for records that carry none
		maxModseq := highest // header must reflect the greatest modseq present
		kept := make(map[uint32]struct{}, len(records))
		for _, m := range records {
			if m == nil || m.UID == 0 {
				continue
			}
			kwBits, kwReg, err := keywordsBitmaskFor(fs.keywords, m.Keywords)
			if err != nil {
				return err
			}
			fs.keywords = kwReg
			modseq := m.ModSeq
			if modseq == 0 {
				fresh++
				modseq = fresh
			}
			if modseq > maxModseq {
				maxModseq = modseq
			}
			flags := mailindex.MailFlag(imapFlagsToIndex(m.Flags))
			rec := newRecordIn(layout, m.UID, flags)
			rec.set(extNameModSeq, encodeModseqRec(modseq))
			rec.set(extNameKeywords, encodeKeywordsRec(kwBits))
			rec.set(extNameVsize, encodeVsizeRec(m.RFC822Size()))
			rec.set(extNameGUID, encodeGUIDRec(m.GUID))
			if m.MapUID != 0 || m.SaveDate != 0 {
				// The storage key travels with the record, or a rebuilt folder
				// would hold messages that name no storage (#1700); the save
				// date with it.
				rec.set(extNameMdbox, encodeMdboxRec(m.MapUID, m.SaveDate))
			}
			if m.VirtualBacking != 0 {
				// Likewise the copy a virtual record names: without it the
				// next sync cannot tell which message this uid was.
				rec.set(extNameVirtual, encodeVirtualRec(m.VirtualBacking, m.VirtualRealUID))
			}
			raws = append(raws, rec.raw)
			kept[m.UID] = struct{}{}
			fs.file.Header.MessagesCount++
			if flags&mailindex.FlagSeen != 0 {
				fs.file.Header.SeenMessagesCount++
			}
			if flags&mailindex.FlagDeleted != 0 {
				fs.file.Header.DeletedMessagesCount++
			}
			if m.UID > maxUID {
				maxUID = m.UID
			}
		}
		if err := fs.replaceRecords(raws); err != nil {
			return err
		}
		if err := fs.advanceModSeqAtLeast(maxModseq); err != nil {
			return err
		}
		for uid, guid := range before {
			if _, ok := kept[uid]; !ok {
				expunged = append(expunged, mailbox.ExpungedCopy{UID: uid, GUID: guid})
			}
		}
		if maxUID >= fs.file.Header.NextUID {
			fs.file.Header.NextUID = maxUID + 1
		}
		if err := fs.persistKeywordRegistry(); err != nil {
			return err
		}
		if err := fs.stampExpungeFloorLocked(); err != nil {
			return err
		}
		if err := fs.flush(); err != nil {
			return err
		}
		// Truncate the log so stale TxAppend records don't resurface
		// when another process replays the log after ResetFolder.
		fs.closeFDs()
		if err := rotateLog(fs.indexPath, fs.file.Header.IndexID, fs.lineage.Lineage, fs.logStartModSeq(), false); err != nil {
			return err
		}
		fs.logSize = 0
		// The store holds what the folder holds: a rebuild replaces records
		// and their identities together.
		var recorded []mailbox.GUIDRecord
		for _, m := range records {
			if m == nil || m.UID == 0 || m.GUID == ([16]byte{}) {
				continue
			}
			recorded = append(recorded, mailbox.GUIDRecord{
				GUID: m.GUID, FolderGUID: fs.hdr.MailboxGUID, UID: m.UID,
				InternalDate: m.InternalDate.Unix(),
			})
		}
		u.trackReplacedFolder(fs, recorded)
		// Log kept vs dropped counts so a "missing after rebuild" message can
		// be traced to the dropped set.
		slog.Debug("fileindex: reset folder",
			"folder", fs.folder,
			"records_before", len(before),
			"records_after", fs.recordCount(),
			"dropped", len(expunged))
		return nil
	}()
	if err != nil {
		return nil, err
	}
	sort.Slice(expunged, func(i, j int) bool { return expunged[i].UID < expunged[j].UID })
	return expunged, nil
}

// SetAltTier sets or clears FlagBackend on the named records, after AltMove,
// so Fetch skips the primary open for cold-tier messages.
func (u *userIndex) SetAltTier(folderID uint64, filenames []string, altTier bool) error {
	if len(filenames) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(filenames))
	for _, f := range filenames {
		set[f] = struct{}{}
	}
	return u.withFolderSite(folderID, lockSiteSetAltTier, func(fs *folderState) error {
		// The tier is a flag bit, as in the reference: a flag update, not an
		// extension record.
		var upds []mailindex.TxFlagUpdate
		for seq := range fs.recordCount() {
			m, _ := fs.recExt(seq, extNameMdbox)
			mapUID, _ := decodeMdboxRec(m)
			if _, ok := set[strconv.FormatUint(uint64(mapUID), 10)]; !ok {
				continue
			}
			if (fs.recFlags(seq)&mailindex.FlagBackend != 0) == altTier {
				continue
			}
			uid := fs.recUID(seq)
			upd := mailindex.TxFlagUpdate{UID1: uid, UID2: uid, RemoveFlags: mailindex.FlagBackend}
			if altTier {
				upd = mailindex.TxFlagUpdate{UID1: uid, UID2: uid, AddFlags: mailindex.FlagBackend}
			}
			upds = append(upds, upd)
		}
		if len(upds) == 0 {
			return nil
		}
		return fs.journalRecords(append([][]byte{encLogRec(mailindex.TxTypeFlagUpdate, 0, mailindex.EncodeTxFlagUpdatePayload(upds))},
			fs.absoluteCounters()...))
	})
}

// OptimizeIndex folds pending log records into the base and truncates it, so
// Vanished(since) is then empty below the current highest.
func (u *userIndex) OptimizeIndex(folderID uint64) error {
	return u.withFolderSite(folderID, lockSiteOptimize, func(fs *folderState) error {
		return fs.foldLocked()
	})
}

// VanishedGUIDs is Vanished by message identity. complete is false when a
// record cannot be named: an expunge predating the field holds the MAILBOX's
// GUID, dropped rather than handed out as an id naming no message.
func (u *userIndex) VanishedGUIDs(folderID uint64, sinceModSeq uint64) (copies []mailbox.ExpungedCopy, complete bool, err error) {
	complete = true
	err = u.withFolderSite(folderID, lockSiteVanishedGuids, func(fs *folderState) error {
		reaches, herr := fs.historyLocked(sinceModSeq, func(uid uint32, g [16]byte) {
			if g == fs.hdr.MailboxGUID || g == ([16]byte{}) {
				complete = false
				return
			}
			copies = append(copies, mailbox.ExpungedCopy{UID: uid, GUID: g})
		})
		if !reaches {
			complete = false
		}
		return herr
	})
	return copies, complete, err
}

// FolderStamp stats the folder's two files without opening it, so a cached
// marker costs two stats instead of a read and a replay. A missing file is -1,
// keeping "not there" and "empty" apart.
func (u *userIndex) FolderStamp(folder string) (mailbox.FolderStamp, error) {
	indexPath := indexPathFor(u.indexDir(folder))
	stamp := mailbox.FolderStamp{BaseSize: -1, LogSize: -1}
	if st, err := os.Stat(indexPath); err == nil {
		stamp.BaseSize, stamp.BaseMod = st.Size(), st.ModTime()
	}
	if st, err := os.Stat(indexPath + ".log"); err == nil {
		stamp.LogSize, stamp.LogMod = st.Size(), st.ModTime()
	}
	return stamp, nil
}

// ExpungeFloor reports the modseq below which "what was expunged since" can no
// longer be answered; zero means the log still holds the whole history. A
// caller below the floor must degrade -- a fresh JMAP listing, an empty
// VANISHED (EARLIER) -- not read an empty answer as "nothing was deleted"
// (#1216).
func (u *userIndex) ExpungeFloor(folderID uint64) (uint64, error) {
	var floor uint64
	err := u.withFolderSite(folderID, lockSiteExpungeFloor, func(fs *folderState) error {
		fs.pruneKeptLogLocked(fs.log2MaxAge)
		floor = fs.expungeFloorLocked()
		return nil
	})
	return floor, err
}

// JournalSizes reports the base and log sizes now; a missing log is -1, a state
// drivers reach on purpose. Measured here since the paths are this package's and
// a caller reconstructing them would drift.
func (u *userIndex) JournalSizes(folderID uint64) (int64, int64, error) {
	fs, err := u.state(folderID)
	if err != nil {
		return 0, 0, err
	}
	return fileSize(fs.indexPath), fileSize(fs.indexPath + ".log"), nil
}

// fileSize is the size of path, or -1 when it cannot be stat'd.
func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return st.Size()
}

// persistKeywordRegistry encodes fs.keywords back into the keywords
// extension's HdrData.
func (fs *folderState) persistKeywordRegistry() error {
	ext := findExt(fs.file.Extensions, extNameKeywords)
	if ext == nil {
		return fmt.Errorf("fileindex: keywords extension missing")
	}
	ext.HdrData = encodeKeywordsHdr(fs.keywords)
	ext.HdrSize = uint32(len(ext.HdrData))
	// Recompute header size since the extension header may have
	// grown / shrunk.
	exts := fs.file.Extensions
	extBytes, err := mailindex.EncodeExtHeaders(exts)
	if err != nil {
		return err
	}
	fs.file.Header.HeaderSize = uint32(mailindex.HeaderMinSize) + uint32(len(extBytes))
	return nil
}

// syncHeaderSizeLocked recomputes Header.HeaderSize the way Recreate validates
// it -- a barrier every write passes, not a rule every writer must remember.
func (fs *folderState) syncHeaderSizeLocked() error {
	extBytes, err := mailindex.EncodeExtHeaders(fs.file.Extensions)
	if err != nil {
		return fmt.Errorf("fileindex: encode extension headers: %w", err)
	}
	want := uint32(mailindex.HeaderMinSize) + uint32(len(extBytes))
	if fs.file.Header.HeaderSize != want {
		slog.Debug("fileindex: header size corrected before flush",
			"folder", fs.folder, "was", fs.file.Header.HeaderSize, "now", want)
		fs.file.Header.HeaderSize = want
	}
	return nil
}

// adoptLegacy populates fs from a legacy-decoded snapshot; caller
// flushes afterwards to materialise the current format.
func (fs *folderState) adoptLegacy(snap legacySnapshot) error {
	exts := defaultExtensions(snap.UIDValidity, snap.MailboxGUID)
	mf, err := mailindex.NewFile(snap.IndexID, exts)
	if err != nil {
		return err
	}
	mf.Header.UIDValidity = snap.UIDValidity
	mf.Header.NextUID = snap.NextUID
	mf.Header.MessagesCount = uint32(len(snap.Records))
	fs.file = mf
	raws := make([][]byte, 0, len(snap.Records))
	layout, err := fs.recordLayout()
	if err != nil {
		return err
	}
	for _, lr := range snap.Records {
		if lr.flags&mailindex.FlagSeen != 0 {
			mf.Header.SeenMessagesCount++
		}
		if lr.flags&mailindex.FlagDeleted != 0 {
			mf.Header.DeletedMessagesCount++
		}
		rec := newRecordIn(layout, lr.uid, lr.flags)
		rec.set(extNameModSeq, encodeModseqRec(lr.modseq))
		rec.set(extNameKeywords, encodeKeywordsRec(lr.kwBits))
		raws = append(raws, rec.raw)
	}
	if modseqExt := findExt(mf.Extensions, extNameModSeq); modseqExt != nil {
		modseqExt.HdrData = encodeModseqHdr(modseqHdr{HighestModSeq: snap.HighestModSeq})
	}
	if err := fs.replaceRecords(raws); err != nil {
		return err
	}
	fs.hdr = dboxHdr{MailboxGUID: snap.MailboxGUID}
	fs.keywords = snap.Keywords
	if err := fs.persistKeywordRegistry(); err != nil {
		return err
	}
	return nil
}

// ---- per-record encoders -----------------------------------

func encodeModseqRec(v uint64) []byte {
	out := make([]byte, modseqRecSize)
	binary.LittleEndian.PutUint64(out, v)
	return out
}

func decodeModseqRec(b []byte) uint64 {
	if len(b) < modseqRecSize {
		return 0
	}
	return binary.LittleEndian.Uint64(b)
}

func encodeKeywordsRec(bits uint32) []byte {
	out := make([]byte, keywordsRecSize)
	binary.LittleEndian.PutUint32(out, bits)
	return out
}

func decodeKeywordsRec(b []byte) uint32 {
	if len(b) < keywordsRecSize {
		return 0
	}
	return binary.LittleEndian.Uint32(b)
}

// ---- log file expunge tracking -----------------------------

// scanExpungesSince returns the UIDs from every TxTypeExpungeGUID record whose
// embedded modseq is above sinceModSeq.
func scanExpungesSince(indexPath string, sinceModSeq uint64) ([]uint32, error) {
	var out []uint32
	err := scanExpungeRecords(indexPath, sinceModSeq, func(uid uint32, _ [16]byte) {
		out = append(out, uid)
	})
	return out, err
}

// scanExpungeRecords walks the journal in one read, handing every expunge above
// sinceModSeq to fn: it runs on every VANISHED and QRESYNC reconnect (#1849).
func scanExpungeRecords(indexPath string, sinceModSeq uint64, fn func(uint32, [16]byte)) error {
	lg, err := openLogRead(indexPath)
	if err != nil {
		return fmt.Errorf("fileindex/log scan: open: %w", err)
	}
	defer lg.close()
	return scanLogExpunges(lg, sinceModSeq, fn)
}

// historyLocked decides and reads under the one hold its caller has: the floor
// and the expunges come from the same kept log, which no fold or ageing can
// replace in between. reaches false says the floor is above sinceModSeq, and
// nothing is scanned.
func (fs *folderState) historyLocked(sinceModSeq uint64, fn func(uint32, [16]byte)) (bool, error) {
	fs.pruneKeptLogLocked(fs.log2MaxAge)
	kept, keptOK := fs.keptLog(fs.log2MaxAge)
	if keptOK {
		defer kept.close()
	}
	floor := fs.stampedFloorLocked()
	if keptOK && kept.hdr.InitialModSeq != 0 && kept.hdr.InitialModSeq < floor {
		floor = kept.hdr.InitialModSeq
	}
	if floor > sinceModSeq {
		return false, nil
	}
	lg, err := openLogRead(fs.indexPath)
	if err != nil {
		return false, fmt.Errorf("fileindex/log scan: open: %w", err)
	}
	defer lg.close()
	if keptOK && (!lg.ok || lg.hdr.InitialModSeq == 0 || sinceModSeq < lg.hdr.InitialModSeq) {
		if err := scanLogExpunges(kept, sinceModSeq, fn); err != nil {
			return false, err
		}
	}
	return true, scanLogExpunges(lg, sinceModSeq, fn)
}

func scanLogExpunges(lg *logReader, sinceModSeq uint64, fn func(uint32, [16]byte)) error {
	if lg.f == nil || !lg.ok {
		return nil // absent, empty or unreadable log
	}
	start := int64(mailindex.LogHeaderSize)
	tail, terr := readTail(lg.ra, start, lg.size)
	if terr != nil {
		return terr
	}

	le := binary.LittleEndian
	want := mailindex.TxTypeExpungeGUID | mailindex.TxType(mailindex.TxExpungeProt)
	for at := int64(0); at+8 <= int64(len(tail)); {
		txHdr, derr := mailindex.DecodeTxHeader(tail[at : at+8])
		if derr != nil {
			break // torn write; what follows it cannot be read
		}
		payloadLen := int64(txHdr.Size) - 8
		if payloadLen < 0 || at+8+payloadLen > int64(len(tail)) {
			break
		}
		payload := tail[at+8 : at+8+payloadLen]
		at += 8 + payloadLen
		if txHdr.Type.Kind() != want {
			continue
		}
		// The 20-byte form carries no modseq, so it cannot be placed in time.
		if len(payload) < 28 || le.Uint64(payload[20:]) <= sinceModSeq {
			continue
		}
		var guid [16]byte
		copy(guid[:], payload[4:20])
		fn(le.Uint32(payload[0:]), guid)
	}
	return nil
}

// ---- mutation log (Phase 2.5) --------------------------------

// encLogRec encodes a complete tx record: 8-byte TxHeader + payload.
func encLogRec(txType mailindex.TxType, extraType mailindex.TxTypeFlags, payload []byte) []byte {
	hdrBuf := make([]byte, 8)
	_ = mailindex.EncodeTxHeader(hdrBuf, mailindex.TxHeader{
		Size: uint32(8 + len(payload)),
		Type: mailindex.TxTypeFlags(txType) | extraType,
	})
	out := make([]byte, 8+len(payload))
	copy(out, hdrBuf)
	copy(out[8:], payload)
	return out
}

// keywordLogRecords journals a keyword change with the NAME inside the record,
// so a replay learns the bit and its meaning without an external registry -- an
// unseen name gets the next bit. An emptied set is one RESET.
func keywordLogRecords(uid uint32, have, want []string) [][]byte {
	added := subtractStrings(want, have)
	removed := subtractStrings(have, want)
	if len(added) == 0 && len(removed) == 0 {
		return nil
	}
	if len(want) == 0 {
		return [][]byte{encLogRec(mailindex.TxTypeKeywordReset, 0,
			mailindex.EncodeTxKeywordResetPayload([]mailindex.TxKeywordReset{{UID1: uid, UID2: uid}}))}
	}
	out := make([][]byte, 0, len(added)+len(removed))
	for _, set := range []struct {
		names  []string
		modify uint8
	}{{added, mailindex.TxKeywordModifyAdd}, {removed, mailindex.TxKeywordModifyRemove}} {
		for _, name := range set.names {
			out = append(out, encLogRec(mailindex.TxTypeKeywordUpdate, 0,
				mailindex.EncodeTxKeywordUpdatePayload(mailindex.TxKeywordUpdate{
					ModifyType: set.modify,
					Name:       name,
					UIDRanges:  []mailindex.TxKeywordUIDRange{{UID1: uid, UID2: uid}},
				})))
		}
	}
	return out
}

// encU32Update encodes a TxTypeHeaderUpdate record patching a single uint32
// field at the given byte offset of the base index header.
func encU32Update(offset uint16, v uint32) []byte {
	data := make([]byte, 4)
	binary.LittleEndian.PutUint32(data, v)
	return encLogRec(mailindex.TxTypeHeaderUpdate, 0,
		mailindex.EncodeTxHeaderUpdatePayload(mailindex.TxHeaderUpdate{Offset: offset, Data: data}))
}

// holdJournal excludes another process for one cycle. The lock file sits beside
// the journal: locking it would create it empty before the base exists (#1840).
func (fs *folderState) holdJournal(site string) (func(), error) {
	return fs.holdJournalFor(site, locktimes.Get().IndexLogWait)
}

// holdJournalFor is holdJournal with the wait named: dropping a stump is
// opportunistic, so it asks briefly rather than queueing behind a writer.
func (fs *folderState) holdJournalFor(site string, wait time.Duration) (func(), error) {
	if fs.journalHeld {
		return func() {}, nil
	}
	h, err := filelock.Take(fs.indexPath+".lock", fs.lockMethod, wait)
	if err != nil {
		return nil, fmt.Errorf("fileindex/journal: lock: %w", err)
	}
	fs.journalHeld = true
	metricLockAcquired.WithLabelValues("exclusive", site).Inc()
	heldFrom := time.Now()
	return func() {
		fs.journalHeld = false
		if rerr := h.Release(); rerr != nil {
			slog.Warn("fileindex: releasing the journal lock", "folder", fs.folder, "err", rerr)
		}
		metricLockHold.WithLabelValues("exclusive", site).Observe(time.Since(heldFrom).Seconds())
	}, nil
}

// The write and the sync are seamed apart: a full disk refuses after part of
// the group is down, and a sync can fail with all of it down. What is left
// behind differs, and both have to be reproducible (#1831).
var (
	mutLogWrite = func(f *os.File, buf []byte) (int, error) { return f.Write(buf) }
	mutLogSync  = func(f *os.File) error { return f.Sync() }
)

func writeMutLog(f *os.File, buf []byte) (int, error) { return mutLogWrite(f, buf) }

func syncMutLog(f *os.File) error { return mutLogSync(f) }

// journalWriteError names what the volume refused and counts it: a caller must
// be able to answer "later" rather than "this server is broken" (#1831).
func journalWriteError(folder string, err error) error {
	reason := "other"
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		reason = "no-space"
		err = &mailbox.NoSpaceError{Folder: folder, Err: err}
	}
	metricJournalWriteFailed.WithLabelValues(reason).Inc()
	return fmt.Errorf("fileindex/mutlog: write: %w", err)
}

// logEnd is where the next append lands: with O_APPEND the offset is not it.
func logEnd(f *os.File) (int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("fileindex/mutlog: stat: %w", err)
	}
	return st.Size(), nil
}

// stumpGrew is the seam for the window between the read and the hold: a row
// cannot otherwise land bytes there.
var stumpGrew = func() {}

// The journal's waits are settings: storage.index_stump_lock_wait_ms before
// dropping a stump (the next pass drops it just as well, so nothing queues for
// it), storage.index_log_lock_wait for a writer (the hold is one write(2), so a
// longer wait is a wedged mount, #1840), and storage.index_guid_rebuild_lock_wait
// for the GUID store rebuild, which queues behind one writer.

// appendMutLog writes pre-encoded tx records wrapped in a BOUNDARY, atomic on
// recovery. Caller holds fs.mu; closeFDs() runs before the log is replaced.
func (fs *folderState) appendMutLog(records ...[]byte) error {
	// A commit under a lock that is no longer ours is refused (#2835).
	if err := locks.Check(); err != nil {
		return err
	}
	t0 := time.Now()

	if fs.logFD == nil {
		logPath := fs.indexPath + ".log"
		f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return fmt.Errorf("fileindex/mutlog: open: %w", err)
		}
		st, _ := f.Stat()
		if st != nil && st.Size() == 0 {
			// FileSeq carries the base's lineage, so a reader can tell whether
			// this log belongs to the base it holds.
			hdr := mailindex.NewLogHeader(fs.file.Header.IndexID, fs.lineage.Lineage, uint32(nowUnix()))
			hdr.InitialModSeq = fs.logStartModSeq()
			if err := hdr.Encode(f); err != nil {
				_ = f.Close()
				return fmt.Errorf("fileindex/mutlog: write header: %w", err)
			}
		} else if st != nil {
			fs.logSize = st.Size()
		}
		fs.logFD = f
	}

	// Compute total size: 12-byte BOUNDARY record + all sub-records.
	subSize := 0
	for _, rec := range records {
		subSize += len(rec)
	}
	boundary := encLogRec(mailindex.TxTypeBoundary, 0,
		mailindex.EncodeTxBoundaryPayload(mailindex.TxBoundary{Size: uint32(12 + subSize)}))

	// One write: the BOUNDARY and its sub-records must land together, or a
	// concurrent applyLog truncates a committed update.
	buf := make([]byte, 0, 12+subSize)
	buf = append(buf, boundary...)
	for _, rec := range records {
		buf = append(buf, rec...)
	}
	// The hold is one group: O_APPEND alone orders bytes, it does not keep two
	// processes' groups from interleaving inside one record (#1840).
	release, err := fs.holdJournal("mutlog-append")
	if err != nil {
		return err
	}
	// The length before the write, taken under the hold: a full disk refuses
	// after writing part of the group, and a group the BOUNDARY promises whole
	// is what every reader replays (#1831).
	wrote := int64(0)
	before, serr := logEnd(fs.logFD)
	if serr != nil {
		err = serr
	} else {
		var n int
		tWrite := time.Now()
		n, err = writeMutLog(fs.logFD, buf)
		wrote = int64(n)
		mailboxmetrics.ObserveIO(fs.driverLabel(), mailboxmetrics.OpIndexJournal, time.Since(tWrite), wrote)
		if err == nil && fs.fsync.SyncsIndex() {
			err = mailboxmetrics.TimeFsync(fs.driverLabel(), func() error { return syncMutLog(fs.logFD) })
		}
	}
	if err != nil && wrote > 0 {
		// Under the same hold: releasing first lets the next writer append
		// after the stump, and the reader parsing from there reads garbage.
		if terr := fs.logFD.Truncate(before); terr != nil {
			slog.Error("fileindex: a refused log write left a partial group behind",
				"folder", fs.folder, "at", before, "wrote", wrote, "err", terr)
		}
	}
	release()
	if err != nil {
		_ = fs.logFD.Close()
		fs.logFD = nil
		return journalWriteError(fs.folder, err)
	}
	fs.logSize += int64(len(buf))

	if dur := time.Since(t0); dur > 100*time.Millisecond {
		slog.Debug("fileindex: slow mutlog write", "folder", fs.folder, "dur_ms", dur.Milliseconds())
	}
	return nil
}

// applyLog reads tx records from .index.log at fromOffset into fs.file. Caller
// must hold fs.mu. Returns the offset BOUNDARY-confirmed as fully applied,
// never an os.Stat size -- a stat could claim unparsed bytes and wedge
// reload's fast path, where under-reporting only costs an idempotent re-apply.
// Keywords are not updated from log records; cross-pod visibility needs
// OptimizeIndex.
func (fs *folderState) applyLog(fromOffset int64) (int64, error) {
	lg, err := openLogRead(fs.indexPath)
	if err != nil {
		return fromOffset, fmt.Errorf("fileindex/applylog: open: %w", err)
	}
	defer lg.close()
	return fs.applyLogFrom(lg, fromOffset)
}

// applyLogFrom folds in the log lg holds open from fromOffset. It takes the
// reader, not a path: the offset came from THIS descriptor's header.
func (fs *folderState) applyLogFrom(lg *logReader, fromOffset int64) (int64, error) {
	return fs.applyLogRange(lg, fromOffset, fromOffset == 0)
}

// applyLogRange is applyLogFrom; whole says the replay reads to the end of
// the log for a base just loaded, as an open does from where the log meets
// its base, so a torn trailing group is cut.
func (fs *folderState) applyLogRange(lg *logReader, fromOffset int64, whole bool) (int64, error) {
	if lg.f == nil || !lg.ok {
		return fromOffset, nil // absent, empty or unreadable log
	}
	if lh := lg.hdr; lh.IndexID != fs.file.Header.IndexID {
		// Log belongs to a different (deleted/recreated) mailbox at this
		// path; caller flushes a fresh base + empty log.
		return fromOffset, errLogIndexIDMismatch
	}
	// The tail is read once. Record-at-a-time reads cost two syscalls per
	// record, and a folder's journal reaches ~128 KB between folds (#1846).
	start := int64(mailindex.LogHeaderSize)
	if fromOffset > start {
		start = fromOffset
	}
	tail, err := readTail(lg.ra, start, lg.size)
	if err != nil {
		return fromOffset, err
	}

	layout, err := mailindex.ComputeRecordLayout(fs.file.Extensions)
	if err != nil {
		return fromOffset, fmt.Errorf("fileindex/applylog: record layout: %w", err)
	}
	if err := fs.reencodeRecords(); err != nil {
		return fromOffset, err
	}

	st := replayState{layout: layout}
	le := binary.LittleEndian

	// Absolute offsets; committedEnd follows the last complete BOUNDARY, so a
	// torn trailing group stays out of the confirmed return.
	filePos := fromOffset
	if fromOffset == 0 {
		filePos = int64(mailindex.LogHeaderSize)
	}
	// Bytes covered by a previous confirmed pass or the header are trusted
	// as a baseline even if this call confirms nothing new.
	committedEnd := filePos

	for {
		recStart := filePos
		at := recStart - start
		if at+8 > int64(len(tail)) {
			break
		}
		txHdr, err := mailindex.DecodeTxHeader(tail[at : at+8])
		if err != nil {
			break // torn write - stop here
		}
		filePos += 8
		payloadLen := int(txHdr.Size) - 8
		if payloadLen < 0 {
			break
		}
		if at+8+int64(payloadLen) > int64(len(tail)) {
			break
		}
		payload := tail[at+8 : at+8+int64(payloadLen)]
		filePos += int64(payloadLen)

		kind := txHdr.Type.Kind()

		if kind == mailindex.TxTypeBoundary {
			if len(payload) >= 4 {
				txEnd := recStart + int64(le.Uint32(payload))
				// Asked of the file now, not of the size taken at open: a
				// group still being closed waits for the next pass (#1833).
				whole, perr := readableThrough(lg.ra, int64(len(tail)), start, txEnd)
				if perr != nil {
					return committedEnd, perr
				}
				if !whole {
					break
				}
				// Whole on disk but past what this pass read: take the
				// rest, or committedEnd outruns the records (#1833).
				if txEnd-start > int64(len(tail)) {
					more, merr := readTail(lg.ra, start+int64(len(tail)), txEnd)
					if merr != nil {
						return committedEnd, merr
					}
					tail = append(tail, more...)
					if txEnd-start > int64(len(tail)) {
						break // it shrank under us; the next pass retries
					}
				}
				committedEnd = txEnd
			}
			continue
		}

		if replaySeam != nil {
			if err := replaySeam(); err != nil {
				return committedEnd, err
			}
		}
		if err := fs.applyRecord(kind, payload, &st, recStart); err != nil {
			return committedEnd, err
		}

	}

	if st.maxModseq > 0 {
		if ext := findExt(fs.file.Extensions, extNameModSeq); ext != nil {
			if hdr, hdrErr := decodeModseqHdr(ext.HdrData); hdrErr == nil && st.maxModseq > hdr.HighestModSeq {
				hdr.HighestModSeq = st.maxModseq
				ext.HdrData = encodeModseqHdr(hdr)
			}
		}
	}

	if err := fs.checkHeaderLocked(); err != nil {
		return committedEnd, err
	}
	// A replay that left a counter unknown, from a journal without the
	// absolute updates, loads what the deferred changes touch and counts.
	if fs.countersUnknown != 0 {
		if err := fs.loadWriterRecords(); err != nil {
			return committedEnd, err
		}
	}

	// Truncate any partial tail after the last complete BOUNDARY, only on a
	// whole replay (whole) -- incremental appends are always complete.
	//
	// Against the end of the tail THIS pass read, never a fresh os.Stat: a
	// writer's valid append in the gap would otherwise be truncated away.
	if whole && committedEnd > 0 && start+int64(len(tail)) > committedEnd {
		fs.dropStump(committedEnd, start+int64(len(tail)))
	}
	// committedEnd, not filePos: an incremental read neither truncates a partial
	// trailing group nor confirms it; the next reload retries from here.
	return committedEnd, nil
}

// replayState is what one replay carries from record to record.
type replayState struct {
	layout    mailindex.RecordLayout
	maxModseq uint64
	// lastIntro names the extension an EXT_HDR_UPDATE patches, as the wire
	// format defines it: the record itself carries no name.
	lastIntro string
	// checked says the writer already found the appended uids absent.
	checked bool
	// pending says the records are deferred ones applied again: their
	// counter changes are already in the journal's absolute updates.
	pending bool
	// introReset and introSize are what the last EXT_INTRO said of the
	// extension an EXT_REC_UPDATE writes: its generation and its data width.
	introReset uint32
	introSize  int
}

// applyRecord applies one journal record to the folder state: the one place
// records change in memory, for the writer and for a view alike, as the
// reference's one sync handler (INDEX-MEMORY.md §4).
func (fs *folderState) applyRecord(kind mailindex.TxType, payload []byte, st *replayState, recStart int64) error {
	le := binary.LittleEndian
	if deferred, err := fs.deferRecord(kind, payload, st); deferred || err != nil {
		return err
	}
	switch {
	case kind == mailindex.TxTypeModseqUpdate:
		for i := 0; i+12 <= len(payload); i += 12 {
			uid := le.Uint32(payload[i:])
			modseq := uint64(le.Uint32(payload[i+4:])) | uint64(le.Uint32(payload[i+8:]))<<32
			if modseq > st.maxModseq {
				st.maxModseq = modseq
			}
			if seq, ok := fs.recSeqOfUID(uid); ok {
				fs.recSetExt(seq, extNameModSeq, encodeModseqRec(modseq))
			}
		}

	case kind == mailindex.TxTypeFlagUpdate:
		for i := 0; i+12 <= len(payload); i += 12 {
			uid1 := le.Uint32(payload[i:])
			uid2 := le.Uint32(payload[i+4:])
			addFlags := mailindex.MailFlag(payload[i+8])
			removeFlags := mailindex.MailFlag(payload[i+9])
			fs.recEachInRange(uid1, uid2, func(seq int) {
				old := fs.recFlags(seq)
				now := (old | addFlags) &^ removeFlags
				fs.recSetFlags(seq, now)
				// The counts move with the flags, as the reference's
				// replay does (#1831).
				fs.file.Header.SeenMessagesCount = moveCount(fs.file.Header.SeenMessagesCount, old, now, mailindex.FlagSeen)
				fs.file.Header.DeletedMessagesCount = moveCount(fs.file.Header.DeletedMessagesCount, old, now, mailindex.FlagDeleted)
			})
		}

	case kind == mailindex.TxTypeExpungeGUID|mailindex.TxType(mailindex.TxExpungeProt):
		// Accept 28-byte legacy format (uid+guid+modseq) and 20-byte canonical.
		stride := 20
		if len(payload) > 0 && len(payload)%28 == 0 && len(payload)%20 != 0 {
			stride = 28
		}
		for i := 0; i+stride <= len(payload); i += stride {
			uid := le.Uint32(payload[i:])
			// The 28-byte form carries the expunge modseq at offset 20; a
			// reader must advance HighestModSeq from it, or a sibling reuses
			// it for the next delivery and breaks monotonicity.
			if stride == 28 {
				if ms := le.Uint64(payload[i+20:]); ms > st.maxModseq {
					st.maxModseq = ms
				}
			}
			if seq, ok := fs.recSeqOfUID(uid); ok {
				flags := fs.recFlags(seq)
				h := &fs.file.Header
				// applyPending keeps the journal's counters: a deferred
				// expunge moves none.
				if !st.pending {
					if flags&mailindex.FlagSeen != 0 {
						fs.takeOne(&h.SeenMessagesCount, "seen", counterSeen)
					}
					if flags&mailindex.FlagDeleted != 0 {
						fs.takeOne(&h.DeletedMessagesCount, "deleted", counterDeleted)
					}
					fs.takeOne(&h.MessagesCount, "messages", counterMessages)
				}
				fs.vsizeForget(seq, uid)
				fs.recExpunge(seq)
			}
		}

	case kind == mailindex.TxTypeHeaderUpdate:
		for i := 0; i+4 <= len(payload); {
			offset := le.Uint16(payload[i:])
			size := le.Uint16(payload[i+2:])
			i += 4
			if i+int(size) > len(payload) {
				break
			}
			data := payload[i : i+int(size)]
			i += int(size)
			pad := (4 - ((4 + int(size)) % 4)) % 4
			i += pad
			if size == 4 {
				v := le.Uint32(data)
				switch offset {
				case 20:
					fs.file.Header.Flags = mailindex.HeaderFlag(v)
				case 28:
					fs.file.Header.NextUID = v
				case 32:
					fs.file.Header.MessagesCount = v
					fs.countersUnknown &^= counterMessages
				case 40:
					fs.file.Header.SeenMessagesCount = v
					fs.countersUnknown &^= counterSeen
				case 44:
					fs.file.Header.DeletedMessagesCount = v
					fs.countersUnknown &^= counterDeleted
				case 48:
					fs.file.Header.FirstRecentUID = v
				}
			}
		}

	case kind == mailindex.TxTypeExtIntro:
		intro, ok := mailindex.DecodeTxExtIntroPayload(payload)
		if ok && intro.ExtID != mailindex.TxExtIntroNewExt && intro.Name == "" {
			// Names a known extension, by its place, for the updates that
			// follow (INDEX-MEMORY.md §4).
			if int(intro.ExtID) >= len(fs.file.Extensions) {
				return fmt.Errorf("fileindex/applylog: extension intro names extension %d of %d at offset %d",
					intro.ExtID, len(fs.file.Extensions), recStart)
			}
			st.lastIntro = fs.file.Extensions[intro.ExtID].Name
			st.introReset, st.introSize = intro.ResetID, int(intro.RecordSize)
			return nil
		}
		if !ok || intro.Name == "" {
			// Every append after this one would be read at the old width.
			return fmt.Errorf("fileindex/applylog: torn extension intro at offset %d (%d payload bytes)",
				recStart, len(payload))
		}
		// The header's bytes arrive in the EXT_HDR_UPDATE that follows. A
		// new record width re-encodes the chunks, once (INDEX-MEMORY.md §4).
		if aerr := fs.file.AddRecordExtension(intro.Name, make([]byte, intro.HdrSize),
			intro.RecordSize, intro.RecordAlign, intro.ResetID); aerr != nil {
			return fmt.Errorf("fileindex/applylog: declare %q: %w", intro.Name, aerr)
		}
		if rerr := fs.reencodeRecords(); rerr != nil {
			return rerr
		}
		newLayout, lerr := mailindex.ComputeRecordLayout(fs.file.Extensions)
		if lerr != nil {
			return fmt.Errorf("fileindex/applylog: record st.layout: %w", lerr)
		}
		st.layout = newLayout
		st.lastIntro = intro.Name
		st.introReset, st.introSize = intro.ResetID, int(intro.RecordSize)

	case kind == mailindex.TxTypeExtHdrUpdate:
		upd, ok := mailindex.DecodeTxExtHdrUpdatePayload(payload)
		if !ok {
			return fmt.Errorf("fileindex/applylog: torn extension header update at offset %d", recStart)
		}
		if st.lastIntro == "" {
			return nil
		}
		ext := findExt(fs.file.Extensions, st.lastIntro)
		if ext == nil || int(upd.Offset)+len(upd.Data) > len(ext.HdrData) {
			return nil
		}
		copy(ext.HdrData[upd.Offset:], upd.Data)

	case kind == mailindex.TxTypeExtReset:
		rst, ok := mailindex.DecodeTxExtResetPayload(payload)
		ext := findExt(fs.file.Extensions, st.lastIntro)
		if !ok || ext == nil {
			return fmt.Errorf("fileindex/applylog: extension reset without its intro at offset %d: %w", recStart, mailindex.ErrCorrupted)
		}
		ext.ResetID = rst.NewResetID
		st.introReset = rst.NewResetID
		if !rst.Preserve {
			// The extension's header and every record's data of it are
			// zeroed: a cache offset into the file that is gone.
			clear(ext.HdrData)
		}
		if !rst.Preserve && ext.RecordSize != 0 {
			zero := make([]byte, ext.RecordSize)
			for seq := range fs.recordCount() {
				if have, _ := fs.recExt(seq, ext.Name); !bytes.Equal(have, zero) {
					fs.recSetExt(seq, ext.Name, zero)
				}
			}
		}

	case kind == mailindex.TxTypeExtRecUpdate:
		ext := findExt(fs.file.Extensions, st.lastIntro)
		if ext == nil || ext.RecordSize == 0 {
			return fmt.Errorf("fileindex/applylog: record update for no extension at offset %d", recStart)
		}
		if st.introReset != ext.ResetID {
			// Written before the extension was reset: a cache offset into a
			// file that is gone. Ignored, as the reference does.
			return nil
		}
		stride := (4 + st.introSize + 3) &^ 3
		for i := 0; i+stride <= len(payload); i += stride {
			uid := le.Uint32(payload[i:])
			if uid == 0 {
				return fmt.Errorf("fileindex/applylog: record update for uid 0 at offset %d: %w", recStart, mailindex.ErrCorrupted)
			}
			seq, found := fs.recSeqOfUID(uid)
			if !found {
				continue // expunged between the journal and this replay
			}
			data := make([]byte, ext.RecordSize)
			copy(data, payload[i+4:i+4+min(st.introSize, int(ext.RecordSize))])
			fs.recSetExt(seq, ext.Name, data)
		}

	case kind == mailindex.TxTypeAppend:
		stride := int(st.layout.RecordSize)
		if stride == 0 {
			return nil
		}
		// The writer's own appends were found absent before they were built;
		// any other is searched for in the chunks' uid order. The header's
		// next uid is no proof: a stale header is what a replay may be healing.
		for i := 0; i+stride <= len(payload); i += stride {
			raw := payload[i : i+stride]
			uid, flags := le.Uint32(raw), mailindex.MailFlag(raw[4])
			if uid == 0 {
				break
			}
			if !st.checked {
				if _, dup := fs.recSeqOfUID(uid); dup {
					continue // already present from base file or earlier log replay
				}
			}
			fs.recAppend(uid, raw)
			// The append moves next_uid itself, as the reference's replay
			// does, not only a header update (#1831).
			if uid >= fs.file.Header.NextUID {
				fs.file.Header.NextUID = uid + 1
			}
			fs.file.Header.MessagesCount++
			if flags&mailindex.FlagSeen != 0 {
				fs.file.Header.SeenMessagesCount++
			}
			if flags&mailindex.FlagDeleted != 0 {
				fs.file.Header.DeletedMessagesCount++
			}
		}

	case kind == mailindex.TxTypeKeywordUpdate:
		rec, ok := mailindex.DecodeTxKeywordUpdatePayload(payload)
		if !ok {
			// The framing passed, so this is a whole record too short to
			// hold its own name -- skipping it is #1314 one floor down.
			return fmt.Errorf("fileindex/applylog: malformed keyword record (type %#x) at offset %d", uint32(kind), recStart)
		}
		// The name arrived with the record, so the registry grows from the
		// log itself -- no separate case for an unseen keyword.
		bits, reg, kwErr := keywordsBitmaskFor(fs.keywords, []string{rec.Name})
		if kwErr != nil {
			// The 32-bit ceiling. Swallowing it here would drop the word
			// in silence, which is the defect this whole change is about.
			return fmt.Errorf("fileindex/applylog: keyword %q: %w", rec.Name, kwErr)
		}
		fs.keywords = reg
		if regErr := fs.persistKeywordRegistry(); regErr != nil {
			return fmt.Errorf("fileindex/applylog: keyword registry: %w", regErr)
		}
		for _, r := range rec.UIDRanges {
			fs.recEachInRange(r.UID1, r.UID2, func(seq int) {
				data, _ := fs.recExt(seq, extNameKeywords)
				cur := decodeKeywordsRec(data)
				if rec.ModifyType == mailindex.TxKeywordModifyRemove {
					cur &^= bits
				} else {
					cur |= bits
				}
				fs.recSetExt(seq, extNameKeywords, encodeKeywordsRec(cur))
			})
		}

	case kind == mailindex.TxTypeKeywordReset:
		for _, r := range mailindex.DecodeTxKeywordResetPayload(payload) {
			fs.recEachInRange(r.UID1, r.UID2, func(seq int) {
				fs.recSetExt(seq, extNameKeywords, encodeKeywordsRec(0))
			})
		}

	case kind == mailindex.TxTypeExpunge || kind == mailindex.TxTypeExpungeGUID:
		// A known type judged corrupt, not an unknown one: the format's own
		// rule ignores an expunge without its defence bit.

	default:
		// Proceeding past a record we cannot read reports a fully replayed
		// tail and a state missing whatever it said -- silence in the shape
		// of an answer (#1314). Refuse instead: an open that fails names
		// the version skew, a mailbox quietly missing a keyword does not.
		return fmt.Errorf("fileindex/applylog: unknown transaction type %#x at offset %d", uint32(kind), recStart)
	}
	return nil
}

// dropStump cuts past the last complete group only under the journal hold: the
// reference declares a short tail only when it holds the log (#1831).
func (fs *folderState) dropStump(committedEnd, readEnd int64) {
	logPath := fs.indexPath + ".log"
	if fs.journalHeld {
		fs.truncateLog(logPath, committedEnd, readEnd)
		return
	}
	release, err := fs.holdJournalFor("log-stump", locktimes.Get().IndexStumpWait)
	stumpGrew()
	if err != nil {
		// A held journal is a writer at work, and the stump may be its append
		// landing. Leaving it costs a reader one more pass.
		slog.Debug("fileindex: the partial log tail stays; the journal is held",
			"folder", fs.folder, "err", err)
		return
	}
	fs.truncateLog(logPath, committedEnd, readEnd)
	release()
}

// truncateLog cuts back to committedEnd, but only while the file still ends
// where this pass read it: anything appended since may be a complete group.
func (fs *folderState) truncateLog(logPath string, committedEnd, readEnd int64) {
	st, err := os.Stat(logPath)
	if err != nil {
		return
	}
	if st.Size() != readEnd {
		slog.Debug("fileindex: the partial log tail grew under the hold; leaving it",
			"folder", fs.folder, "read_size", readEnd, "size_now", st.Size())
		return
	}
	slog.Debug("fileindex: truncating partial log tail",
		"folder", fs.folder, "read_size", readEnd, "truncate_to", committedEnd)
	_ = os.Truncate(logPath, committedEnd)
}

// flushAppend persists a newly appended record and updates the names sidecar;
// raw is the record as journalled. Caller holds fs.mu.
func (fs *folderState) flushAppend(raw []byte) error {
	records, err := fs.appendLogRecords(raw)
	if err != nil {
		return err
	}
	return fs.appendMutLog(records...)
}

// appendLogRecords is what one append writes, so a transaction can hold a
// command's worth and write them together (#1827).
// appendRecords is the journal of appending rec: the header it carries is the
// one the append leaves, so the replay that applies it and the header updates
// agree.
func (fs *folderState) appendRecords(raw []byte) ([][]byte, error) {
	uid, flags := binary.LittleEndian.Uint32(raw), mailindex.MailFlag(raw[4])
	h := fs.file.Header
	h.MessagesCount++
	if flags&mailindex.FlagSeen != 0 {
		h.SeenMessagesCount++
	}
	if flags&mailindex.FlagDeleted != 0 {
		h.DeletedMessagesCount++
	}
	if uid >= h.NextUID {
		h.NextUID = uid + 1
	}
	return fs.appendLogRecordsWith(raw, h)
}

func (fs *folderState) appendLogRecords(raw []byte) ([][]byte, error) {
	return fs.appendLogRecordsWith(raw, fs.file.Header)
}

func (fs *folderState) appendLogRecordsWith(raw []byte, h mailindex.Header) ([][]byte, error) {
	layout, err := mailindex.ComputeRecordLayout(fs.file.Extensions)
	if err != nil {
		return nil, fmt.Errorf("fileindex/append: layout: %w", err)
	}
	if len(raw) != int(layout.RecordSize) {
		return nil, fmt.Errorf("fileindex/append: a %d-byte record in a %d-byte layout", len(raw), layout.RecordSize)
	}
	uid := binary.LittleEndian.Uint32(raw)
	// Emit a TxModseqUpdate alongside the append, or a cross-process reader's
	// applyLog never advances HighestModSeq from it -- only TxModseqUpdate
	// feeds the header, not the append's own record-level modseq -- leaving it
	// stale for other sessions and breaking CONDSTORE HIGHESTMODSEQ.
	var modseq uint64
	if id, ok := layout.ExtID(extNameModSeq); ok {
		e := layout.Extensions[id]
		modseq = decodeModseqRec(raw[e.RecordOffset : e.RecordOffset+e.RecordSize])
	}
	recs := [][]byte{
		encLogRec(mailindex.TxTypeAppend, 0, append([]byte(nil), raw...)),
		encLogRec(mailindex.TxTypeModseqUpdate, 0, mailindex.EncodeTxModseqUpdatePayload([]mailindex.TxModseqUpdate{{
			UID: uid, ModSeqLow32: uint32(modseq), ModSeqHigh32: uint32(modseq >> 32),
		}})),
		encU32Update(28, h.NextUID),
		encU32Update(32, h.MessagesCount),
		encU32Update(40, h.SeenMessagesCount),
		encU32Update(44, h.DeletedMessagesCount),
	}
	return recs, nil
}

// ---- log file expunge tracking (legacy, pre-Phase-2.5) --------------------

// truncateLogLineage replaces the log with an empty one carrying lineage, so
// the fresh log announces which base it belongs to -- called by OptimizeIndex
// after a successful base rewrite, once the records are absorbed into the
// snapshot. A zero lineage is what a pre-extension base gives, and it reads as
// "proves nothing".
// truncateSeam is a test seam run before a fold replaces the log. Nil elsewhere.
var truncateSeam func()

func truncateLogLineage(indexPath string, indexID, lineage uint32, initial uint64) error {
	if truncateSeam != nil {
		truncateSeam()
	}
	logPath := indexPath + ".log"
	tmp := logPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("fileindex/log truncate: open: %w", err)
	}
	hdr := mailindex.NewLogHeader(indexID, lineage, uint32(nowUnix()))
	hdr.InitialModSeq = initial
	if err := hdr.Encode(f); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("fileindex/log truncate: header: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("fileindex/log truncate: close: %w", err)
	}
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, logPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("fileindex/log truncate: rename: %w", err)
	}
	return nil
}

// SetCacheOffsets stamps cache offsets for the given UIDs (#1030), a FETCH's
// worth per flush. An offset may be overwritten, but only with a non-zero one.
func (u *userIndex) SetCacheOffsets(folderID uint64, stamps map[uint32]mailbox.CacheStamp) error {
	if len(stamps) == 0 {
		return nil
	}
	return u.withFolderSite(folderID, lockSiteCacheOffsets, func(fs *folderState) error {
		if err := fs.declareRecordExtLocked(extNameCache, nil,
			cacheRecSize, 4, fs.file.Header.UIDValidity); err != nil {
			return err
		}
		// The checksum rides beside the offset, in its own extension: an index
		// written before it simply carries none, and is read at the bounds the
		// reference reads it at (#1714).
		if err := fs.declareRecordExtLocked(extNameCacheCRC, nil,
			cacheCRCRecSize, 4, fs.file.Header.UIDValidity); err != nil {
			return err
		}
		// Journalled, not a base rewrite: every FETCH that caches new fields
		// came here (#2628).
		var offs, crcs []mailindex.TxExtRecUpdate
		for uid, stamp := range stamps {
			if stamp.Offset == 0 {
				continue
			}
			offs = append(offs, mailindex.TxExtRecUpdate{UID: uid, Data: encodeCacheRec(stamp.Offset)})
			crcs = append(crcs, mailindex.TxExtRecUpdate{UID: uid, Data: encodeCacheRec(stamp.CRC)})
		}
		recs, err := fs.extRecRecords(extNameCache, offs)
		if err != nil {
			return err
		}
		more, err := fs.extRecRecords(extNameCacheCRC, crcs)
		if err != nil {
			return err
		}
		return fs.journalRecords(append(recs, more...))
	})
}

// CachePairIdentity returns the index identity and the reset_id a valid cache
// must carry; ok is false when the index predates the extension.
func (u *userIndex) CachePairIdentity(folderID uint64) (indexID, resetID uint32, ok bool, err error) {
	err = u.withFolderHeaderUnlocked(folderID, func(fs *folderState) error {
		indexID = fs.file.Header.IndexID
		if ext := findExt(fs.file.Extensions, extNameCache); ext != nil {
			resetID = ext.ResetID
			ok = true
		}
		return nil
	})
	return indexID, resetID, ok, err
}

// CachePath is where the folder's yarilo.index.cache lives: beside
// yarilo.index in the folder's index directory.
func (u *userIndex) CachePath(folderID uint64) (string, error) {
	var path string
	err := u.withFolderHeaderUnlocked(folderID, func(fs *folderState) error {
		path = filepath.Join(fs.indexDir, mailindex.CacheFileName)
		return nil
	})
	return path, err
}

// PurgeCache rewrites the folder's cache as a new generation holding only what
// live messages point at (#1030), returning records carried and bytes
// reclaimed. Write, rename, then move reset_id, in that order: a crash between
// them leaves a file_seq mismatch readers already treat as "no cache, rebuild",
// so no directory fsync is needed -- a generation back from the dead
// invalidates itself.
func (u *userIndex) PurgeCache(folderID uint64) (carried int, reclaimed int64, err error) {
	err = u.withFolderSite(folderID, lockSiteCachePurge, func(fs *folderState) error {
		ext := findExt(fs.file.Extensions, extNameCache)
		if ext == nil {
			return nil // nothing was ever cached
		}
		path := filepath.Join(fs.indexDir, mailindex.CacheFileName)
		before, serr := os.Stat(path)
		if serr != nil {
			return nil // no cache file
		}
		old, oerr := mailindex.OpenCache(path, fs.file.Header.IndexID, ext.ResetID)
		if oerr != nil {
			// Already invalid: enter a new generation first, then drop the file.
			// Stopped between the two, the index names a generation no file
			// has, and the next cache starts empty; the other order would let
			// a new file of the old generation take the old offsets.
			if _, berr := abandonCacheGeneration(fs); berr != nil {
				return berr
			}
			if purgeAfterRenameSeam != nil {
				if err := purgeAfterRenameSeam(); err != nil {
					return err
				}
			}
			if rerr := os.Remove(path); rerr != nil && !os.IsNotExist(rerr) {
				return fmt.Errorf("fileindex: purge cache remove: %w", rerr)
			}
			reclaimed = before.Size()
			return nil
		}

		live := make(map[uint32]uint32, fs.recordCount())
		for seq := range fs.recordCount() {
			data, _ := fs.recExt(seq, extNameCache)
			if off := decodeCacheRec(data); off != 0 {
				live[fs.recUID(seq)] = off
			}
		}
		newSeq := newCacheGeneration(ext.ResetID)
		tmp := path + ".purge"
		_ = os.Remove(tmp)
		moved, perr := old.PurgeInto(tmp, newSeq, live)
		old.Close()
		if perr != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("fileindex: purge cache: %w", perr)
		}
		after, aerr := os.Stat(tmp)
		if aerr != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("fileindex: purge cache stat: %w", aerr)
		}
		// The lock must still be ours before the write shows (#2835).
		if err := locks.Check(); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		if rerr := os.Rename(tmp, path); rerr != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("fileindex: purge cache rename: %w", rerr)
		}
		if purgeAfterRenameSeam != nil {
			if err := purgeAfterRenameSeam(); err != nil {
				return err
			}
		}
		// The file is in place; the index takes its generation through the
		// journal, as the reference's purge transaction (INDEX-MEMORY.md §4).
		var carry []mailindex.TxExtRecUpdate
		for uid, off := range moved {
			carry = append(carry, mailindex.TxExtRecUpdate{UID: uid, Data: encodeCacheRec(off)})
		}
		recs, err := fs.cacheResetRecords(newSeq, carry)
		if err != nil {
			return err
		}
		if err := fs.journalRecords(recs); err != nil {
			return err
		}
		carried = len(moved)
		reclaimed = before.Size() - after.Size()
		// The reset touched every record: folded under the same hold.
		return fs.foldLocked()
	})
	return carried, reclaimed, err
}

// newCacheGeneration returns a file_seq no live stamp can belong to, from the
// clock: a counter repeats after adoptLegacy resets reset_id. Never goes back.
func newCacheGeneration(prev uint32) uint32 {
	now := uint32(nowUnix())
	if now <= prev {
		return prev + 1
	}
	return now
}

// abandonCacheGeneration enters a new generation and drops every stamp into the
// old one. A generation may only be left by entering the next: an offset kept
// across a file recreated under the SAME file_seq still reads as valid, and the
// first append to reuse it answers one FETCH with another message's record.
func abandonCacheGeneration(fs *folderState) (uint32, error) {
	ext := findExt(fs.file.Extensions, extNameCache)
	if ext == nil {
		return 0, nil
	}
	newSeq := newCacheGeneration(ext.ResetID)
	recs, err := fs.cacheResetRecords(newSeq, nil)
	if err != nil {
		return 0, err
	}
	if err := fs.journalRecords(recs); err != nil {
		return 0, err
	}
	// The reset touched every record: folded now, or every open until the
	// next fold reads every chunk to replay it.
	return newSeq, fs.foldLocked()
}

// BumpCacheGeneration abandons the current cache generation and returns the
// new file_seq, for callers that had to discard the file (#1184).
func (u *userIndex) BumpCacheGeneration(folderID uint64) (uint32, error) {
	var seq uint32
	err := u.withFolderSite(folderID, lockSiteCacheGeneration, func(fs *folderState) error {
		var berr error
		seq, berr = abandonCacheGeneration(fs)
		return berr
	})
	return seq, err
}

// EnsureCacheExtension adds the cache extension to an index written before it
// existed, returning the pair identity. Without it an older folder could never
// gain one: the only other add sits behind a write that needs the extension to
// be reachable already (#1184).
func (u *userIndex) EnsureCacheExtension(folderID uint64) (indexID, resetID uint32, err error) {
	err = u.withFolderSite(folderID, lockSiteCacheExtension, func(fs *folderState) error {
		if findExt(fs.file.Extensions, extNameCache) == nil {
			// From the clock, not UIDValidity: a file left at this path by an
			// earlier life must not match the generation we are creating.
			if aerr := fs.declareRecordExtLocked(extNameCache, nil,
				cacheRecSize, 4, newCacheGeneration(0)); aerr != nil {
				return aerr
			}
			if ferr := fs.flush(); ferr != nil {
				return ferr
			}
		}
		indexID = fs.file.Header.IndexID
		if ext := findExt(fs.file.Extensions, extNameCache); ext != nil {
			resetID = ext.ResetID
		}
		return nil
	})
	return indexID, resetID, err
}

// subtractStrings returns a without any member of b.
func subtractStrings(a, b []string) []string {
	drop := make(map[string]bool, len(b))
	for _, s := range b {
		drop[s] = true
	}
	out := make([]string, 0, len(a))
	for _, s := range a {
		if !drop[s] {
			out = append(out, s)
		}
	}
	return out
}

// unionStrings returns a then whatever b adds, for a write that must keep what
// the record already carries.
func unionStrings(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range append(append([]string(nil), a...), b...) {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// stampExpungeFloorLocked records how far back this folder's expunge history
// reaches, and must be called before any path that drops the log.
//
// Expunge records live only in the log; folding it into the base takes them
// with it, and Vanished(since) then returns nothing for a window it can no
// longer see -- indistinguishable from "nothing was expunged", which would
// tell a client it is up to date while listing messages that are gone. So the
// fold writes down the modseq it folded at, and a `since` before the floor is
// told the history is unavailable rather than handed a confident empty answer.
//
// Deliberately conservative: a `since` between the last expunge and the fold
// point is refused too, though nothing was removed there -- safe, costing one
// extra resync, never a phantom message. Do not sharpen it into a precise
// last-expunge marker without solving what that marker means for a log that no
// longer exists.
func (fs *folderState) stampExpungeFloorLocked() error {
	modseq, err := fs.highestModSeq()
	if err != nil {
		return err
	}
	ext := findExt(fs.file.Extensions, extNameExpungeFloor)
	if ext == nil {
		fs.file.Extensions = append(fs.file.Extensions, mailindex.Extension{
			Name:        extNameExpungeFloor,
			HdrSize:     expungeFloorSize,
			HdrData:     encodeExpungeFloor(modseq),
			RecordSize:  0,
			RecordAlign: 8,
			ResetID:     fs.file.Header.UIDValidity,
		})
		return fs.syncHeaderSizeLocked()
	}
	if decodeExpungeFloor(ext.HdrData) >= modseq {
		// Never lower it: a floor that moves backwards would promise history
		// the log no longer has.
		return nil
	}
	ext.HdrData = encodeExpungeFloor(modseq)
	ext.HdrSize = expungeFloorSize
	return fs.syncHeaderSizeLocked()
}

// expungeFloorLocked reads the folder's floor. Zero means nothing has ever been
// folded away, so the log is the whole history.
func (fs *folderState) expungeFloorLocked() uint64 {
	floor := fs.stampedFloorLocked()
	if floor == 0 {
		return 0
	}
	// The kept log holds the history from its start to the last fold.
	if kept := fs.keptFloorLocked(fs.log2MaxAge); kept != 0 && kept < floor {
		return kept
	}
	return floor
}

// stampedFloorLocked is the floor the last fold stamped, before the kept log.
func (fs *folderState) stampedFloorLocked() uint64 {
	ext := findExt(fs.file.Extensions, extNameExpungeFloor)
	if ext == nil {
		return 0
	}
	return decodeExpungeFloor(ext.HdrData)
}

// freezeReload holds every folder view where it is. Test seam: two racing
// writers cannot make a stale snapshot, the file's mtime gives it away (#1739).
var freezeReload bool

// SetTestFreezeReload freezes the view and returns a function thawing it.
func SetTestFreezeReload() func() {
	freezeReload = true
	return func() { freezeReload = false }
}

// debugSizelessAppend says which record arrived with no virtual size and from
// where: every save path has one by the time it appends (#1749).
func (fs *folderState) debugSizelessAppend(m *mailbox.MessageMeta) {
	if m.VSize != 0 || !slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	slog.Debug("fileindex: appended a record with no virtual size",
		"trace_id", fs.traceID, "user", fs.user, "folder", fs.folder,
		"uid", m.UID, "size", m.Size, "map_uid", m.MapUID, "site", callingSite())
}

// callingSite is the first frame outside this package: the index's own wrappers
// name themselves for every caller, which answers nothing (#1749).
func callingSite() string {
	pcs := make([]uintptr, 24)
	n := runtime.Callers(3, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if f.Function != "" && !strings.HasPrefix(f.Function, indexPkgPath) {
			return f.Function
		}
		if !more {
			return "unknown"
		}
	}
}

// indexPkgPath is this package, matched as a prefix of a frame's function name.
const indexPkgPath = "github.com/yarilomail/yarilo/v2/internal/storage/index/file."

// readableThrough reports whether the file holds every byte up to end, leaving
// the descriptor where it found it (#1833).
func readableThrough(ra io.ReaderAt, have, start, end int64) (bool, error) {
	if end-start <= have {
		return true, nil
	}
	// Past what this pass read: the group is still being closed, so ask the
	// file rather than the buffer (#1833).
	var one [1]byte
	_, err := ra.ReadAt(one[:], end-1)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		return false, fmt.Errorf("fileindex/applylog: probe group end: %w", err)
	}
	return true, nil
}

// readTail reads [from, size) in one go. A size the caller took earlier is a
// floor, not a limit: a concurrent append past it is read by the next pass.
func readTail(ra io.ReaderAt, from, size int64) ([]byte, error) {
	if size <= from {
		return nil, nil
	}
	buf := make([]byte, size-from)
	n, err := ra.ReadAt(buf, from)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("fileindex/applylog: read tail: %w", err)
	}
	return buf[:n], nil
}

// foldLocked folds the journal into a new base and empties it. Caller holds
// the folder.
func (fs *folderState) foldLocked() error {
	if err := fs.stampExpungeFloorLocked(); err != nil {
		return err
	}
	if err := fs.flush(); err != nil {
		return err
	}
	fs.closeFDs()
	if err := rotateLog(fs.indexPath, fs.file.Header.IndexID, fs.lineage.Lineage, fs.logStartModSeq(), fs.log2MaxAge > 0); err != nil {
		return err
	}
	// Log is now an empty header; next reload fast-paths the base and
	// applies zero log records.
	fs.logSize = 0
	return nil
}

// cacheResetRecords journals a new cache generation: the intro naming the
// cache in its current one, the reset, and the offsets carried into the new
// file under an intro of the new generation.
func (fs *folderState) cacheResetRecords(newSeq uint32, moved []mailindex.TxExtRecUpdate) ([][]byte, error) {
	intro, err := fs.extIntroRecord(extNameCache)
	if err != nil {
		return nil, err
	}
	recs := [][]byte{intro, encLogRec(mailindex.TxTypeExtReset, 0, mailindex.EncodeTxExtResetPayload(mailindex.TxExtReset{NewResetID: newSeq}))}
	if len(moved) == 0 {
		return recs, nil
	}
	ext := findExt(fs.file.Extensions, extNameCache)
	sort.Slice(moved, func(i, j int) bool { return moved[i].UID < moved[j].UID })
	return append(recs,
		encLogRec(mailindex.TxTypeExtIntro, 0, mailindex.EncodeTxExtIntroPayload(mailindex.TxExtIntro{
			ExtID: uint32(extIndex(fs.file.Extensions, extNameCache)), ResetID: newSeq, HdrSize: ext.HdrSize,
			RecordSize: ext.RecordSize, RecordAlign: ext.RecordAlign,
		})),
		encLogRec(mailindex.TxTypeExtRecUpdate, 0, mailindex.EncodeTxExtRecUpdatePayload(int(ext.RecordSize), moved)),
	), nil
}

func extIndex(exts []mailindex.Extension, name string) int {
	for i := range exts {
		if exts[i].Name == name {
			return i
		}
	}
	return -1
}

// purgeAfterRenameSeam is a test seam: a purge that stops between the cache
// file and the index taking its generation, either order. Nil elsewhere.
var purgeAfterRenameSeam func() error

// headerOnlySite is a lock site whose work reads and writes the header and
// the journal, and no record: a delivery, a uid allocation, a recent claim.
func headerOnlySite(site string) bool {
	switch site {
	case lockSiteAppend, lockSiteAllocateUid, lockSiteClaimRecent, lockSiteRefresh, lockSiteGUIDAppend, lockSiteDeleteFolder:
		return true
	}
	return false
}
