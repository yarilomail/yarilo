package mailbox

import (
	"os"
	"path/filepath"
	"testing"
)

// A folder with a child keeps its directory without its marker; one without
// goes whole, and each parent shell above it left empty goes too, never the
// root itself.
func TestRemoveDboxFolder(t *testing.T) {
	root := t.TempDir()
	marker := func(n string) bool { return n == "dbox-Mails" }
	mk := func(rel string) {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mk("A/dbox-Mails")
	mk("A/B/dbox-Mails")
	mk("A/" + FTSIndexDir)
	if err := os.WriteFile(filepath.Join(root, "A", "own"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveDboxFolder(root, filepath.Join(root, "A"), marker); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]bool{"A": true, "A/dbox-Mails": false, "A/" + FTSIndexDir: false, "A/own": false, "A/B/dbox-Mails": true} {
		if _, err := os.Stat(filepath.Join(root, rel)); (err == nil) != want {
			t.Errorf("%s exists=%v, want %v", rel, err == nil, want)
		}
	}
	if err := RemoveDboxFolder(root, filepath.Join(root, "A", "B"), marker); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "A")); !os.IsNotExist(err) {
		t.Errorf("the parent shell stayed after its last child: %v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Errorf("the root went: %v", err)
	}
	if err := RemoveDboxFolder(root, filepath.Join(root, "missing"), marker); err != nil {
		t.Errorf("a folder already gone: %v", err)
	}
}
