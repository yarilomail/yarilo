package backendapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
)

// folderKeys are INBOX's key ids and the active one, from the key file.
func (f *formsRig) folderKeys() (ids []string, active string) {
	f.t.Helper()
	k, err := keyfile.ReadFolder(f.inboxDir())
	if err != nil || k == nil {
		f.t.Fatalf("INBOX key file: %v", err)
	}
	for _, key := range k.Keys {
		ids = append(ids, key.ID)
	}
	return ids, k.Active
}

// folder-key drop (MAILCRYPT §14.9): the active key and an unknown one are
// refused; an old key a message is still sealed to is refused with the count,
// counted by the command itself; on mdbox an expunged record not yet purged
// still counts; once the message is gone the key goes, and the active key is
// the folder's only one.
func TestFolderKeyDropCountsWhatIsSealedToTheKey(t *testing.T) {
	for _, driver := range []string{"maildir", "mdbox"} {
		t.Run(driver, func(t *testing.T) { testFolderKeyDrop(t, driver) })
	}
}

func testFolderKeyDrop(t *testing.T, driver string) {
	f := newFormsRigOn(t, driver, "server")
	do := f.apiIn("server", true)
	ids, old := f.folderKeys()
	if len(ids) != 1 {
		t.Fatalf("INBOX keys %v, want one", ids)
	}
	if code, out := do("/api/backend/crypt/folder-key/generate", map[string]any{"folders": []string{"INBOX"}}); code != http.StatusOK {
		t.Fatalf("generate: %d %s", code, out)
	}
	_, active := f.folderKeys()
	drop := func(key string, extra map[string]any) (int, string) {
		body := map[string]any{"folders": []string{"INBOX"}, "key": key, "confirm": true}
		for k, v := range extra {
			body[k] = v
		}
		return do("/api/backend/crypt/folder-key/drop", body)
	}

	if code, out := do("/api/backend/crypt/folder-key/drop", map[string]any{"folders": []string{"INBOX"}, "key": old}); code != http.StatusBadRequest ||
		!strings.Contains(out, "confirm") {
		t.Fatalf("drop without confirm: %d %s", code, out)
	}
	if code, out := drop(active, nil); code != http.StatusConflict || !strings.Contains(out, "active key") {
		t.Fatalf("drop of the active key: %d %s", code, out)
	}
	if code, out := drop("nosuchkey", nil); code != http.StatusNotFound {
		t.Fatalf("drop of an unknown key: %d %s", code, out)
	}
	if code, out := drop(old, nil); code != http.StatusConflict || !strings.Contains(out, "messages are sealed to this key: 1") {
		t.Fatalf("drop of a key a message is sealed to: %d %s", code, out)
	}
	if ids, _ := f.folderKeys(); len(ids) != 2 {
		t.Fatalf("a refused drop changed the keys: %v", ids)
	}

	idx := file.New().OpenUser(f.info)
	inbox, _ := idx.OpenFolder("INBOX", 0)
	if err := idx.UpdateFlags(inbox.ID, 1, []string{`\Deleted`}, nil); err != nil {
		t.Fatal(err)
	}
	idx.Close() //nolint:errcheck
	if code, out := do("/api/backend/folder/expunge", map[string]any{"folder": "INBOX", "uids": []uint32{1}}); code != http.StatusOK || !strings.Contains(out, `"count":1`) {
		t.Fatalf("expunge: %d %s", code, out)
	}
	if driver == "mdbox" {
		if code, out := drop(old, nil); code != http.StatusConflict || !strings.Contains(out, "sealed to this key: 1") {
			t.Fatalf("drop with an expunged record not yet purged: %d %s", code, out)
		}
		if code, out := do("/api/backend/mdbox/purge", map[string]any{}); code != http.StatusOK {
			t.Fatalf("purge: %d %s", code, out)
		}
	}
	code, out := drop(old, nil)
	if code != http.StatusOK {
		t.Fatalf("drop once nothing is sealed to the key: %d %s", code, out)
	}
	var got struct {
		Dropped string `json:"dropped"`
	}
	if json.Unmarshal([]byte(out), &got) != nil || got.Dropped != old {
		t.Fatalf("drop answer %s", out)
	}
	if ids, a := f.folderKeys(); len(ids) != 1 || ids[0] != active || a != active {
		t.Fatalf("after the drop INBOX has %v active %s, want only %s", ids, a, active)
	}
}

// Under a password key the drop opens the old key with the owner's password,
// as an export does: none is 409, a wrong one 403.
func TestFolderKeyDropUnderAPasswordKey(t *testing.T) {
	f := newFormsRig(t, "password")
	do := f.apiIn("password", false)
	_, old := f.folderKeys()
	if code, out := do("/api/backend/crypt/folder-key/generate", map[string]any{"folders": []string{"INBOX"}}); code != http.StatusOK {
		t.Fatalf("generate: %d %s", code, out)
	}
	body := func(pw string) map[string]any {
		b := map[string]any{"folders": []string{"INBOX"}, "key": old, "confirm": true}
		if pw != "" {
			b["password"] = pw
		}
		return b
	}
	if code, out := do("/api/backend/crypt/folder-key/drop", body("")); code != http.StatusConflict || !strings.Contains(out, "send the owner's password") {
		t.Fatalf("drop without the password: %d %s", code, out)
	}
	if code, out := do("/api/backend/crypt/folder-key/drop", body("wrong")); code != http.StatusForbidden {
		t.Fatalf("drop with a wrong password: %d %s", code, out)
	}
	if code, out := do("/api/backend/crypt/folder-key/drop", body("pw")); code != http.StatusConflict || !strings.Contains(out, "sealed to this key: 1") {
		t.Fatalf("drop with the password, a message sealed to the key: %d %s", code, out)
	}
}
