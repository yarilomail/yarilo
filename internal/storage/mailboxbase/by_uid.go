package mailboxbase

import (
	"fmt"
	"io"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxmetrics"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// OpenMessage reads a message's body from what the record says. A driver that
// cannot answer from a record names no message here (#1700).
func OpenMessage(box mailbox.UserMailbox, folder string, m *mailbox.MessageMeta) (io.ReadCloser, error) {
	addr, ok := mailbox.Driver(box).(mailbox.UIDAddressable)
	if !ok {
		return nil, fmt.Errorf("mailbox: %T cannot find a message from its record", mailbox.Driver(box))
	}
	driver := mailbox.DriverNameOf(box)
	mailboxmetrics.ObserveOpen(driver)
	start := time.Now()
	rc, err := addr.OpenRecord(folder, m)
	if err != nil {
		return nil, err
	}
	return mailboxmetrics.CountedBody(driver, time.Since(start), rc), nil
}

// MessagePath names a message for the operations that take a name -- copy,
// move, remove -- which stay the driver's own vocabulary.
func MessagePath(box mailbox.UserMailbox, folder string, m *mailbox.MessageMeta) (string, error) {
	addr, ok := mailbox.Driver(box).(mailbox.UIDAddressable)
	if !ok {
		return "", fmt.Errorf("mailbox: %T cannot name a message from its record", mailbox.Driver(box))
	}
	return addr.RecordPath(folder, m)
}

// RemoveMessage unlinks it by the name the driver gives it.
func RemoveMessage(box mailbox.UserMailbox, folder string, m *mailbox.MessageMeta) error {
	name, err := MessagePath(box, folder, m)
	if err != nil {
		return err
	}
	return box.Remove(folder, name)
}

// Readable reports whether a message's body can be found from its record.
func Readable(box mailbox.UserMailbox, m *mailbox.MessageMeta) bool {
	_, ok := mailbox.Driver(box).(mailbox.UIDAddressable)
	return ok
}
