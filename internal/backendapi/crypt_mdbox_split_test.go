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
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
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
	f.readersRead(noGlobal, "after the split", "INBOX", "A", "B")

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
	f.readersRead(onlyGlobal, "after folder → global", "INBOX", "A", "B")
}

// folderTextUID is message m of folder read through l.
func (f *formsRig) folderTextUID(l *mailcrypt.Layer, name string, m *mailbox.MessageMeta) string {
	f.t.Helper()
	b := f.backend(l).OpenUser(f.info)
	defer b.Close() //nolint:errcheck
	return f.textThrough(b, name, m)
}

// textThrough is message m of folder read through the open store b.
func (f *formsRig) textThrough(b mailbox.UserMailbox, name string, m *mailbox.MessageMeta) string {
	f.t.Helper()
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

// A split stopped as a crash would, then the run again (MAILCRYPT §14.9).
// Window 1, after the new record and before the repoint: the resume gives
// the new record's reference back, so it is purged with the old one. Window
// 2, after the repoint and before the old record's unreference: the resume
// leaves the old record's count alone and reports one. Every folder reads
// after the stop and after the second run.
func TestMdboxSplitStoppedAndResumed(t *testing.T) {
	for _, c := range []struct {
		stage        string
		unreferenced int
		left         int
	}{
		{"placing", 2, 0},
		{"repointed", 0, 1},
	} {
		t.Run(c.stage, func(t *testing.T) {
			f := newFormsRigOn(t, "mdbox", "server")
			g, _ := age.GenerateX25519Identity()
			plain := mailcrypt.New(mailcrypt.Options{Recipients: []age.Recipient{g.Recipient()}})
			saveWith(t, f.backend(plain), f.info, "Subject: shared\r\n\r\ncopied into three folders\r\n")
			shared := f.metas("INBOX")[1]
			f.copyShared(plain, shared, "A")
			f.copyShared(plain, shared, "B")
			folder := f.folderLayer(g)
			ts := f.serverOver(folder)

			stopped := false
			mdbox.TestSplitCrash = func(stage string) bool {
				if stage != c.stage || stopped {
					return false
				}
				stopped = true
				req, _ := http.NewRequestWithContext(context.Background(), http.MethodDelete,
					ts.URL+"/api/backend/crypt/job?user=alice@example.com&kind=reencrypt", nil)
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close() //nolint:errcheck
				}
				return true
			}
			t.Cleanup(func() { mdbox.TestSplitCrash = nil })
			if code, out := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/reencrypt", "", map[string]any{"user": "alice@example.com", "to": "age"}); code != http.StatusAccepted {
				t.Fatalf("reencrypt: %d %s", code, out)
			}
			if v := waitCryptJob(t, ts.URL, "alice@example.com"); !stopped || v.State != "cancelled" {
				t.Fatalf("the stopped run: stopped %v %+v", stopped, v)
			}
			f.allRead(folder, "after the stop")

			v := f.reencrypt(folder)
			if v.Failed != 0 || v.RefcountLeft != c.left {
				t.Fatalf("the second run: %+v", v)
			}
			f.allRead(f.layer("server", true), "after the second run, without the global key")
			un := f.unreferenced(folder)
			if len(un) != c.unreferenced {
				t.Fatalf("records with no reference after the second run: %v, want %d", un, c.unreferenced)
			}
			if c.stage == "repointed" && un[shared.MapUID] {
				t.Fatal("the resume took the old record's reference a second time")
			}
			if code, out := f.apiOver(folder)("/api/backend/mdbox/purge", map[string]any{}); code != http.StatusOK {
				t.Fatalf("purge: %d %s", code, out)
			}
			if un := f.unreferenced(folder); len(un) != 0 {
				t.Fatalf("after purge: %v", un)
			}
			f.allRead(f.layer("server", true), "after purge")
		})
	}
}

// allRead fails unless the shared message reads in INBOX, A and B through l.
func (f *formsRig) allRead(l *mailcrypt.Layer, when string) {
	f.t.Helper()
	for _, name := range []string{"INBOX", "A", "B"} {
		ms := f.metas(name)
		if text := f.folderTextUID(l, name, ms[len(ms)-1]); !strings.Contains(text, "copied into three folders") {
			f.t.Fatalf("%s %s: %q", name, when, text)
		}
	}
}

