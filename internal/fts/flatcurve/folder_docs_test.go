//go:build flatcurve

package flatcurve

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

// FolderDocs counts the documents that carry a folder's term, so a pass can
// see more documents than messages (#3092).
func TestFolderDocsCountsTheFoldersDocuments(t *testing.T) {
	archive := fts.MailboxRef{GUID: "g2", Name: "Archive", UIDValidity: 1}
	empty := fts.MailboxRef{GUID: "g3", Name: "Empty", UIDValidity: 1}
	rows := []struct {
		name        string
		inbox, arch int
		ask         fts.MailboxRef
		want        int
	}{
		{"three in the folder, one elsewhere", 3, 1, inbox, 3},
		{"the other folder", 3, 1, archive, 1},
		{"a folder with none", 3, 1, empty, 0},
		{"an index with no shard yet", 0, 0, inbox, 0},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			ui, _ := testEngine(t, testOpts(Options{}))
			for uid := uint32(1); uid <= uint32(r.inbox); uid++ {
				indexDoc(t, ui, uid, nil, []string{"word"})
			}
			for uid := uint32(100); uid < 100+uint32(r.arch); uid++ {
				indexDocIn(t, ui, archive, uid, nil, []string{"word"})
			}
			got, err := ui.(interface {
				FolderDocs(fts.MailboxRef) (int, error)
			}).FolderDocs(r.ask)
			if err != nil || got != r.want {
				t.Errorf("FolderDocs(%s) = %d, %v; want %d", r.ask.Name, got, err, r.want)
			}
		})
	}
}
