package maildir

import (
	"os"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxmetrics"
)

// fsyncFile and fsyncDir are syncFile and syncDir measured as fsync (#3038).
func fsyncFile(f *os.File) error {
	return mailboxmetrics.TimeFsync(driverName, func() error { return syncFile(f) })
}

func fsyncDir(dir string) error {
	return mailboxmetrics.TimeFsync(driverName, func() error { return syncDir(dir) })
}
