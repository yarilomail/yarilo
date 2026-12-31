//go:build flatcurve

package ftsservice

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// goneIndexes answers a folder read as deleted once gone is set, as the file
// index does when another process deletes the folder under a read.
type goneIndexes struct {
	mailbox.IndexBackend
	gone *atomic.Bool
}

func (b goneIndexes) OpenUser(info *mailbox.UserInfo) mailbox.UserIndex {
	return goneIndex{UserIndex: b.IndexBackend.OpenUser(info), gone: b.gone}
}

type goneIndex struct {
	mailbox.UserIndex
	gone *atomic.Bool
}

func (g goneIndex) GetMessagesUnlocked(folderID uint64, uids mailbox.SeqSet) ([]*mailbox.MessageMeta, error) {
	if g.gone.Load() {
		return nil, &mailbox.FolderGoneError{Folder: "Archive"}
	}
	return g.GetMessages(folderID, uids)
}

// A folder deleted before its pass is nothing to index, not a failed job,
// and its excess mark goes with it (#3105).
func TestAPassOfAFolderDeletedBeforeItIsSkipped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		deleted bool
	}{
		{name: "folder deleted before its pass", deleted: true},
		{name: "folder still there", deleted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, box, uidx := newTestService(t)
			var gone atomic.Bool
			svc.opts.Index = goneIndexes{IndexBackend: svc.opts.Index, gone: &gone}
			copyInto(t, svc, box, uidx, "Archive", [16]byte{9, 9, 9, 9}, 7)
			ref := fts.MailboxRef{Name: "Archive"}
			key := jobKey{user: testUser, folder: ref.Name}
			if err := svc.runIndex(job{user: testUser, mbox: ref, maxUID: 7}); err != nil {
				t.Fatalf("first pass: %v", err)
			}
			svc.excess.due(key, time.Time{}, 0)
			gone.Store(tc.deleted)
			if err := svc.runIndex(job{user: testUser, mbox: ref, maxUID: 7}); err != nil {
				t.Fatalf("pass: %v; want nothing to index", err)
			}
			if tc.deleted && excessMarked(svc, key) {
				t.Error("the deleted folder's excess mark was kept")
			}
		})
	}
}

func excessMarked(svc *Service, key jobKey) bool {
	svc.excess.mu.Lock()
	defer svc.excess.mu.Unlock()
	_, ok := svc.excess.byKey[key]
	return ok
}
