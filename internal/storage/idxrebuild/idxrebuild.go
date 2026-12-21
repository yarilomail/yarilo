// Package idxrebuild holds the driver-agnostic folder index rebuild core:
// scan the physical storage (UserMailbox.Scan), match the result against the
// current index by filename to preserve UIDs, and atomically replace the record
// set (UserIndex.ResetFolder). It is the single implementation shared by the
// operator rebuild endpoint (backend-api) and the reactive auto-rebuild that
// fires when a dbox driver detects a missing/corrupt message.
//
// The caller is responsible for the cross-process mailbox lock and for opening
// the folder handle; RebuildFolder only reads and rewrites the record set.
package idxrebuild

import (
	"fmt"
	"sort"
	"strconv"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Stats reports what a RebuildFolder pass did.
type Stats struct {
	Scanned        int
	UIDsPreserved  int
	UIDsAssigned   int
	OrphansDropped int
	// ExpungedCopies are the records the reset dropped (their file vanished),
	// each with the message it was: a search index retracts by that (#1986).
	ExpungedCopies []mailbox.ExpungedCopy
}

// ExpungeMissing is the reactive-heal counterpart to RebuildFolder: it removes
// only the index records whose backing file is gone from storage, one targeted
// ExpungeMessage each (which writes a QRESYNC tombstone and decrements the quota
// aggregate). It never assigns UIDs and never does a full ResetFolder, so it
// cannot race a concurrent delivery into duplicate UIDs the way a full rebuild
// can - a message the index does not yet know about is simply left alone rather
// than imported. Returns the number of records expunged.
//
// The caller holds the folder's mailbox lock. Orphan files on disk that the
// index has never seen are NOT imported here - that is corruption repair, not
// orphan adoption, which belongs to the operator rebuild.
func ExpungeMissing(b mailbox.Box, idx mailbox.UserIndex, folder *mailbox.Folder) ([]mailbox.ExpungedCopy, error) {
	scanned, err := b.Store().Scan(folder.Name)
	if err != nil {
		return nil, fmt.Errorf("idxrebuild/scan: %w", err)
	}
	// Keyed by GUID: the index no longer keeps a name, and the GUID is what
	// both sides carry for the same message (#1700).
	present := make(map[[16]byte]struct{}, len(scanned))
	for i := range scanned {
		if scanned[i].GUID != ([16]byte{}) {
			present[scanned[i].GUID] = struct{}{}
		}
	}
	existing, err := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		return nil, fmt.Errorf("idxrebuild/get messages: %w", err)
	}
	var expunged []mailbox.ExpungedCopy
	for _, m := range existing {
		if m.GUID == ([16]byte{}) {
			continue // a record from before GUIDs: nothing to compare it by
		}
		if _, ok := present[m.GUID]; ok {
			continue
		}
		if err := idx.ExpungeMessage(folder.ID, m.UID); err != nil {
			return expunged, fmt.Errorf("idxrebuild/expunge %d: %w", m.UID, err)
		}
		expunged = append(expunged, mailbox.ExpungedCopy{UID: m.UID, GUID: m.GUID})
	}
	return expunged, nil
}

// RebuildFolder regenerates idx's record set for folder from the physical
// storage reported by b.Store().Scan. Files the index already knows keep their UID
// (and, for dbox, their prior flags/keywords since the driver returns none);
// files the index has never seen are assigned a fresh UID from folder.NextUID
// upward; index records whose file has vanished are dropped. ResetFolder bumps
// NextUID past the highest surviving UID.
//
// The scan error is returned verbatim so the caller can classify it (e.g. a
// driver that has not implemented Scan yet).
func RebuildFolder(b mailbox.Box, idx mailbox.UserIndex, folder *mailbox.Folder) (Stats, error) {
	var stats Stats
	// A store whose writers rename files to change flags is scanned with their
	// lock held through the index write: unheld, a flag write between the
	// scan and the reset is undone by it (#2957).
	var err error
	if hs, ok := mailbox.Driver(b.Store()).(mailbox.HeldScanner); ok {
		err = hs.ScanHeld(folder.Name, func(scanned []mailbox.ScanRecord) error {
			return resetFromScan(idx, folder, scanned, &stats)
		})
	} else {
		var scanned []mailbox.ScanRecord
		if scanned, err = b.Store().Scan(folder.Name); err != nil {
			err = fmt.Errorf("idxrebuild/scan: %w", err)
		} else {
			err = resetFromScan(idx, folder, scanned, &stats)
		}
	}
	if err != nil {
		return stats, err
	}
	// A UID minted here is in no row of a driver that keeps its own (maildir),
	// and a read by UID fails until a session relinks it (#2392): relink now.
	if r, ok := mailbox.Driver(b.Store()).(mailbox.StoreReconciler); ok {
		if folder, err = idx.OpenFolder(folder.Name, folder.UIDValidity); err != nil {
			return stats, fmt.Errorf("idxrebuild/reopen: %w", err)
		}
		if _, err := r.ReconcileIndex(b, idx, folder); err != nil {
			return stats, fmt.Errorf("idxrebuild/relink: %w", err)
		}
	}
	return stats, nil
}

