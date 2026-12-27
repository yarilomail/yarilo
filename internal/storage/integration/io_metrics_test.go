package integration_test

import (
	"io"
	"strings"
	"testing"

	indexfile "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxmetrics"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type ioSnap struct {
	bytes float64
	obs   uint64
}

func ioNow(driver string) map[string]ioSnap {
	got := map[string]ioSnap{}
	for _, op := range []string{mailboxmetrics.OpBodyRead, mailboxmetrics.OpMessageWrite, mailboxmetrics.OpFsync, mailboxmetrics.OpIndexJournal} {
		b, o := mailboxmetrics.IOCount(driver, op)
		got[op] = ioSnap{b, o}
	}
	return got
}

// A message written and read back is in the storage metrics of its driver:
// the bytes read are its size, the bytes written at least its size (an mdbox
// or sdbox record adds its header and trailer), and every operation has an
// observation (#3038).
func TestAWriteAndAReadAreInTheStorageMetrics(t *testing.T) {
	for _, tc := range []struct {
		driver string
		open   func(*mailbox.UserInfo) mailbox.UserMailbox
		framed bool // the record holds more than the message
	}{
		{"maildir", func(i *mailbox.UserInfo) mailbox.UserMailbox { return maildir.New().OpenUser(i) }, false},
		{"sdbox", func(i *mailbox.UserInfo) mailbox.UserMailbox { return dboxv2.New().OpenUser(i) }, true},
		{"mdbox", func(i *mailbox.UserInfo) mailbox.UserMailbox { return mdbox.New().OpenUser(i) }, true},
	} {
		t.Run(tc.driver, func(t *testing.T) {
			info := &mailbox.UserInfo{Username: "u1@example.com", Home: t.TempDir(), Driver: tc.driver}
			box := tc.open(info)
			defer box.Close() //nolint:errcheck
			if err := box.Init(); err != nil {
				t.Fatal(err)
			}
			idx := indexfile.New().OpenUser(info)
			defer idx.Close() //nolint:errcheck
			f, err := idx.OpenFolder("INBOX", 1)
			if err != nil {
				t.Fatal(err)
			}
			if got := mailbox.DriverNameOf(box); got != tc.driver {
				t.Fatalf("the box is %q", got)
			}
			before := ioNow(tc.driver)

			body := "From: a@b\r\nSubject: io\r\n\r\n" + strings.Repeat(tc.driver+" body\r\n", 50)
			saved, vsize, guid, err := box.Save("INBOX", strings.NewReader(body), 0, int64(len(body)), nil, nil, [16]byte{})
			if err != nil {
				t.Fatal(err)
			}
			m := &mailbox.MessageMeta{Size: uint32(len(body)), VSize: vsize, GUID: guid}
			if err := mailboxbase.RecordSaved(idx, box, f.ID, "INBOX", saved, m); err != nil {
				t.Fatal(err)
			}
			// The body keeps what the driver's body offers: FETCH reads a
			// RangeReader through ReadAt, and a SizeReader for its size.
			raw, err := mailbox.Driver(box).(mailbox.UIDAddressable).OpenRecord("INBOX", m)
			if err != nil {
				t.Fatal(err)
			}
			_, rawRanged := raw.(mailbox.RangeReader)
			_, rawSized := raw.(mailbox.SizeReader)
			raw.Close() //nolint:errcheck
			rc, err := mailboxbase.OpenMessage(box, "INBOX", m)
			if err != nil {
				t.Fatal(err)
			}
			rr, ranged := rc.(mailbox.RangeReader)
			_, sized := rc.(mailbox.SizeReader)
			if ranged != rawRanged || sized != rawSized {
				t.Fatalf("OpenMessage body: RangeReader %v, SizeReader %v; the driver's body: %v, %v", ranged, sized, rawRanged, rawSized)
			}
			var got []byte
			if ranged {
				got = make([]byte, rr.Size())
				_, err = rr.ReadAt(got, 0)
				if err == io.EOF {
					err = nil
				}
			} else {
				got, err = io.ReadAll(rc)
			}
			rc.Close() //nolint:errcheck
			if err != nil || string(got) != body {
				t.Fatalf("read back %q, %v (ranged %v)", got, err, ranged)
			}

			after := ioNow(tc.driver)
			n := float64(len(body))
			if d := after[mailboxmetrics.OpBodyRead].bytes - before[mailboxmetrics.OpBodyRead].bytes; d != n {
				t.Errorf("body_read bytes grew by %v, want %v", d, n)
			}
			w := after[mailboxmetrics.OpMessageWrite].bytes - before[mailboxmetrics.OpMessageWrite].bytes
			if (!tc.framed && w != n) || (tc.framed && w <= n) {
				t.Errorf("message_write bytes grew by %v for a message of %v (framed %v)", w, n, tc.framed)
			}
			if d := after[mailboxmetrics.OpIndexJournal].bytes - before[mailboxmetrics.OpIndexJournal].bytes; d <= 0 {
				t.Errorf("index_journal_write bytes grew by %v", d)
			}
			for op, a := range after {
				if a.obs <= before[op].obs {
					t.Errorf("%s has no new observation (%d before, %d after)", op, before[op].obs, a.obs)
				}
			}
		})
	}
}
