package maildir

import (
	"os"
	"path/filepath"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// SealedRecord is a message's stored bytes as they are, for a re-wrap into
// another folder of the same user (MAILCRYPT §14.5).
func (u *userMailbox) SealedRecord(folder string, m *mailbox.MessageMeta) ([]byte, error) {
	name, err := u.RecordPath(folder, m)
	if err != nil {
		return nil, err
	}
	p, ok := u.locate(folder, name)
	if !ok {
		p = filepath.Join(u.folderPath(folder), "cur", name)
	}
	return os.ReadFile(p)
}

// CryptView is the crypt layer's view of folder.
func (u *userMailbox) CryptView(folder string) (*mailcrypt.Layer, error) { return u.crypt(folder) }
