package mdbox

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox/mdboxmap"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// SplitRecord gives folder's reference to m a record of its own (MAILCRYPT
// §14.9): body, the stored bytes for folder's key, is placed as a new record
// with m's GUID, date and V, its trailer naming folder. repoint moves the
// folder's index entry to the new map_uid; only once it has does the old
// record lose that reference, so a run stopped at any point leaves the
// folder reading one record or the other. A repoint that fails takes the new
// record's reference back, for purge. The caller holds folder's lock.
func (u *userMailbox) SplitRecord(folder string, m *mailbox.MessageMeta, body []byte, repoint func(mapUID uint32) error) error {
	if _, ok, err := u.PendingSplit(); err != nil {
		return err
	} else if ok {
		return errors.New("mdbox/split: an interrupted split is pending; resume it first")
	}
	mp, err := u.openMap()
	if err != nil {
		return err
	}
	entry, ok, err := mp.LookupReloaded(m.MapUID)
	if err != nil {
		return fmt.Errorf("mdbox/split: map_uid %d: %w", m.MapUID, err)
	}
	if !ok || entry.RefCount == 0 {
		return fmt.Errorf("mdbox/split: map_uid %d: %w", m.MapUID, mailbox.ErrExpunged)
	}
	tr, err := u.trailerOf(entry)
	if err != nil {
		return fmt.Errorf("mdbox/split: map_uid %d: %w", m.MapUID, err)
	}
	j := splitJournal{Folder: folder, UID: m.UID, Old: m.MapUID, GUID: hex.EncodeToString(entry.GUID[:]), Stage: splitPlacing}
	recLen := uint32(dboxRecordLen(body, entry.GUID, folder, messageHeaderSizeLegacy))
	var newUID uint32
	if err := mp.Place(func(p *mdboxmap.Placement) error {
		// Under the map's hold: every record above Below is placed after
		// the journal, the new one among them (§14.9).
		j.Below = p.NextMapUID()
		if err := u.writeSplitJournal(j); err != nil {
			return err
		}
		var perr error
		newUID, perr = u.placeSized(p, folder, body, entry.GUID, tr.internalDate, recLen, recSizes{v: tr.vsize})
		return perr
	}); err != nil {
		_ = u.removeSplitJournal()
		return fmt.Errorf("mdbox/split: place: %w", err)
	}
	if TestSplitCrash != nil && TestSplitCrash(splitPlacing) {
		return errSplitCrashed
	}
	if err := repoint(newUID); err != nil {
		if uerr := mp.UpdateRefcounts([]uint32{newUID}, -1); uerr != nil {
			return errors.Join(err, fmt.Errorf("mdbox/split: release map_uid %d: %w", newUID, uerr))
		}
		return errors.Join(err, u.removeSplitJournal())
	}
	// From here a resume cannot tell whether the old record lost its
	// reference, so it leaves the count alone (§14.9).
	j.Stage = splitRepointed
	if err := u.writeSplitJournal(j); err != nil {
		return err
	}
	if TestSplitCrash != nil && TestSplitCrash(splitRepointed) {
		return errSplitCrashed
	}
	if err := mp.UpdateRefcounts([]uint32{m.MapUID}, -1); err != nil {
		return fmt.Errorf("mdbox/split: unreference map_uid %d: %w", m.MapUID, err)
	}
	return u.removeSplitJournal()
}

// PendingSplit names the folder of a split a stopped run left, for the caller
// to take its lock and ResumeSplit.
func (u *userMailbox) PendingSplit() (string, bool, error) {
	j, ok, err := u.readSplitJournal()
	return j.Folder, ok, err
}

