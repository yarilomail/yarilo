package dboxv2

import (
	"os"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxmetrics"
)

// fsyncFile and fsyncDirectory are syncFile and syncDirectory measured as
// fsync (#3038).
func fsyncFile(f *os.File) error {
	return mailboxmetrics.TimeFsync(driverName, func() error { return syncFile(f) })
}

func fsyncDirectory(dir string) error {
	return mailboxmetrics.TimeFsync(driverName, func() error { return syncDirectory(dir) })
}
