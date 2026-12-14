package preview

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"
)

func referenceMessages(t testing.TB) map[string][]byte {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", "reference", "*.eml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("reference messages: %v", err)
	}
	out := make(map[string][]byte, len(paths))
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(p)] = b
	}
	return out
}

func checkPreview(t *testing.T, got string) {
	t.Helper()
	if !utf8.ValidString(got) {
		t.Fatalf("not UTF-8: %q", got)
	}
	if n := utf8.RuneCountInString(got); n > MaxChars {
		t.Fatalf("%d characters: %q", n, got)
	}
}

// Any bytes, either mode: no panic, UTF-8 out, at most 200 characters, and
// the same text whatever the chunk boundaries are.
func FuzzFromText(f *testing.F) {
	for _, msg := range referenceMessages(f) {
		f.Add(msg, false, uint16(1))
		f.Add(msg, true, uint16(7))
	}
	f.Add([]byte("<p>a&amp;b</p><scr"), true, uint16(3))
	f.Add([]byte("\xef\xbb\xbf> q\n\xe2\x82"), false, uint16(2))
	f.Fuzz(func(t *testing.T, data []byte, html bool, size uint16) {
		whole := fromChunks(data, html, len(data)+1)
		checkPreview(t, whole)
		n := int(size)%(len(data)+1) + 1
		if got := fromChunks(data, html, n); got != whole {
			t.Fatalf("chunks of %d give %q, the whole input %q", n, got, whole)
		}
	})
}

// Any bytes as a message: no panic, UTF-8 out, at most 200 characters, and
// the streaming walk agrees with the tree JMAP builds.
func FuzzGenerate(f *testing.F) {
	for _, msg := range referenceMessages(f) {
		f.Add(msg)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := Generate(bytes.NewReader(data))
		if err != nil {
			return
		}
		checkPreview(t, got)
		if tree := Of(treeOf(bytes.NewReader(data))); tree != got {
			t.Fatalf("stream %q, tree %q", got, tree)
		}
	})
}