// ResumeSplit finishes what a stopped split left (MAILCRYPT §14.9); the
// caller holds the folder's lock. rows answers the folder's index rows, uid
// to map_uid, read once. Before the repoint was marked, the old record's
// reference is known to be whole: a record placed after the journal with the
// split's GUID and folder that no row of the folder names gives its
// reference back, and when the journal's row names a record placed after it,
// the old record loses the reference the split moved. After the mark nothing
// tells whether that happened, so the count is left and reported as one: at
// worst a record only a storage rebuild reclaims, as after a stopped expunge.
func (u *userMailbox) ResumeSplit(rows func(folder string) (map[uint32]uint32, error)) (refcountLeft int, err error) {
	j, ok, err := u.readSplitJournal()
	if err != nil || !ok {
		return 0, err
	}
	if j.Stage == splitRepointed {
		slog.Debug("mdbox/split: a stopped split's old record keeps its count; a storage rebuild reclaims it",
			"user", u.username, "folder", j.Folder, "uid", j.UID, "map_uid", j.Old)
		return 1, u.removeSplitJournal()
	}
	byUID, err := rows(j.Folder)
	if err != nil {
		return 0, err
	}
	named := make(map[uint32]bool, len(byUID))
	for _, k := range byUID {
		named[k] = true
	}
	mp, err := u.openMap()
	if err != nil {
		return 0, err
	}
	var orphans []uint32
	if err := mp.EachRecordReloaded(func(e mdboxmap.MapEntry) error {
		if e.UID < j.Below || e.RefCount == 0 || named[e.UID] || hex.EncodeToString(e.GUID[:]) != j.GUID {
			return nil
		}
		if tr, terr := u.trailerOf(e); terr == nil && tr.origMailbox == j.Folder {
			orphans = append(orphans, e.UID)
		}
		return nil
	}); err != nil {
		return 0, fmt.Errorf("mdbox/split: resume: %w", err)
	}
	if len(orphans) > 0 {
		if err := mp.UpdateRefcounts(orphans, -1); err != nil {
			return 0, fmt.Errorf("mdbox/split: resume: release %v: %w", orphans, err)
		}
	}
	if cur, ok := byUID[j.UID]; ok && cur != j.Old && cur >= j.Below {
		if err := mp.UpdateRefcounts([]uint32{j.Old}, -1); err != nil {
			return 0, fmt.Errorf("mdbox/split: resume: unreference map_uid %d: %w", j.Old, err)
		}
	}
	return 0, u.removeSplitJournal()
}

const (
	splitPlacing     = "placing"
	splitRepointed   = "repointed"
	splitJournalFile = "crypt-split.json"
)

// splitJournal is the one split in flight in a store (one crypt job runs per
// user).
type splitJournal struct {
	Folder string `json:"folder"`
	UID    uint32 `json:"uid"`
	Old    uint32 `json:"old"`
	// Below is the map's next map_uid when the journal was written: the new
	// record, and any orphan of this split, is at or above it.
	Below uint32 `json:"below"`
	GUID  string `json:"guid"`
	Stage string `json:"stage"`
}

func (u *userMailbox) splitJournalPath() string { return filepath.Join(u.home, splitJournalFile) }

func (u *userMailbox) writeSplitJournal(j splitJournal) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	tmp := u.splitJournalPath() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("mdbox/split: journal: %w", err)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return fmt.Errorf("mdbox/split: journal: %w", err)
	}
	if err := fsyncFile(f); err != nil {
		_ = f.Close()
		return fmt.Errorf("mdbox/split: journal: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("mdbox/split: journal: %w", err)
	}
	// Under the map's hold: the hold must still be ours before it shows.
	if err := locks.Check(); err != nil {
		return err
	}
	if err := os.Rename(tmp, u.splitJournalPath()); err != nil {
		return fmt.Errorf("mdbox/split: journal: %w", err)
	}
	return fsyncDir(u.home)
}

func (u *userMailbox) readSplitJournal() (splitJournal, bool, error) {
	var j splitJournal
	b, err := os.ReadFile(u.splitJournalPath())
	if errors.Is(err, os.ErrNotExist) {
		return j, false, nil
	}
	if err != nil {
		return j, false, fmt.Errorf("mdbox/split: journal: %w", err)
	}
	if err := json.Unmarshal(b, &j); err != nil {
		return j, false, fmt.Errorf("mdbox/split: journal %s: %w", u.splitJournalPath(), err)
	}
	return j, true, nil
}

func (u *userMailbox) removeSplitJournal() error {
	if err := os.Remove(u.splitJournalPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("mdbox/split: journal: %w", err)
	}
	return fsyncDir(u.home)
}

// TestSplitCrash stops a split at a stage ("placing" after the new record,
// "repointed" before the old record's unreference), as a crash would, when
// it answers true. Test seam, for the crypt job's tests in another package.
var TestSplitCrash func(stage string) bool

// errSplitCrashed is the split a test stopped.
var errSplitCrashed = errors.New("mdbox/split: stopped by a test")

// trailerOf is a record's trailer, read from whichever tier holds its file.
func (u *userMailbox) trailerOf(e mdboxmap.MapEntry) (parsedTrailer, error) {
	var lastErr error = os.ErrNotExist
	for _, p := range []string{u.mfilePath(e.FileID), u.mfileAltPath(e.FileID)} {
		f, err := os.Open(p)
		if err != nil {
			lastErr = err
			continue
		}
		_, tr, rerr := readRecordBodyAndTrailer(f, e.Offset)
		_ = f.Close()
		if rerr != nil {
			return parsedTrailer{}, rerr
		}
		return tr, nil
	}
	return parsedTrailer{}, lastErr
}
