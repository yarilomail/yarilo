package backendapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// metas are folder's index records.
func (f *formsRig) metas(name string) []*mailbox.MessageMeta {
	f.t.Helper()
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	folder, err := idx.OpenFolder(name, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	msgs, err := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		f.t.Fatal(err)
	}
	return msgs
}

// copyShared copies m from INBOX into dst the way an mdbox COPY under keys:
// global does: dst names the same record, one more reference on it.
func (f *formsRig) copyShared(l *mailcrypt.Layer, m *mailbox.MessageMeta, dst string) {
	f.t.Helper()
	box := f.backend(l).OpenUser(f.info)
	defer box.Close() //nolint:errcheck
	if err := box.Create(dst); err != nil {
		f.t.Fatal(err)
	}
	name := strconv.FormatUint(uint64(m.MapUID), 10)
	if _, err := box.(interface {
		Copy(string, string, string, uint32) (string, error)
	}).Copy("INBOX", name, dst, 0); err != nil {
		f.t.Fatal(err)
	}
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	folder, err := idx.OpenFolder(dst, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	uid, err := idx.AllocateUID(folder.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	c := *m
	c.UID = uid
	if err := idx.AppendMessage(folder.ID, &c); err != nil {
		f.t.Fatal(err)
	}
}

// mdbox under folder keys (MAILCRYPT §14.9): a message sealed to the global
// key and copied into three folders before the move gets a record per folder,
// each sealed to that folder's key with the payload kept; a run stopped after
// the first folder leaves all three readable and a second run finishes; a
// record with no reference whose folder is gone is left and counted. Then
// folder → global takes every record to the global key.
func TestReencryptSplitsMdboxRecordsPerFolder(t *testing.T) {
	f := newFormsRigOn(t, "mdbox", "server")
	g, _ := age.GenerateX25519Identity()
	plain := mailcrypt.New(mailcrypt.Options{Recipients: []age.Recipient{g.Recipient()}})
	saveWith(t, f.backend(plain), f.info, "Subject: shared\r\n\r\ncopied into three folders\r\n")
	shared := f.metas("INBOX")[1]
	f.copyShared(plain, shared, "A")
	f.copyShared(plain, shared, "B")
	saveIn(t, f.backend(plain), f.info, "Gone", "Subject: gone\r\n\r\nin a folder deleted later\r\n")
	folder := f.folderLayer(g)
	do := f.apiOver(folder)
	gone := f.metas("Gone")[0]
	idx := file.New().OpenUser(f.info)
	goneF, _ := idx.OpenFolder("Gone", 0)
	if err := idx.UpdateFlags(goneF.ID, gone.UID, []string{`\Deleted`}, nil); err != nil {
		t.Fatal(err)
	}
	idx.Close() //nolint:errcheck
	if code, out := do("/api/backend/folder/expunge", map[string]any{"folder": "Gone", "uids": []uint32{gone.UID}}); code != http.StatusOK {
		t.Fatalf("expunge: %d %s", code, out)
	}
	box := f.backend(folder).OpenUser(f.info)
	if err := box.Delete("Gone"); err != nil {
		t.Fatal(err)
	}
	box.Close() //nolint:errcheck
	_, before := f.bodies(f.folderLayer(g), "")

	// A run stopped once A is done: B, not reached, still reads its old record.
	ts := f.serverOver(folder)
	testBeforeCryptRead = func(folder string, _ *mailbox.MessageMeta) {
		if folder == "B" {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodDelete,
				ts.URL+"/api/backend/crypt/job?user=alice@example.com&kind=reencrypt", nil)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close() //nolint:errcheck
			}
		}
	}
	t.Cleanup(func() { testBeforeCryptRead = nil })
	if code, out := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/reencrypt", "", map[string]any{"user": "alice@example.com", "to": "age"}); code != http.StatusAccepted {
		t.Fatalf("reencrypt: %d %s", code, out)
	}
	v := waitCryptJob(t, ts.URL, "alice@example.com")
	testBeforeCryptRead = nil
	if v.State != "cancelled" {
		t.Fatalf("the stopped run: %+v", v)
	}
	for _, name := range []string{"INBOX", "A", "B"} {
		if text := f.folderTextUID(folder, name, f.metas(name)[len(f.metas(name))-1]); !strings.Contains(text, "copied into three folders") {
			t.Fatalf("%s after a run stopped part way: %q", name, text)
		}
	}

	run := f.reencrypt(folder)
	if run.Failed != 0 || run.LeftNoFolder != 1 {
		t.Fatalf("the second run: %+v", run)
	}
	keys := map[uint32]bool{}
	noGlobal := f.layer("server", true)
	for _, name := range []string{"INBOX", "A", "B"} {
		m := f.metas(name)[len(f.metas(name))-1]
		keys[m.MapUID] = true
		if text := f.folderTextUID(noGlobal, name, m); !strings.Contains(text, "copied into three folders") {
			t.Fatalf("%s after the run, without the global key: %q", name, text)
		}
		raw := f.raw(noGlobal, name, m)
		if c := stanzas(t, raw); c != 1 {
			t.Fatalf("%s's record has %d stanzas", name, c)
		}
		if !bytesEqual(payload(t, before[1]), payload(t, raw)) {
			t.Fatalf("%s: the payload was re-encrypted, not re-wrapped", name)
		}
	}
	if len(keys) != 3 {
		t.Fatalf("the three folders share records: %v", keys)
	}
	if !f.unreferenced(folder)[shared.MapUID] {
		t.Fatalf("the shared record keeps a reference after every folder moved off it")
	}
	if v := f.reencrypt(folder); v.Rewritten != 0 || v.Failed != 0 {
		t.Fatalf("a third run: %+v", v)
	}

	// folder → global.
	if v := f.reencrypt(f.globalLayer(g, "server", true)); v.Failed != 0 {
		t.Fatalf("to the global key: %+v", v)
	}
	onlyGlobal := f.globalLayer(g, "server", false)
	for _, name := range []string{"INBOX", "A", "B"} {
		m := f.metas(name)[len(f.metas(name))-1]
		if text := f.folderTextUID(onlyGlobal, name, m); !strings.Contains(text, "copied into three folders") {
			t.Fatalf("%s after folder → global, without folder keys: %q", name, text)
		}
	}
	if text := f.folderTextUID(onlyGlobal, "INBOX", f.metas("INBOX")[0]); !strings.Contains(text, "sealed before the form") {
		t.Fatalf("INBOX's own message after folder → global: %q", text)
	}
}