// resetFromScan replaces folder's records with the scanned set.
func resetFromScan(idx mailbox.UserIndex, folder *mailbox.Folder, scanned []mailbox.ScanRecord, stats *Stats) error {
	stats.Scanned = len(scanned)

	existing, err := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		return fmt.Errorf("idxrebuild/get messages: %w", err)
	}

	byGUID := make(map[[16]byte]*mailbox.MessageMeta, len(existing))
	for _, m := range existing {
		if m.GUID != ([16]byte{}) {
			byGUID[m.GUID] = m
		}
	}

	nextUID := folder.NextUID
	if nextUID == 0 {
		nextUID = 1
	}
	rebuilt := make([]*mailbox.MessageMeta, 0, len(scanned))
	for i := range scanned {
		rec := &scanned[i]
		if rec.Filename == "" {
			stats.OrphansDropped++
			continue
		}
		newMeta := &mailbox.MessageMeta{
			MapUID:       mapUIDOf(rec.Filename),
			Size:         rec.Size,
			VSize:        rec.VSize,
			InternalDate: rec.InternalDate,
			GUID:         rec.GUID,
		}
		if old, ok := byGUID[rec.GUID]; ok {
			newMeta.UID = old.UID
			// Preserve the record's own modseq so a rebuild does not restamp
			// every surviving message (a QRESYNC modseq storm); a newly assigned
			// UID keeps modseq 0 and ResetFolder stamps it fresh.
			newMeta.ModSeq = old.ModSeq
			// Driver-provided flags and keywords (maildir) win since the
			// filename trailer is the source of truth there; dbox returns
			// neither, so the index keeps its prior set unchanged.
			if len(rec.Flags) > 0 || len(rec.Keywords) > 0 {
				newMeta.Flags = rec.Flags
				newMeta.Keywords = rec.Keywords
			} else {
				newMeta.Flags = old.Flags
				newMeta.Keywords = old.Keywords
			}
			// A keyword the store cannot name is still a keyword: the record's
			// own set stands rather than losing it (#2957).
			if rec.KeywordsIncomplete {
				newMeta.Keywords = old.Keywords
			}
			// Preserve the AltTier marker so Fetch of alt-moved mail still
			// skips the primary open after a rebuild.
			newMeta.AltTier = old.AltTier
			stats.UIDsPreserved++
		} else {
			newMeta.UID = nextUID
			nextUID++
			newMeta.Flags = rec.Flags
			newMeta.Keywords = rec.Keywords
			stats.UIDsAssigned++
		}
		rebuilt = append(rebuilt, newMeta)
	}

	// Deterministic on-disk order so two consecutive rebuilds with the same
	// input produce byte-identical .index files.
	sort.Slice(rebuilt, func(i, j int) bool { return rebuilt[i].UID < rebuilt[j].UID })

	expunged, err := idx.ResetFolder(folder.ID, rebuilt)
	if err != nil {
		return fmt.Errorf("idxrebuild/reset folder: %w", err)
	}
	stats.ExpungedCopies = expunged
	return nil
}

// mapUIDOf reads an mdbox storage key out of the name a scan reported. Other
// drivers name a file otherwise and get a zero, which reads as "no key".
func mapUIDOf(name string) uint32 {
	id, err := strconv.ParseUint(name, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(id)
}

// BackfillGUIDs stamps GUIDs onto a folder whose index predates the guid
// extension; a folder already marked complete costs one O(1) header read.
// Values come from Scan, never invented here, or a later rebuild from storage
// would change EMAILID. Scan rather than List: mdbox enumerates via the index.
func BackfillGUIDs(b mailbox.Box, idx mailbox.UserIndex, folder *mailbox.Folder, name string) error {
	need, err := idx.GUIDBackfillNeeded(folder.ID)
	if err != nil || !need {
		return err
	}
	recs, err := b.Store().Scan(name)
	if err != nil {
		// No disk-scan, no GUIDs: stay pending rather than mark it done empty.
		return fmt.Errorf("idxrebuild: scan %s: %w", name, err)
	}
	byName := make(map[string][16]byte, len(recs))
	var zero [16]byte
	for _, r := range recs {
		if r.Filename != "" && r.GUID != zero {
			byName[r.Filename] = r.GUID
		}
	}
	msgs, err := idx.GetMessages(folder.ID, mailbox.SeqSet{})
	if err != nil {
		return fmt.Errorf("idxrebuild: read %s: %w", name, err)
	}
	guids := make(map[uint32][16]byte, len(msgs))
	for _, m := range msgs {
		// The name comes from the driver: a record no longer carries one, and
		// the scan reports files by the name they wear on disk (#1700).
		name, perr := b.MessagePath(folder.Name, m)
		if perr != nil {
			continue
		}
		if g, ok := byName[name]; ok {
			guids[m.UID] = g
		}
	}
	return idx.SetGUIDs(folder.ID, guids)
}
