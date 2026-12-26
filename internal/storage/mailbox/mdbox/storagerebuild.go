package mdbox

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox/mdboxmap"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// allMessages selects every message in a folder for GetMessages.
var allMessages = mailbox.SeqSet{{From: 1, To: 0}}

// A rebuild or heal hold takes storage.mdbox_rebuild_lock_ttl, renewed for as
// long as the work runs (#2234), and waits storage.mdbox_rebuild_lock_wait.

// withMapLock holds the map X lock across fn, serialising a rebuild against
// deliveries; fn's context is cancelled once the lease cannot be renewed.
func (u *userMailbox) withMapLock(fn func(context.Context) error) error {
	if u.b.locker == nil {
		return fn(context.Background())
	}
	key := locks.MdboxMapKey(u.lockUser)
	if held, err := locks.Reentrant(u.b.locker, key, "mdbox-rebuild", false); err != nil {
		return err
	} else if held != locks.HoldNone {
		return fn(context.Background())
	}
	err := locks.WithLockWaiting(locks.WithSite(context.Background(), "mdbox-rebuild"), u.b.locker, key, u.owner,
		locktimes.Get().MdboxRebuildTTL, locktimes.Renew(locktimes.Get().MdboxRebuildTTL), locktimes.Get().MdboxRebuildWait, fn)
	if err != nil {
		return fmt.Errorf("mdbox/rebuild: map lock: %w", err)
	}
	return nil
}

// stillHeld refuses a write once the lease is gone: a save may already be in
// the file this hold was rewriting.
func stillHeld(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mdbox: map lock lost: %w", err)
	}
	return nil
}