// folderTextUID is message m of folder read through l.
func (f *formsRig) folderTextUID(l *mailcrypt.Layer, name string, m *mailbox.MessageMeta) string {
	f.t.Helper()
	b := f.backend(l).OpenUser(f.info)
	defer b.Close() //nolint:errcheck
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	rc, err := mailboxbaseOpen(b, idx).OpenMessage(name, m)
	if err != nil {
		return "error: " + err.Error()
	}
	defer rc.Close() //nolint:errcheck
	got, _ := io.ReadAll(rc)
	return string(got)
}

// raw is message m of folder as stored.
func (f *formsRig) raw(l *mailcrypt.Layer, name string, m *mailbox.MessageMeta) []byte {
	f.t.Helper()
	b := f.backend(l).OpenUser(f.info)
	defer b.Close() //nolint:errcheck
	r, err := b.(interface {
		SealedRecord(string, *mailbox.MessageMeta) ([]byte, error)
	}).SealedRecord(name, m)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// stanzas counts an age body's recipient stanzas.
func stanzas(t *testing.T, raw []byte) int {
	t.Helper()
	hdr, err := age.ExtractHeader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	c := &stanzaCounter{}
	_, _ = age.DecryptHeader(hdr, c)
	return c.n
}

func bytesEqual(a, b []byte) bool { return bytes.Equal(a, b) }

// unreferenced are the store's records no folder refers to.
func (f *formsRig) unreferenced(l *mailcrypt.Layer) map[uint32]bool {
	f.t.Helper()
	b := f.backend(l).OpenUser(f.info)
	defer b.Close() //nolint:errcheck
	out := map[uint32]bool{}
	if err := b.(mailbox.UnreferencedRawReader).RawUnreferenced(func(k uint32, _ mailbox.RawBody) error {
		out[k] = true
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
	return out
}
