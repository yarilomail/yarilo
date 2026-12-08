package backendapi

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// folderLayer is the rig's store under keys: folder, user_key: server, whose
// layer also holds the global identity g: mail sealed before the move.
func (f *formsRig) folderLayer(g *age.X25519Identity) *mailcrypt.Layer {
	return mailcrypt.New(mailcrypt.Options{Identities: []age.Identity{g},
		Ring: mailcrypt.NewRing(mailcrypt.RingOptions{KeyType: keyfile.X25519, UserKey: "server",
			ServerRecipient: f.server.Recipient(), ServerIdentities: []age.Identity{f.server}})})
}

// reencrypt runs the re-encryption job through l and returns it as it ended.
func (f *formsRig) reencrypt(l *mailcrypt.Layer) cryptJobView {
	f.t.Helper()
	ts := f.serverOver(l)
	if code, out := doJSON(f.t, ts, http.MethodPost, "/api/backend/crypt/reencrypt", "",
		map[string]any{"user": "alice@example.com", "to": "age"}); code != http.StatusAccepted {
		f.t.Fatalf("reencrypt: %d %s", code, out)
	}
	return pollCryptJob(f.t, ts.URL, "alice@example.com")
}

// payload is a stored age body past its header: what a header re-wrap keeps.
func payload(t *testing.T, raw []byte) []byte {
	t.Helper()
	i := bytes.Index(raw, []byte("\n---"))
	j := bytes.IndexByte(raw[i+1:], '\n')
	if i < 0 || j < 0 {
		t.Fatalf("no age header in %q", raw[:min(len(raw), 40)])
	}
	return raw[i+1+j+1:]
}

// The directions of MAILCRYPT §14.9 on the record drivers: under keys: folder
// a message sealed to the global key and one sealed to an older folder key
// both go to the folder's active key; after the switch to keys: global both
// go to the global key. Each is a header re-wrap, the payload kept; the mail
// reads after each, and the old folder key drops once nothing is sealed to
// it.
func TestReencryptDirectionsOnRecordDrivers(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox"} {
		t.Run(driver, func(t *testing.T) { testReencryptDirections(t, driver) })
	}
}

func testReencryptDirections(t *testing.T, driver string) {
	f := newFormsRigOn(t, driver, "server")
	g, _ := age.GenerateX25519Identity()
	saveWith(t, f.backend(mailcrypt.New(mailcrypt.Options{Recipients: []age.Recipient{g.Recipient()}})), f.info,
		"Subject: global\r\n\r\nsealed to the global key\r\n")
	saveIn(t, f.backend(mailcrypt.New(mailcrypt.Options{Recipients: []age.Recipient{g.Recipient()}})), f.info, "Work",
		"Subject: work\r\n\r\nin a folder with no key yet\r\n")
	folder := f.folderLayer(g)
	do := f.apiOver(folder)
	_, old := f.folderKeys()
	if code, out := do("/api/backend/crypt/folder-key/generate", map[string]any{"folders": []string{"INBOX"}}); code != http.StatusOK {
		t.Fatalf("generate: %d %s", code, out)
	}
	_, before := f.bodies(folder, "")

	// global → folder and key → active.
	if v := f.reencrypt(folder); v.Rewritten != 3 || v.Failed != 0 {
		t.Fatalf("to the folder's active key: %+v", v)
	}
	if text := f.folderText(f.layer("server", true), "Work"); !strings.Contains(text, "no key yet") {
		t.Fatalf("Work, given its first key by the run, without the global key: %q", text)
	}
	f.readersRead(f.layer("server", true), "after the move to folder keys", "INBOX", "Work")
	text, after := f.bodies(f.layer("server", true), "")
	if len(text) != 2 || !strings.Contains(text[0], "sealed before the form") || !strings.Contains(text[1], "sealed to the global key") {
		t.Fatalf("after the move to the active key, without the global key: %q", text)
	}
	for i := range after {
		if !bytes.Equal(payload(t, before[i]), payload(t, after[i])) {
			t.Fatalf("message %d: the payload was re-encrypted, not re-wrapped", i+1)
		}
	}
	if code, out := do("/api/backend/crypt/folder-key/drop", map[string]any{"folders": []string{"INBOX"}, "key": old, "confirm": true}); code != http.StatusOK {
		t.Fatalf("the old key after the run: %d %s", code, out)
	}
	if v := f.reencrypt(folder); v.Rewritten != 0 {
		t.Fatalf("a second run rewrote %d", v.Rewritten)
	}

	// folder → global.
	global := f.globalLayer(g, "server", true)
	if v := f.reencrypt(global); v.Rewritten != 3 || v.Failed != 0 {
		t.Fatalf("to the global key: %+v", v)
	}
	text, last := f.bodies(f.globalLayer(g, "server", false), "")
	if len(text) != 2 || !strings.Contains(text[0], "sealed before the form") || !strings.Contains(text[1], "sealed to the global key") {
		t.Fatalf("after the move to the global key, without folder keys: %q", text)
	}
	for i := range last {
		if !bytes.Equal(payload(t, after[i]), payload(t, last[i])) {
			t.Fatalf("message %d: the payload was re-encrypted on the way to the global key", i+1)
		}
	}
	f.readersRead(f.globalLayer(g, "server", false), "after folder → global", "INBOX", "Work")
}

// folderText is the first message of folder read through l.
func (f *formsRig) folderText(l *mailcrypt.Layer, name string) string {
	f.t.Helper()
	b := f.backend(l).OpenUser(f.info)
	defer b.Close() //nolint:errcheck
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	folder, err := idx.OpenFolder(name, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	msgs, _ := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if len(msgs) == 0 {
		return ""
	}
	rc, err := mailboxbaseOpen(b, idx).OpenMessage(name, msgs[0])
	if err != nil {
		return "error: " + err.Error()
	}
	defer rc.Close() //nolint:errcheck
	got, _ := io.ReadAll(rc)
	return string(got)
}

// readerText is message m of alice's folder as bob, a reader the ACL names,
// reads it through l: his handle on her store carries him as the accessor.
func (f *formsRig) readerText(l *mailcrypt.Layer, name string, m *mailbox.MessageMeta) string {
	f.t.Helper()
	b := f.backend(l).OpenUser(f.info)
	defer b.Close() //nolint:errcheck
	mailbox.Driver(b).(interface{ SetCryptAccessor(*mailcrypt.Accessor) }).SetCryptAccessor(
		&mailcrypt.Accessor{User: "bob@example.com", Root: f.t.TempDir()})
	return f.textThrough(b, name, m)
}

// readersRead fails unless bob reads every message of folders through l.
func (f *formsRig) readersRead(l *mailcrypt.Layer, want string, folders ...string) {
	f.t.Helper()
	for _, name := range folders {
		for _, m := range f.metas(name) {
			if got := f.readerText(l, name, m); strings.HasPrefix(got, "error:") || !strings.Contains(got, "\r\n\r\n") {
				f.t.Fatalf("bob reads %s uid %d %s: %q", name, m.UID, want, got)
			}
		}
	}
}