// RebuildStorage reconciles the map against the m.<N> files and recomputes every
// refcount from folder references. An unreferenced record goes to zero and is
// never re-filed: untagged, lost mail and leak garbage look alike. Lock order is
// map outer, folder inner -- the same order delivery takes, so there is no
// inversion. QUIESCENCE REQUIRED -- only the map lock is held.
func (u *userMailbox) RebuildStorage(box mailbox.Box, idx mailbox.UserIndex, restoreOrphans bool) (mailbox.StorageRebuildStats, error) {
	var stats mailbox.StorageRebuildStats

	// Alt-mounted guard: a configured-but-unmounted alt tier would make every
	// alt-resident message look vanished and get mass-expunged. Refuse.
	if u.AltEnabled() {
		if _, err := os.Stat(u.altStoragePath()); err != nil {
			return stats, fmt.Errorf("mdbox/rebuild: alt storage %q unavailable, refusing to rebuild (would expunge alt-resident mail): %w", u.altStoragePath(), err)
		}
	}

	m, err := u.openMap()
	if err != nil {
		return stats, err
	}

	err = u.withMapLock(func(ctx context.Context) error {
		// A frame at the size the file does not announce reads as corruption to
		// the reference, and the rebuild is where it is rewritten (#1687).
		fixed, nerr := u.normaliseStorageFrames(ctx)
		if nerr != nil {
			return nerr
		}
		stats.FilesNormalised = fixed
		// Abort on an incomplete scan: a half-corrupt m.<N> or a transient I/O read
		// is indistinguishable from "message gone", so expunging on it would delete
		// live mail. The wrapped error names the bad file; move/repair it and re-run.
		located, serr := u.scanLocated()
		if serr != nil {
			return fmt.Errorf("mdbox/rebuild: refusing to rebuild on an incomplete scan; move or repair the named m.<N> and re-run: %w", serr)
		}
		// Records the map lost go back into it, under restore_orphans only, so
		// that phase 3 can file them home (#2827).
		if restoreOrphans {
			n, rerr := registerUnmapped(m, located)
			if rerr != nil {
				return rerr
			}
			stats.Reregistered = n
		}
		scanned := make([]mailbox.ScanRecord, len(located))
		guidOwner := make(map[[16]byte]uint32, len(located))
		var moved []mdboxmap.MovedRecord
		for i, r := range located {
			scanned[i] = r.scan
			if r.entry.UID == 0 {
				continue
			}
			if r.scan.GUID != ([16]byte{}) {
				guidOwner[r.scan.GUID] = r.entry.UID
			}
			if r.entry.FileID != r.fileID || r.entry.Offset != r.physicalOffset {
				moved = append(moved, mdboxmap.MovedRecord{
					UID: r.entry.UID, FileID: r.fileID, Offset: r.physicalOffset, Size: r.length, GUID: r.entry.GUID,
				})
			}
		}
		stats.Scanned = len(scanned)

		// present maps map_uid → scan record (carries OrigMailbox for restore).
		present := make(map[string]*mailbox.ScanRecord, len(scanned))
		presentUIDs := make(map[uint32]bool, len(scanned))
		for i := range scanned {
			fn := scanned[i].Filename
			if fn == "" {
				continue
			}
			present[fn] = &scanned[i]
			if uid, perr := parseFilename(fn); perr == nil {
				presentUIDs[uid] = true
			}
		}

		folders, ferr := u.ListFolders()
		if ferr != nil {
			return fmt.Errorf("mdbox/rebuild: list folders: %w", ferr)
		}

		// Phase 1: reset each folder to the records whose map_uid is still on
		// disk. A folder whose index is lost opens empty here: a session's open
		// refuses it, naming this rebuild as the remedy (#2827).
		// Only under restore-orphans: without it nothing would be filed back,
		// and an empty folder would stand where the refusal stood.
		open := box.Folder
		if lo, ok := idx.(mailbox.LostIndexOpener); ok && restoreOrphans {
			open = func(name string, _ uint32) (*mailbox.Folder, error) { return lo.OpenFolderForRebuild(name) }
		}
		for _, fe := range folders {
			f, oerr := open(fe.Name, 0)
			if oerr != nil {
				return fmt.Errorf("mdbox/rebuild: open %q: %w", fe.Name, oerr)
			}
			dropped, remapped, rerr := u.resetFolderToPresent(idx, f, present, guidOwner)
			if rerr != nil {
				return rerr
			}
			stats.Remapped += remapped
			if len(dropped) > 0 {
				if stats.ExpungedCopies == nil {
					stats.ExpungedCopies = make(map[string][]mailbox.ExpungedCopy)
				}
				stats.ExpungedCopies[f.Name] = dropped
			}
			stats.FoldersRebuilt++
		}

		// Phase 2: re-read every folder to build the authoritative reference count
		// per map_uid (post-reset, picking up any in-flight delivery whose folder
		// append landed after its folder's phase-1 reset). The refcount is
		// recomputed to this count.
		refCount := make(map[uint32]int, len(scanned))
		reread := func() error {
			for _, fe := range folders {
				f, oerr := box.Folder(fe.Name, 0)
				if oerr != nil {
					return fmt.Errorf("mdbox/rebuild: reopen %q: %w", fe.Name, oerr)
				}
				msgs, gerr := idx.GetMessages(f.ID, allMessages)
				if gerr != nil {
					return fmt.Errorf("mdbox/rebuild: reread %q: %w", fe.Name, gerr)
				}
				for _, mm := range msgs {
					// The record carries its own map_uid; a record that carries
					// none stands for no storage and counts for nothing (#1700).
					if mm.MapUID != 0 {
						refCount[mm.MapUID]++
					}
				}
			}
			return nil
		}
		if err := reread(); err != nil {
			return err
		}

		// Phase 3, opt-in: tagged orphans go home; an untagged one is never
		// re-filed.
		if restoreOrphans {
			restored, rerr := u.restoreTaggedOrphans(box, idx, present, refCount)
			if rerr != nil {
				return rerr
			}
			stats.OrphansRestored = restored
		}

		if beforeRebuildCommit != nil {
			beforeRebuildCommit(ctx)
		}
		if err := stillHeld(ctx); err != nil {
			return err
		}
		// An entry found by its GUID at another place follows its bytes (#2236).
		if len(moved) > 0 {
			if err := m.AppendMove(moved, nil); err != nil {
				return fmt.Errorf("mdbox/rebuild: repoint: %w", err)
			}
			stats.Repointed = len(moved)
		}
		if err := stillHeld(ctx); err != nil {
			return err
		}
		// Drop map records whose message vanished from storage.
		dropped, derr := m.ExpungeVanished(presentUIDs)
		if derr != nil {
			return fmt.Errorf("mdbox/rebuild: expunge vanished map records: %w", derr)
		}
		stats.Expunged = dropped

		// Recompute refcounts from the actual references (including just-restored
		// orphans): unreferenced records go to zero-ref so purge reclaims them.
		if err := stillHeld(ctx); err != nil {
			return err
		}
		zeroed, rerr := m.SetRefcountsFromReferences(refCount)
		if rerr != nil {
			return fmt.Errorf("mdbox/rebuild: recompute refcounts: %w", rerr)
		}
		stats.UnreferencedZeroref = zeroed
		if zeroed > 0 {
			slog.Warn("mdbox/rebuild: unreferenced messages set zero-ref for purge (NOT resurrected)",
				"user", u.username, "unreferenced", zeroed, "restored", stats.OrphansRestored, "scanned", stats.Scanned)
		}
		return nil
	})
	if err != nil {
		return stats, err
	}

	if err := m.BumpRebuildCount(); err != nil {
		return stats, fmt.Errorf("mdbox/rebuild: bump generation: %w", err)
	}
	stats.RebuildCount = m.RebuildCount()
	return stats, nil
}

