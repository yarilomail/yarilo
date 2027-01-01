//go:build flatcurve

package flatcurve

import (
	"testing"

	xapian "github.com/0kaba0hub/go-xapian"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

// ReleaseWrite stores what is pending and frees Xapian's write lock; with no
// shard open there is nothing to give up.
func TestReleaseWriteStoresAndFreesTheLock(t *testing.T) {
	ui, _ := testEngine(t, Options{CommitLimit: 500, MinTermSize: 2, RotateCount: 5000})
	rel := ui.(fts.WriteReleaser)
	if released, err := rel.ReleaseWrite(); released || err != nil {
		t.Fatalf("with no shard open: %v, %v", released, err)
	}
	indexDoc(t, ui, 1, nil, []string{"word"})
	path := ui.(*userIndex).state().curPath
	if path == "" {
		t.Fatal("no write shard open after a document")
	}
	if released, err := rel.ReleaseWrite(); !released || err != nil {
		t.Fatalf("with a shard open: %v, %v", released, err)
	}
	w, err := xapian.OpenWDB(path)
	if err != nil {
		t.Fatalf("another writer after the release: %v", err)
	}
	n, err := w.DocCount()
	w.Close()
	if err != nil || n != 1 {
		t.Errorf("%d documents stored, %v; want 1", n, err)
	}
	indexDoc(t, ui, 2, nil, []string{"word"})
	if docs, err := ui.DocCount(); err != nil || docs != 2 {
		t.Errorf("%d documents after the next write, %v; want 2", docs, err)
	}
}
