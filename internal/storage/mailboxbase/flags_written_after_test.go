package mailboxbase_test

import (
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// onlyWriter is a store whose flag write has no held form: one message at a
// time, the caller's set.
type onlyWriter struct{ mailbox.UserMailbox }

func (o onlyWriter) WriteFlags(folder, filename string, flags, keywords []string) (string, error) {
	return o.UserMailbox.(mailbox.FlagWriter).WriteFlags(folder, filename, flags, keywords)
}

// A store with no held write is written the caller's sets, and the marks go
// in a transaction of their own after it.
func TestFlagsWrittenOnAStoreWithNoHeldForm(t *testing.T) {
	box, f := openBox(t, "u10@example.com")
	const body = "From: a@b\r\nSubject: flags\r\n\r\nbody\r\n"
	uid, err := box.Index().AllocateUID(f.ID)
	if err != nil {
		t.Fatal(err)
	}
	saved, vsize, guid, serr := box.Store().Save("INBOX", strings.NewReader(body), uid, int64(len(body)), nil, nil, [16]byte{})
	if serr != nil {
		t.Fatal(serr)
	}
	m := &mailbox.MessageMeta{UID: uid, Size: uint32(len(body)), VSize: vsize, GUID: guid}
	if err := box.RecordDelivered(f, "INBOX", saved, m); err != nil {
		t.Fatal(err)
	}
	name, err := box.MessagePath("INBOX", m)
	if err != nil {
		t.Fatal(err)
	}
	res := mailboxbase.FlagsWritten(box.Index(), onlyWriter{box.Store()}, f.ID, "INBOX",
		[]mailbox.FlagWrite{{UID: uid, Filename: name, Flags: []string{`\Flagged`}}, {UID: uid + 1}})
	if len(res) != 1 || res[0].Err != nil || !strings.HasSuffix(res[0].Filename, ":2,F") {
		t.Fatalf("results %+v, want the caller's \\Flagged in the name and the unnamed write left out", res)
	}
	msgs, err := box.Index().GetMessages(f.ID, mailbox.SeqSet{{From: uid, To: uid}})
	if err != nil || len(msgs) != 1 || msgs[0].FlagsDirty {
		t.Errorf("the record after a landed write: %+v %v", msgs, err)
	}
	if got := mailboxbase.FlagsWritten(box.Index(), onlyWriter{box.Store()}, f.ID, "INBOX", nil); got != nil {
		t.Errorf("no writes answered %+v", got)
	}
}