// beforeRebuildCommit marks where a rebuild starts writing the map, for the row
// that lapses its lease there.
var beforeRebuildCommit func(context.Context)

// restoreTaggedOrphans re-files every unreferenced message carrying an
// orig-mailbox tag, through the same path a delivery takes so the folder's
// aggregates stay right. Untagged records are left for purge.
func (u *userMailbox) restoreTaggedOrphans(box mailbox.Box, idx mailbox.UserIndex, present map[string]*mailbox.ScanRecord, refCount map[uint32]int) (int, error) {
	// Deterministic order so two runs restore identically.
	fns := make([]string, 0, len(present))
	for fn := range present {
		fns = append(fns, fn)
	}
	sort.Strings(fns)

	openFolders := make(map[string]*mailbox.Folder)
	restored := 0
	for _, fn := range fns {
		rec := present[fn]
		if rec.OrigMailbox == "" {
			continue // no home recorded; never guess, leave for purge
		}
		uid, perr := parseFilename(fn)
		if perr != nil || refCount[uid] != 0 {
			continue // only currently-unreferenced records are orphans
		}
		target, oerr := u.openOrCreateFolder(box, rec.OrigMailbox, openFolders)
		if oerr != nil {
			return restored, oerr
		}
		// A restored orphan comes back with default flags (unseen, no keywords):
		// flags live in the fileindex, an orphan is a message no index references,
		// and the storage trailer carries no flags, so there is no surviving source.
		nm := &mailbox.MessageMeta{
			MapUID:       uid,
			Size:         rec.Size,
			VSize:        rec.VSize,
			InternalDate: rec.InternalDate,
			GUID:         rec.GUID,
		}
		if err := idx.AllocateAndAppend(target.ID, nm); err != nil {
			return restored, fmt.Errorf("mdbox/rebuild: restore %s into %q: %w", fn, rec.OrigMailbox, err)
		}
		refCount[uid]++
		restored++
	}
	return restored, nil
}

// openOrCreateFolder returns an index handle for name, creating the mailbox
// (storage dir + index folder) if it does not exist. Handles are cached in the
// supplied map for the duration of the rebuild.
func (u *userMailbox) openOrCreateFolder(box mailbox.Box, name string, cache map[string]*mailbox.Folder) (*mailbox.Folder, error) {
	if f, ok := cache[name]; ok {
		return f, nil
	}
	exists, err := u.FolderExists(name)
	if err != nil {
		// Surface a transient stat failure (EIO/NFS) rather than mistaking it for
		// "absent" and later failing with a misleading "folder does not exist".
		return nil, fmt.Errorf("mdbox/rebuild: stat restore target %q: %w", name, err)
	}
	if !exists {
		if cerr := u.Create(name); cerr != nil {
			return nil, fmt.Errorf("mdbox/rebuild: create restore target %q: %w", name, cerr)
		}
	}
	f, err := box.Folder(name, 0)
	if err != nil {
		return nil, fmt.Errorf("mdbox/rebuild: open restore target %q: %w", name, err)
	}
	cache[name] = f
	return f, nil
}

