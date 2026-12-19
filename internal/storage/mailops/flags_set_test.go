package mailops

import (
	"slices"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// SetFlags changes every message given in one transaction and tells the store
// the set each ended with: on maildir the file name carries it.
func TestSetFlagsWritesTheIndexAndTheStore(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := plainRig(t, d)
			box, o := r.open(t, "alice@example.com")
			fillFolder(t, box, o, "INBOX", 3)
			f, err := box.Folder("INBOX", 0)
			if err != nil {
				t.Fatal(err)
			}
			msgs, err := box.Messages(f.ID, mailbox.SeqSet{})
			if err != nil || len(msgs) != 3 {
				t.Fatalf("INBOX: %v %v", msgs, err)
			}
			res, err := o.SetFlags(box, f, msgs[:2], mailbox.FlagsUpdate{Mode: mailbox.FlagsAdd, Flags: []string{`\Flagged`}, Keywords: []string{"$Label1"}})
			if err != nil || len(res) != 2 {
				t.Fatalf("set: %v %v", res, err)
			}
			after, err := box.Messages(f.ID, mailbox.SeqSet{})
			if err != nil {
				t.Fatal(err)
			}
			for i, m := range after {
				want := i < 2
				if got := slices.Contains(m.Flags, `\Flagged`) && slices.Contains(m.Keywords, "$Label1"); got != want {
					t.Errorf("uid %d: flags %v keywords %v, changed %v want %v", m.UID, m.Flags, m.Keywords, got, want)
				}
				if want && m.ModSeq <= msgs[i].ModSeq {
					t.Errorf("uid %d: modseq %d, was %d", m.UID, m.ModSeq, msgs[i].ModSeq)
				}
				if d.name == "maildir" {
					name, err := box.MessagePath("INBOX", m)
					if err != nil {
						t.Fatal(err)
					}
					if got := strings.Contains(name, ":2,F"); got != want {
						t.Errorf("uid %d: name %q, carries \\Flagged %v want %v", m.UID, name, got, want)
					}
				}
			}
		})
	}
}
