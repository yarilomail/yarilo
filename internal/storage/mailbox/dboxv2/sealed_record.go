package dboxv2

import (
	"io"
	"path/filepath"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// SealedRecord is a message's stored body as it is, for a re-wrap into
// another folder of the same user (MAILCRYPT §14.5).
func (u *userMailbox) SealedRecord(folder string, m *mailbox.MessageMeta) ([]byte, error) {
	name, err := u.RecordPath(folder, m)
	if err != nil {
		return nil, err
	}
	f, sec, err := openBody(filepath.Join(u.folderPath(folder), name))
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck
	return io.ReadAll(sec)
}

// CryptView is the crypt layer's view of folder.
func (u *userMailbox) CryptView(folder string) (*mailcrypt.Layer, error) {
	return u.crypt(u.CryptFolderDir(folder))
}
