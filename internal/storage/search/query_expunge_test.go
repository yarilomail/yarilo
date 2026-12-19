package search

import (
	"errors"
	"testing"
	"time"
)

// The reference's two refusals of an expunge, read through OR, NOT and
// parentheses, with MAILBOX-GUID a folder term as MAILBOX is.
func TestCheckExpunge(t *testing.T) {
	const guid = "0123456789abcdef0123456789abcdef"
	for _, c := range []struct {
		query string
		want  error
	}{
		{"MAILBOX Trash SAVEDBEFORE 30d", nil},
		{"MAILBOX Trash ALL", nil},
		{"MAILBOX-GUID " + guid + " BEFORE 2024-01-01", nil},
		{"(MAILBOX Trash SEEN) OR (MAILBOX Spam ALL)", nil},
		{"MAILBOX * NOT MAILBOX INBOX ALL", nil},
		{"SUBJECT x", ErrExpungeNoFolder},
		{"NOT MAILBOX INBOX SUBJECT x", ErrExpungeNoFolder},
		{"MAILBOX Trash OR SUBJECT x", ErrExpungeNoFolder},
		{"(MAILBOX Trash SEEN) OR SEEN", ErrExpungeNoFolder},
		{"MAILBOX Trash", ErrExpungeOnlyFolder},
		{"MAILBOX-GUID " + guid, ErrExpungeOnlyFolder},
		{"MAILBOX Trash OLDESTONLY", ErrExpungeOnlyFolder},
		{"MAILBOX * NOT MAILBOX INBOX", ErrExpungeOnlyFolder},
		{"MAILBOX Trash OR MAILBOX Spam", ErrExpungeOnlyFolder},
		{"(MAILBOX Trash SEEN) OR MAILBOX Spam", ErrExpungeOnlyFolder},
	} {
		q, err := ParseQuery(c.query, time.Now())
		if err != nil {
			t.Fatalf("%q: %v", c.query, err)
		}
		if got := q.CheckExpunge(); !errors.Is(got, c.want) {
			t.Errorf("%q: %v, want %v", c.query, got, c.want)
		}
	}
}
