package msgcache

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/preview"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailindex"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// previewStore is a folder a reference install wrote after caching the
// preview of the 21 messages in ../preview/testdata/reference
// (../preview/testdata/reference-store/README.md).
const previewStore = "../preview/testdata/reference-store"

// The preview records a reference server cached are read by our index code
// and are, version byte included, the text our generator makes for the same
// messages. One message gives one preview whichever server cached it.
func TestTheReferencesCachedPreviewIsOurs(t *testing.T) {
	home := t.TempDir()
	copies := map[string]string{
		"dovecot.index.log":     filepath.Join("index", "mailboxes", "PreviewVectors", "dovecot.index.log"),
		"dovecot.index.cache":   filepath.Join("index", "mailboxes", "PreviewVectors", "dovecot.index.cache"),
		"dovecot.map.index":     filepath.Join("index", "storage", "dovecot.map.index"),
		"dovecot.map.index.log": filepath.Join("index", "storage", "dovecot.map.index.log"),
	}
	stored, err := filepath.Glob(filepath.Join(previewStore, "storage", "m.*"))
	if err != nil || len(stored) == 0 {
		t.Fatalf("storage files: %v", err)
	}
	for _, s := range stored {
		copies[filepath.Join("storage", filepath.Base(s))] = filepath.Join("mdbox", "storage", filepath.Base(s))
	}
	for src, rel := range copies {
		b, err := os.ReadFile(filepath.Join(previewStore, src))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	info := &mailbox.UserInfo{
		Username: "u2@d00001.test", Home: home, Driver: "mdbox",
		IndexDir: filepath.Join(home, "index"),
	}
	idx := file.New().OpenUser(info)
	f, err := idx.OpenFolder("PreviewVectors", 1)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	msgs, err := idx.GetMessages(f.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 21 {
		t.Fatalf("%d messages, want 21", len(msgs))
	}

	path := filepath.Join(home, "index", "mailboxes", "PreviewVectors", "dbox-Mails", mailindex.CacheFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	cf, err := mailindex.OpenCache(path, le.Uint32(raw[4:]), le.Uint32(raw[8:]))
	if err != nil {
		t.Fatalf("open the adopted cache: %v", err)
	}
	defer cf.Close() //nolint:errcheck
	field, ok := cf.FieldID("body.snippet")
	if !ok {
		t.Fatal("the adopted cache has no body.snippet field")
	}

	var answers map[string]string
	b, err := os.ReadFile(filepath.Join("..", "preview", "testdata", "reference", "answers.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &answers); err != nil {
		t.Fatal(err)
	}
	cached := 0
	for _, m := range msgs {
		name := fmt.Sprintf("%02d.eml", m.UID)
		msg, err := os.Open(filepath.Join("..", "preview", "testdata", "reference", name))
		if err != nil {
			t.Fatal(err)
		}
		ours, err := preview.Generate(msg)
		_ = msg.Close()
		if err != nil {
			t.Fatal(err)
		}
		if ours != answers[name] {
			t.Errorf("%s: generator %q, reference answer %q", name, ours, answers[name])
		}
		if m.CacheOffset == 0 {
			continue
		}
		rec, err := cf.ReadRecord(m.CacheOffset)
		if err != nil {
			t.Fatalf("%s: read record: %v", name, err)
		}
		v, ok := rec[field]
		if !ok {
			continue
		}
		cached++
		if want := preview.Version + ours; string(v) != want {
			t.Errorf("%s: cached %q, ours %q", name, v, want)
		}
	}
	// The reference caches a record for every message it made a preview of,
	// empty ones included or not; what matters is that every record there is
	// ours, and that there are enough of them to mean something.
	if cached < 16 {
		t.Errorf("only %d cached previews read back", cached)
	}
	t.Logf("%d cached previews read back", cached)
}
