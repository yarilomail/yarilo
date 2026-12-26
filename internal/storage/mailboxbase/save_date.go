package mailboxbase

import (
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// SavedAt is when the message was saved into folder: the date its record
// keeps, else, for a record written without one, its file's change time. A
// store with no file to ask (a virtual folder) answers the received date.
func SavedAt(box mailbox.Box, folder string, m *mailbox.MessageMeta) (time.Time, error) {
	if m.SaveDate != 0 {
		return time.Unix(int64(m.SaveDate), 0).UTC(), nil
	}
	timer, ok := mailbox.Driver(box.Store()).(mailbox.FileChangeTimer)
	if !ok {
		return m.InternalDate, nil
	}
	name, err := box.MessagePath(folder, m)
	if err != nil {
		return time.Time{}, err
	}
	t, err := timer.FileChangeTime(folder, name)
	return t.UTC(), err
}
