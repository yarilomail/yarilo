package jmap

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// deliverTo is deliver into folder, made when it is not there.
func (ts *threadedServer) deliverTo(t *testing.T, folder, raw string) string {
	t.Helper()
	if folder == "INBOX" {
		return ts.deliver(t, raw)
	}
	if ok, _ := ts.box.FolderExists(folder); !ok {
		if err := ts.box.Create(folder); err != nil {
			t.Fatal(err)
		}
	}
	ts.uid++
	name, vsize, guid, err := ts.box.Save(folder, strings.NewReader(raw), ts.uid, int64(len(raw)), nil, nil, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	f, err := ts.idx.OpenFolder(folder, 0)
	if err != nil {
		t.Fatal(err)
	}
	meta := &mailbox.MessageMeta{UID: ts.uid, Size: uint32(len(raw)), VSize: vsize, GUID: guid, InternalDate: time.Now()}
	if err := mailboxbase.NameSaved(ts.box, folder, name, meta); err != nil {
		t.Fatal(err)
	}
	meta.GUID = guid
	if err := ts.idx.AppendMessage(f.ID, meta); err != nil {
		t.Fatal(err)
	}
	id := mailbox.FormatObjectID(guid)
	if _, err := ts.rec.Record(testUser, ts.path, id, []byte(raw)); err != nil {
		t.Fatal(err)
	}
	return id
}

func (ts *threadedServer) threadGet(t *testing.T, id string) (emailIDs []string, notFound bool) {
	t.Helper()
	p := ts.call(t, "Thread/get", fmt.Sprintf(`{"accountId":%q,"ids":[%q]}`, testAccount, id))
	for _, nf := range idList(t, p, "notFound") {
		if nf == id {
			return nil, true
		}
	}
	list, _ := p["list"].([]any)
	if len(list) != 1 {
		t.Fatalf("Thread/get %s: %v", id, p)
	}
	th, _ := list[0].(map[string]any)
	for _, e := range th["emailIds"].([]any) {
		emailIDs = append(emailIDs, e.(string))
	}
	return emailIDs, false
}

func (ts *threadedServer) destroy(t *testing.T, ids ...string) {
	t.Helper()
	p := ts.call(t, "Email/set", fmt.Sprintf(`{"accountId":%q,"destroy":["%s"]}`, testAccount, strings.Join(ids, `","`)))
	if got := idList(t, p, "destroyed"); len(got) != len(ids) {
		t.Fatalf("Email/set destroy: %v", p)
	}
}

// Two messages in a conversation, one expunged: Thread/get lists the other;
// both expunged: notFound (#2839, RFC 8621 §3).
func TestThreadGetAfterExpunges(t *testing.T) {
	ts := newThreadedServer(t)
	a := ts.deliver(t, "Message-ID: <a@x>\r\nSubject: One\r\n\r\nbody\r\n")
	b := ts.deliver(t, "Message-ID: <b@x>\r\nIn-Reply-To: <a@x>\r\nSubject: Re: One\r\n\r\nbody\r\n")
	if got, _ := ts.threadGet(t, a); len(got) != 2 {
		t.Fatalf("before: %v", got)
	}
	ts.destroy(t, b)
	if got, nf := ts.threadGet(t, a); nf || len(got) != 1 || got[0] != a {
		t.Fatalf("one of two expunged: %v (notFound %v), want [%s]", got, nf, a)
	}
	ts.destroy(t, a)
	if got, nf := ts.threadGet(t, a); !nf {
		t.Fatalf("both expunged: %v, want notFound", got)
	}
}

// The same when the folder holding the conversation is deleted (#2839).
func TestThreadGetAfterTheFolderIsDeleted(t *testing.T) {
	ts := newThreadedServer(t)
	a := ts.deliverTo(t, "Box", "Message-ID: <a@x>\r\nSubject: One\r\n\r\nbody\r\n")
	ts.deliverTo(t, "Box", "Message-ID: <b@x>\r\nIn-Reply-To: <a@x>\r\nSubject: Re: One\r\n\r\nbody\r\n")
	if got, _ := ts.threadGet(t, a); len(got) != 2 {
		t.Fatalf("before: %v", got)
	}
	id := mailboxIDs(t, ts.srv)["Box"]
	out := mailboxSetCall(t, ts.srv, fmt.Sprintf(`{"accountId":%q,"destroy":[%q],"onDestroyRemoveEmails":true}`, testAccount, id))
	if d, _ := out["destroyed"].([]any); len(d) != 1 {
		t.Fatalf("Mailbox/set destroy: %v", out)
	}
	if got, nf := ts.threadGet(t, a); !nf {
		t.Fatalf("after the folder went: %v, want notFound", got)
	}
}

// Thread/changes reports the conversation that lost a message as updated,
// and destroyed once its last message went (#2839).
func TestThreadChangesAfterExpunges(t *testing.T) {
	ts := newThreadedServer(t)
	a := ts.deliver(t, "Message-ID: <a@x>\r\nSubject: One\r\n\r\nbody\r\n")
	b := ts.deliver(t, "Message-ID: <b@x>\r\nIn-Reply-To: <a@x>\r\nSubject: Re: One\r\n\r\nbody\r\n")
	since := threadStateOf(t, ts)
	ts.destroy(t, b)
	p := ts.call(t, "Thread/changes", fmt.Sprintf(`{"accountId":%q,"sinceState":%q}`, testAccount, since))
	if got := idList(t, p, "updated"); len(got) != 1 || got[0] != a || len(idList(t, p, "destroyed")) != 0 {
		t.Fatalf("one of two expunged: %v, want %s updated", p, a)
	}
	since, _ = p["newState"].(string)
	ts.destroy(t, a)
	p = ts.call(t, "Thread/changes", fmt.Sprintf(`{"accountId":%q,"sinceState":%q}`, testAccount, since))
	if got := idList(t, p, "destroyed"); len(got) != 1 || got[0] != a || len(idList(t, p, "updated")) != 0 {
		t.Fatalf("the last expunged: %v, want %s destroyed", p, a)
	}
}

// An expunge whose X never reached the sidecar, a crash between the two, is
// taken out by the next Thread/get, which writes the X (#2839).
func TestThreadGetRecoversAMemberWithNoCopy(t *testing.T) {
	ts := newThreadedServer(t)
	a := ts.deliver(t, "Message-ID: <a@x>\r\nSubject: One\r\n\r\nbody\r\n")
	b := ts.deliver(t, "Message-ID: <b@x>\r\nIn-Reply-To: <a@x>\r\nSubject: Re: One\r\n\r\nbody\r\n")
	box := mailboxbase.Open(ts.box, ts.idx)
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{})
	if err != nil {
		t.Fatal(err)
	}
	var doomed []*mailbox.MessageMeta
	for _, m := range msgs {
		if mailbox.FormatObjectID(m.GUID) == b {
			doomed = append(doomed, m)
		}
	}
	// The store's expunge alone, as a crash after it leaves things.
	if _, _, err := box.ExpungeMarked(f, "INBOX", doomed); err != nil || len(doomed) != 1 {
		t.Fatalf("expunge %d: %v", len(doomed), err)
	}
	if got, _ := ts.threadGet(t, a); len(got) != 1 || got[0] != a {
		t.Fatalf("the read after the crash: %v, want [%s]", got, a)
	}
	raw, _ := os.ReadFile(ts.path)
	if !strings.Contains(string(raw), "X\t"+b+"\t") {
		t.Fatalf("the read wrote no X:\n%s", raw)
	}
}
