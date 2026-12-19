package mailops

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// CopyIn is IMAP COPY's write: each copy keeps the source's GUID, flags,
// keywords and received date, and under folder keys its stored body is the
// source's payload re-wrapped for the destination, readable there.
func TestCopyInKeepsWhatTheMessageCarries(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			rig := newKeyedRig(t, d)
			box, o := rig.open(t, "owner@example.com")
			if err := o.CreateFolder(box, "Work", "Work"); err != nil {
				t.Fatal(err)
			}
			body := "Subject: s\r\nMessage-ID: <c@x>\r\n\r\n" + strings.Repeat("line\r\n", 50)
			received := time.Date(2024, 3, 1, 9, 30, 0, 0, time.UTC)
			src, err := o.Save(box, "INBOX", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body)),
				Flags: []string{`\Seen`}, Keywords: []string{"$Label1"}, Received: received})
			if err != nil {
				t.Fatal(err)
			}
			dst, err := box.Folder("Work", 0)
			if err != nil {
				t.Fatal(err)
			}
			done, err := o.CopyIn(CopyRequest{Src: box, Dst: box, SrcName: "INBOX", DstName: "Work", DstFolder: dst,
				Msgs: []*mailbox.MessageMeta{src.Meta}, Read: func(m *mailbox.MessageMeta) (io.ReadCloser, error) {
					return box.OpenMessage("INBOX", m)
				}})
			if err != nil || len(done) != 1 {
				t.Fatalf("copy: %v %v", done, err)
			}
			c := done[0].Saved.Meta
			if c.GUID != src.Meta.GUID || !c.InternalDate.Equal(received) ||
				!slices.Contains(c.Flags, `\Seen`) || !slices.Contains(c.Keywords, "$Label1") {
				t.Errorf("copy carries guid %x date %v flags %v keywords %v; source guid %x", c.GUID, c.InternalDate, c.Flags, c.Keywords, src.Meta.GUID)
			}
			if got := readBack(t, box, "Work", c); got != body {
				t.Errorf("the copy reads %q", got)
			}
			if !bytes.Equal(payload(t, stored(t, box, "Work", c)), payload(t, stored(t, box, "INBOX", src.Meta))) {
				t.Error("the copy's stored payload is not the source's: it was sealed again, not re-wrapped")
			}
		})
	}
}

// A body that cannot be read stops the copy there, named as that message's
// read, with what landed before it answered.
func TestCopyInStopsAtABodyItCannotRead(t *testing.T) {
	r := plainRig(t, keyedDrivers[0])
	box, o := r.open(t, "alice@example.com")
	fillFolder(t, box, o, "INBOX", 3)
	if err := o.CreateFolder(box, "Work", "Work"); err != nil {
		t.Fatal(err)
	}
	src, err := box.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := box.Messages(src.ID, mailbox.SeqSet{})
	if err != nil || len(msgs) != 3 {
		t.Fatalf("INBOX: %v %v", msgs, err)
	}
	dst, err := box.Folder("Work", 0)
	if err != nil {
		t.Fatal(err)
	}
	gone := errors.New("injected")
	done, err := o.CopyIn(CopyRequest{Src: box, Dst: box, SrcName: "INBOX", DstName: "Work", DstFolder: dst, Msgs: msgs,
		Read: func(m *mailbox.MessageMeta) (io.ReadCloser, error) {
			if m.UID == msgs[1].UID {
				return nil, gone
			}
			return box.OpenMessage("INBOX", m)
		}})
	var re *ReadError
	if !errors.As(err, &re) || re.Msg.UID != msgs[1].UID || !errors.Is(err, gone) {
		t.Fatalf("err %v, want the second message's read", err)
	}
	if len(done) != 1 || done[0].Src.UID != msgs[0].UID {
		t.Fatalf("landed %v, want the first message only", done)
	}
	if got, _ := box.Messages(dst.ID, mailbox.SeqSet{}); len(got) != 1 {
		t.Errorf("Work holds %d", len(got))
	}
}