// A session that opened a folder before the split keeps the record numbers it
// read then: its FETCH after the split, after purge, and with the global key
// gone from the ring still reads the message (MAILCRYPT §14.9).
func TestSessionReadsAcrossASplit(t *testing.T) {
	for _, globalGone := range []bool{false, true} {
		t.Run(map[bool]string{false: "with the global key", true: "without the global key"}[globalGone], func(t *testing.T) {
			f := newFormsRigOn(t, "mdbox", "server")
			g, _ := age.GenerateX25519Identity()
			plain := mailcrypt.New(mailcrypt.Options{Recipients: []age.Recipient{g.Recipient()}})
			saveWith(t, f.backend(plain), f.info, "Subject: shared\r\n\r\ncopied into three folders\r\n")
			shared := f.metas("INBOX")[1]
			f.copyShared(plain, shared, "A")
			folder := f.folderLayer(g)
			sessionLayer := folder
			if globalGone {
				sessionLayer = f.layer("server", true)
			}
			// The session: one box and index handle, and the record it listed.
			b := f.backend(sessionLayer).OpenUser(f.info)
			defer b.Close() //nolint:errcheck
			idx := file.New().OpenUser(f.info)
			defer idx.Close() //nolint:errcheck
			sess := mailboxbaseOpen(b, idx)
			held := f.metas("A")[0]

			read := func(when string) {
				t.Helper()
				rc, err := sess.OpenMessage("A", held)
				if err != nil {
					t.Fatalf("the session's FETCH %s: %v", when, err)
				}
				got, _ := io.ReadAll(rc)
				rc.Close() //nolint:errcheck
				if !strings.Contains(string(got), "copied into three folders") {
					t.Fatalf("the session read %s: %q", when, got)
				}
			}
			if v := f.reencrypt(folder); v.Failed != 0 {
				t.Fatalf("run: %+v", v)
			}
			read("after the split, before purge")
			if code, out := f.apiOver(folder)("/api/backend/mdbox/purge", map[string]any{}); code != http.StatusOK {
				t.Fatalf("purge: %d %s", code, out)
			}
			read("after purge")
		})
	}
}

// copyWithin copies m inside its own folder, as an mdbox COPY does: a new row
// naming the same record, one more reference on it.
func (f *formsRig) copyWithin(l *mailcrypt.Layer, name string, m *mailbox.MessageMeta) {
	f.t.Helper()
	box := f.backend(l).OpenUser(f.info)
	defer box.Close() //nolint:errcheck
	if _, err := box.(interface {
		Copy(string, string, string, uint32) (string, error)
	}).Copy(name, strconv.FormatUint(uint64(m.MapUID), 10), name, 0); err != nil {
		f.t.Fatal(err)
	}
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	folder, err := idx.OpenFolder(name, 0)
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

// A message twice in one folder, both rows naming one record: a split stopped
// after placing its new record, on each uid in turn, then the run again; and
// a copy inside the folder made between the stop and the second run. Every
// row reads after the second run and after purge, and purge leaves no
// record without a reference (MAILCRYPT §14.9, reviewer 2026-12-08).
func TestMdboxSplitStoppedOnEachRowOfOneFolder(t *testing.T) {
	for _, c := range []struct {
		name     string
		stopAt   int // the split, counted from 1, stopped after placing
		copyLate bool
	}{
		{"stop on the first uid", 1, false},
		{"stop on the second uid", 2, false},
		{"stop on the first uid, copy before the second run", 1, true},
		{"stop on the second uid, copy before the second run", 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFormsRigOn(t, "mdbox", "server")
			g, _ := age.GenerateX25519Identity()
			plain := mailcrypt.New(mailcrypt.Options{Recipients: []age.Recipient{g.Recipient()}})
			saveWith(t, f.backend(plain), f.info, "Subject: twice\r\n\r\ntwice in one folder\r\n")
			f.copyWithin(plain, "INBOX", f.metas("INBOX")[1])
			folder := f.folderLayer(g)
			ts := f.serverOver(folder)

			splits := 0
			mdbox.TestSplitCrash = func(stage string) bool {
				if stage != "placing" {
					return false
				}
				splits++
				if splits != c.stopAt {
					return false
				}
				req, _ := http.NewRequestWithContext(context.Background(), http.MethodDelete,
					ts.URL+"/api/backend/crypt/job?user=alice@example.com&kind=reencrypt", nil)
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close() //nolint:errcheck
				}
				return true
			}
			t.Cleanup(func() { mdbox.TestSplitCrash = nil })
			if code, out := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/reencrypt", "", map[string]any{"user": "alice@example.com", "to": "age"}); code != http.StatusAccepted {
				t.Fatalf("reencrypt: %d %s", code, out)
			}
			if v := waitCryptJob(t, ts.URL, "alice@example.com"); v.State != "cancelled" {
				t.Fatalf("the stopped run: %+v", v)
			}
			mdbox.TestSplitCrash = nil
			if c.copyLate {
				ms := f.metas("INBOX")
				f.copyWithin(folder, "INBOX", ms[len(ms)-1])
			}

			readAll := func(l *mailcrypt.Layer, when string) {
				t.Helper()
				for _, m := range f.metas("INBOX")[1:] {
					if got := f.folderTextUID(l, "INBOX", m); !strings.Contains(got, "twice in one folder") {
						t.Fatalf("INBOX uid %d %s: %q", m.UID, when, got)
					}
				}
			}
			readAll(folder, "after the stop")
			if v := f.reencrypt(folder); v.Failed != 0 {
				t.Fatalf("the second run: %+v", v)
			}
			noGlobal := f.layer("server", true)
			readAll(noGlobal, "after the second run")
			if code, out := f.apiOver(folder)("/api/backend/mdbox/purge", map[string]any{}); code != http.StatusOK {
				t.Fatalf("purge: %d %s", code, out)
			}
			readAll(noGlobal, "after purge")
			if un := f.unreferenced(folder); len(un) != 0 {
				t.Fatalf("records with no reference after purge: %v", un)
			}
			rows := map[uint32]bool{}
			for _, m := range f.metas("INBOX")[1:] {
				rows[m.MapUID] = true
			}
			if want := len(f.metas("INBOX")) - 1; len(rows) != want {
				t.Fatalf("%d rows share %d records after the run", want, len(rows))
			}
		})
	}
}
