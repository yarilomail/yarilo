package preview

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"
)

// Every message in testdata/reference was delivered to a reference server and
// its preview read back (testdata/reference/README.md). The text made here
// must be the same, byte for byte: a cache record either server wrote is
// served by the other.
func TestThePreviewIsTheReferencesTextForEveryMessage(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "reference", "answers.json"))
	if err != nil {
		t.Fatal(err)
	}
	var answers map[string]string
	if err := json.Unmarshal(raw, &answers); err != nil {
		t.Fatal(err)
	}
	if len(answers) < 21 {
		t.Fatalf("only %d answers", len(answers))
	}
	for name, want := range answers {
		t.Run(name, func(t *testing.T) {
			f, err := os.Open(filepath.Join("testdata", "reference", name))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close() //nolint:errcheck
			got, err := Generate(f)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("preview differs from the reference's\n got %q\nwant %q", got, want)
			}
			if n := utf8.RuneCountInString(got); n > MaxChars {
				t.Errorf("%d characters, over %d", n, MaxChars)
			}
		})
	}
}
