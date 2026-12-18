package mailbox

import (
	"os"
	"time"
)

// FileChangeTimer is a store whose messages are files: it answers a message
// file's inode-change time, the save date of a record that carries none, as
// the reference reads one.
type FileChangeTimer interface {
	FileChangeTime(folder, filename string) (time.Time, error)
}

// FileChangeTime is the inode-change time of the file at path.
func FileChangeTime(path string) (time.Time, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}, err
	}
	if t, ok := changeTime(fi); ok {
		return t, nil
	}
	return fi.ModTime(), nil
}
