package file

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// An append that asks for a uid gets it when it is not below the next one,
// and the next one after it; one below gets the next one. The ask is not
// stored, and an append that asks for nothing goes on from there.
func TestAnAppendTakesTheUIDItAsksFor(t *testing.T) {
	b := openIdx(t.TempDir(), testUser)
	f, err := b.OpenFolder("INBOX", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ want, got uint32 }{{0, 1}, {10, 10}, {0, 11}, {5, 12}, {12, 13}, {mailbox.MaxUID + 1, 14}} {
		m := &mailbox.MessageMeta{Flags: []string{}, WantUID: tc.want}
		if err := b.AllocateAndAppend(f.ID, m); err != nil {
			t.Fatal(err)
		}
		if m.UID != tc.got {
			t.Errorf("asked for %d: got uid %d, want %d", tc.want, m.UID, tc.got)
		}
	}
	msgs, err := b.GetMessages(f.ID, mailbox.SeqSet{{From: 10, To: 10}})
	if err != nil || len(msgs) != 1 || msgs[0].WantUID != 0 {
		t.Errorf("the record of uid 10: %+v, %v; want it stored without the ask", msgs, err)
	}
}
