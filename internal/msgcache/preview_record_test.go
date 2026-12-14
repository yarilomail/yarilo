package msgcache

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/preview"
)

// The preview record is the version byte and the text: it reads back from a
// new handle, an empty text is a hit (the message has no preview), and a
// record under another version is a miss, so the text is made again.
func TestThePreviewRecordIsTheVersionByteThenTheText(t *testing.T) {
	idx, f, m := compatFolder(t)

	fc := Open(idx, f.ID, Options{User: "u", Folder: f.Name})
	if fc == nil {
		t.Fatal("cache unavailable")
	}
	if _, ok := fc.Preview(m); ok {
		t.Fatal("a fresh cache answered a preview")
	}
	fc.StorePreview(m, "Привіт, світ")
	fc.Close()

	m = reread(t, idx, f.ID, m.UID)
	fresh := Open(idx, f.ID, Options{User: "u", Folder: f.Name})
	if fresh == nil {
		t.Fatal("cache unavailable")
	}
	if got, ok := fresh.Preview(m); !ok || got != "Привіт, світ" {
		t.Errorf("preview = %q, %v", got, ok)
	}
	raw := fresh.read(m)[fresh.fieldID(fieldBodySnippet)]
	if want := preview.Version + "Привіт, світ"; string(raw) != want {
		t.Errorf("record %q, want %q", raw, want)
	}

	// An empty text is the answer for a message with no preview.
	fresh.StorePreview(m, "")
	if got, ok := fresh.Preview(m); !ok || got != "" {
		t.Errorf("empty preview = %q, %v; want a hit", got, ok)
	}

	// Another algorithm's record is not ours to serve.
	fresh.storeField(m, fresh.fieldID(fieldBodySnippet), []byte("2other text"))
	if got, ok := fresh.Preview(m); ok {
		t.Errorf("a version-2 record was served: %q", got)
	}
	fresh.Close()
}
