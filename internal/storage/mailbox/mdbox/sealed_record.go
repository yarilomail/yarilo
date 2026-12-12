package mdbox

import (
	"fmt"
	"io"
	"os"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// SealedRecord is a message's stored body as it is in its m.N file, for a
// re-wrap into another folder of the same user (MAILCRYPT §14.5).
func (u *userMailbox) SealedRecord(folder string, m *mailbox.MessageMeta) ([]byte, error) {
	name, err := u.RecordPath(folder, m)
	if err != nil {
		return nil, err
	}
	mapUID, err := parseFilename(name)
	if err != nil {
		return nil, err
	}
	mp, err := u.openMap()
	if err != nil {
		return nil, err
	}
	entry, ok, err := mp.Lookup(mapUID)
	if err != nil || !ok {
		return nil, fmt.Errorf("mdbox/sealed: map_uid %d: %w", mapUID, mailbox.ErrCorruptStorage)
	}
	f, err := os.Open(u.mfilePath(entry.FileID))
	if err != nil && u.AltEnabled() {
		f, err = os.Open(u.mfileAltPath(entry.FileID))
	}
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck
	bodyOff, size, err := readRecordHeader(f, entry.Offset)
	if err != nil {
		return nil, err
	}
	out := make([]byte, size)
	if _, err := io.ReadFull(io.NewSectionReader(f, bodyOff, int64(size)), out); err != nil {
		return nil, err
	}
	return out, nil
}

// CryptView is the crypt layer's view of folder.
func (u *userMailbox) CryptView(folder string) (*mailcrypt.Layer, error) { return u.crypt(folder) }