// resetFolderToPresent drops the folder's records whose map_uid the scan did not
// find, keeping everything else intact, and returns the dropped UIDs.
func (u *userMailbox) resetFolderToPresent(idx mailbox.UserIndex, f *mailbox.Folder, present map[string]*mailbox.ScanRecord, guidOwner map[[16]byte]uint32) ([]mailbox.ExpungedCopy, int, error) {
	existing, err := idx.GetMessages(f.ID, allMessages)
	if err != nil {
		return nil, 0, fmt.Errorf("mdbox/rebuild: get messages %q: %w", f.Name, err)
	}
	var zero [16]byte
	remapped := 0
	rebuilt := make([]*mailbox.MessageMeta, 0, len(existing))
	for _, mm := range existing {
		if mm.MapUID == 0 {
			continue
		}
		rec, ok := present[strconv.FormatUint(uint64(mm.MapUID), 10)]
		// The GUID wins over a map_uid that is gone or names other bytes (#2236).
		if mm.GUID != zero && (!ok || (rec.GUID != zero && rec.GUID != mm.GUID)) {
			if owner, has := guidOwner[mm.GUID]; has {
				mm.MapUID, ok = owner, true
				remapped++
			}
		}
		if !ok {
			continue // map_uid vanished from storage; drop this record
		}
		rebuilt = append(rebuilt, mm)
	}
	sort.Slice(rebuilt, func(i, j int) bool { return rebuilt[i].UID < rebuilt[j].UID })
	expunged, err := idx.ResetFolder(f.ID, rebuilt)
	if err != nil {
		return nil, 0, fmt.Errorf("mdbox/rebuild: reset %q: %w", f.Name, err)
	}
	return expunged, remapped, nil
}

// registerUnmapped enters into the map every record it holds no entry for:
// the map is on the index volume, and a lost index volume takes it along with
// the folders' indexes. Only a record phase 3 can file home is entered, one
// carrying its GUID and its folder; and only one copy of a GUID, never a GUID
// an entry already carries, since a second copy is what a compaction leaves
// behind it. Each record entered is named by its new entry.
func registerUnmapped(m *mdboxmap.Map, located []scanRecord) (int, error) {
	var zero [16]byte
	owned := map[[16]byte]bool{}
	for _, r := range located {
		if r.entry.UID != 0 && r.scan.GUID != zero {
			owned[r.scan.GUID] = true
		}
	}
	var idx []int
	var layouts []mdboxmap.RecordLayout
	for i, r := range located {
		if r.entry.UID != 0 || r.scan.GUID == zero || r.scan.OrigMailbox == "" || owned[r.scan.GUID] {
			continue
		}
		owned[r.scan.GUID] = true
		idx = append(idx, i)
		layouts = append(layouts, mdboxmap.RecordLayout{
			FileID: r.fileID, Offset: r.physicalOffset, Size: r.length, GUID: r.scan.GUID})
	}
	if len(layouts) == 0 {
		return 0, nil
	}
	uids, err := m.AppendRecords(layouts)
	if err != nil {
		return 0, fmt.Errorf("mdbox/rebuild: enter unmapped records: %w", err)
	}
	for k, i := range idx {
		r := &located[i]
		r.entry = mdboxmap.MapEntry{UID: uids[k], FileID: r.fileID, Offset: r.physicalOffset, Size: r.length, GUID: r.scan.GUID}
		r.scan.Filename = strconv.FormatUint(uint64(uids[k]), 10)
	}
	return len(uids), nil
}
