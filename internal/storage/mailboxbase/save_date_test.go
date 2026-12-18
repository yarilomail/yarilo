package mailboxbase_test

import (
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A save records when it was made, whatever the message's received date; a
// record without one reads its file's change time, and a store with no file
// to ask reads the received date.
func TestSavedAtAndTheStamp(t *testing.T) {
	received := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		driver string
		new    func() mailbox.MailboxBackend
		// fallback says what a record without a save date answers.
		fileTime bool
	}{
		{"maildir", func() mailbox.MailboxBackend { return maildir.New() }, true},
		{"mdbox", func() mailbox.MailboxBackend { return mdbox.New() }, false},
	} {
		t.Run(tc.driver, func(t *testing.T) {
			info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: tc.driver}
			store := tc.new().OpenUser(info)
			defer store.Close() //nolint:errcheck
			if err := store.Init(); err != nil {
				t.Fatal(err)
			}
			idx := file.New().OpenUser(info)
			defer idx.Close() //nolint:errcheck
			box := mailboxbase.Open(store, idx)
			f, err := box.Folder("INBOX", 1)
			if err != nil {
				t.Fatal(err)
			}
			raw := "Subject: x\r\n\r\nbody\r\n"
			saved, vsize, guid, err := store.Save("INBOX", strings.NewReader(raw), 0, int64(len(raw)), nil, nil, [16]byte{})
			if err != nil {
				t.Fatal(err)
			}
			m := &mailbox.MessageMeta{Size: uint32(len(raw)), VSize: vsize, GUID: guid, InternalDate: received}
			if err := mailboxbase.RecordSaved(idx, store, f.ID, "INBOX", saved, m); err != nil {
				t.Fatal(err)
			}
			if since := time.Since(time.Unix(int64(m.SaveDate), 0)); m.SaveDate == 0 || since > time.Minute {
				t.Fatalf("the save stamped %d, want now", m.SaveDate)
			}
			at, err := mailboxbase.SavedAt(box, "INBOX", m)
			if err != nil || !at.Equal(time.Unix(int64(m.SaveDate), 0).UTC()) {
				t.Fatalf("SavedAt = %v, %v; want the record's %d", at, err, m.SaveDate)
			}

			// The same message read as a record written without a save date.
			bare := *m
			bare.SaveDate = 0
			at, err = mailboxbase.SavedAt(box, "INBOX", &bare)
			switch {
			case err != nil:
				t.Fatalf("SavedAt without a record date: %v", err)
			case tc.fileTime && (at.Equal(received) || time.Since(at) > time.Minute):
				t.Fatalf("SavedAt = %v, want the file's change time, now", at)
			case !tc.fileTime && !at.Equal(received):
				t.Fatalf("SavedAt = %v, want the received date %v", at, received)
			}
		})
	}
}
