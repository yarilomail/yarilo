package mdbox

import (
	"errors"
	"fmt"
	"os"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox/mdboxmap"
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
	recLen := uint32(dboxRecordLen(body, entry.GUID, folder, messageHeaderSizeLegacy))
	var newUID uint32
	if err := mp.Place(func(p *mdboxmap.Placement) error {
		var perr error
		newUID, perr = u.placeSized(p, folder, body, entry.GUID, tr.internalDate, recLen, recSizes{v: tr.vsize})
		return perr
	}); err != nil {
		return fmt.Errorf("mdbox/split: place: %w", err)
	}
	if err := repoint(newUID); err != nil {
		if uerr := mp.UpdateRefcounts([]uint32{newUID}, -1); uerr != nil {
			err = errors.Join(err, fmt.Errorf("mdbox/split: release map_uid %d: %w", newUID, uerr))
		}
		return err
	}
	if testAfterSplitRepoint != nil {
		testAfterSplitRepoint()
	}
	if err := mp.UpdateRefcounts([]uint32{m.MapUID}, -1); err != nil {
		return fmt.Errorf("mdbox/split: unreference map_uid %d: %w", m.MapUID, err)
	}
	return nil
}

// testAfterSplitRepoint runs between the repoint and the old record's
// unreference. Test seam: a run stopped there.
var testAfterSplitRepoint func()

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
