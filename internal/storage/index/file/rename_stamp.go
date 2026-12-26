package file

import (
	"encoding/binary"
	"fmt"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailindex"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The last-rename-stamp extension: when the folder was last renamed, one
// uint32 of Unix seconds, registered (4, 0, 4) as the reference registers it,
// so a store taken over from there carries its stamps and keeps ours.
const (
	extNameRenameStamp = "last-rename-stamp"
	renameStampSize    = 4
)

func encodeRenameStamp(at uint32) []byte {
	b := make([]byte, renameStampSize)
	binary.LittleEndian.PutUint32(b, at)
	return b
}

func decodeRenameStamp(b []byte) (uint32, bool) {
	if len(b) < renameStampSize {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b), true
}

// RenameStamp reads when the folder was last renamed; absent reads false.
func (u *userIndex) RenameStamp(folderID uint64) (uint32, bool) {
	var (
		at uint32
		ok bool
	)
	err := u.withFolderHeaderUnlocked(folderID, func(fs *folderState) error {
		if ext := findExt(fs.file.Extensions, extNameRenameStamp); ext != nil {
			at, ok = decodeRenameStamp(ext.HdrData)
		}
		return nil
	})
	if err != nil {
		return 0, false
	}
	return at, ok
}

// SetRenameStamp records a rename at at: journalled as the extension's header
// update once it is registered, registered with a base write the first time.
func (u *userIndex) SetRenameStamp(folderID uint64, at uint32) error {
	return u.withFolderSite(folderID, lockSiteRenameStamp, func(fs *folderState) error {
		data := encodeRenameStamp(at)
		ext := findExt(fs.file.Extensions, extNameRenameStamp)
		if ext == nil {
			if err := fs.file.AddHeaderExtension(extNameRenameStamp, data, 4, fs.file.Header.UIDValidity); err != nil {
				return fmt.Errorf("fileindex/rename-stamp: %w", err)
			}
			return fs.flush()
		}
		if was, ok := decodeRenameStamp(ext.HdrData); ok && was == at {
			return nil
		}
		intro, err := fs.extIntroRecord(extNameRenameStamp)
		if err != nil {
			return err
		}
		return fs.journalRecords([][]byte{intro, encLogRec(mailindex.TxTypeExtHdrUpdate, 0,
			mailindex.EncodeTxExtHdrUpdatePayload(mailindex.TxExtHdrUpdate{Offset: 0, Data: data}))})
	})
}

// OldestMessages reads the folder's first n records in uid order: the batch
// an expunge rule looks at, without reading the folder past it.
func (u *userIndex) OldestMessages(folderID uint64, n int) ([]*mailbox.MessageMeta, error) {
	var out []*mailbox.MessageMeta
	err := u.withFolderROUnlocked(folderID, func(fs *folderState) error {
		out = out[:0] // a read the base moved under runs again
		if err := fs.loadRecords(); err != nil {
			return err
		}
		for i := range min(n, fs.recordCount()) {
			out = append(out, fs.metaAt(i))
		}
		return nil
	})
	return out, err
}
