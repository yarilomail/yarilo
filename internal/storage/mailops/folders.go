package mailops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/mailboxcreate"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// RenameSeparator joins the old and new names in a rename event's payload.
const RenameSeparator = "\x00"

// FolderACL is a namespace's per-folder ACL state, which follows its folder.
type FolderACL interface {
	Rename(oldFolder, newFolder string) error
	Remove(folder string) error
}

// CreateFolder makes rel in box within quota_mailbox_count, as every creation
// is in the reference, and announces it as name, the caller's full name.
func (o *Ops) CreateFolder(box mailbox.Box, rel, name string) error {
	if err := mailboxcreate.Folder(box, rel, o.cfg.Quota.Policy.MailboxCount); err != nil {
		return err
	}
	o.EmitListIn(box, locks.EventMailboxCreate, name)
	return nil
}

// DeleteFolder removes rel from box, its ACL file when acl is set, takes its
// documents out of the index and announces it as name.
func (o *Ops) DeleteFolder(box mailbox.Box, acl FolderACL, rel, name string) error {
	// The identity, read while the folder still has one: after the delete
	// nothing can name its documents (#2022).
	f, ferr := mailbox.Counting(box).Folder(rel, 0)
	if ferr != nil {
		slog.Warn(o.cfg.Protocol+": folder identity before delete", "folder", name, "err", ferr)
		if err := box.Delete(rel); err != nil {
			return err
		}
	} else if err := o.emptyAndDelete(box, f, rel); err != nil {
		return err
	}
	if ferr != nil {
		f = nil
	}
	o.afterDelete(box, acl, f, rel, name)
	return nil
}

// DeleteEmptyFolder removes rel from box only while it holds no message,
// under the hold every save takes, and then does what DeleteFolder does
// once the folder is gone. Nothing is expunged first: a folder a message
// reached is kept and answers false with no error.
func (o *Ops) DeleteEmptyFolder(box mailbox.Box, acl FolderACL, rel, name string) (bool, error) {
	f, err := mailbox.Counting(box).Folder(rel, 0)
	if err != nil {
		return false, err
	}
	if p := deletePause.Load(); p != nil {
		(*p)(rel)
	}
	del, holds := box.(emptyDeleter)
	if !holds {
		return false, fmt.Errorf("mailops: delete %s while empty: the store cannot hold its saves", rel)
	}
	if err := del.DeleteEmpty(f, rel); err != nil {
		if errors.Is(err, mailbox.ErrFolderNotEmpty) {
			return false, nil
		}
		return false, err
	}
	o.afterDelete(box, acl, f, rel, name)
	return true, nil
}

// afterDelete is what follows a folder's removal: its documents out of the
// index and its attributes when f, its identity, is known, its ACL file
// when acl is set, and the announcement as name.
func (o *Ops) afterDelete(box mailbox.Box, acl FolderACL, f *mailbox.Folder, rel, name string) {
	if f != nil {
		o.ftsDropFolder(f)
		// Every attribute of the folder goes with it, by its GUID.
		if err := DropFolderAttributes(o.cfg.MetadataDict, box.Username(), o.homeOf(box), f.GUID); err != nil {
			slog.Warn(o.cfg.Protocol+": folder attributes after delete", "folder", name, "err", err)
		}
	}
	// The folder is gone; a stale ACL file must not fail the answer.
	if acl != nil {
		if err := acl.Remove(rel); err != nil {
			slog.Warn(o.cfg.Protocol+": acl remove after delete failed", "folder", name, "err", err)
		}
	}
	o.EmitListIn(box, locks.EventMailboxDelete, name)
	o.markDropped(box, rel)
	o.FlushCounts()
}

// RenameFolder renames oldRel to newRel in box, and every folder under it
// with it (RFC 3501 6.3.5): each takes the same step, the store and the
// index, its ACL file when acl is set, and the announcement of its full
// names. A child that cannot be renamed fails the command; the folders
// before it are already renamed (#2929).
func (o *Ops) RenameFolder(box mailbox.Box, acl FolderACL, oldRel, newRel, oldName, newName string) error {
	children := childFolders(box, oldRel)
	defer o.FlushCounts()
	defer o.markRenamed(box)
	if err := o.renameOne(box, acl, oldRel, newRel, oldName, newName); err != nil {
		return err
	}
	for _, c := range children {
		rest := strings.TrimPrefix(c, oldRel)
		if err := o.renameOne(box, acl, c, newRel+rest, oldName+rest, newName+rest); err != nil {
			return fmt.Errorf("rename %s with its parent: %w", oldName+rest, err)
		}
	}
	return nil
}

// renameOne is one folder's rename.
func (o *Ops) renameOne(box mailbox.Box, acl FolderACL, oldRel, newRel, oldName, newName string) error {
	if err := renameHook(oldRel); err != nil {
		return err
	}
	if err := box.Rename(oldRel, newRel); err != nil {
		return err
	}
	if acl != nil {
		if err := acl.Rename(oldRel, newRel); err != nil {
			slog.Warn(o.cfg.Protocol+": acl rename failed", "from", oldName, "to", newName, "err", err)
		}
	}
	o.EmitListIn(box, locks.EventMailboxRename, oldName+RenameSeparator+newName)
	return nil
}

// renameHook is a test seam: an error it gives fails that folder's rename.
var renameHook = func(string) error { return nil }

// childFolders is every folder under rel, parents before their children, read
// before the rename moves any of them.
func childFolders(box mailbox.Box, rel string) []string {
	hs, ok := box.(mailbox.HierarchySeparated)
	if !ok || hs.HierarchySeparator() == "" {
		return nil
	}
	entries, err := box.ListFolders()
	if err != nil {
		slog.Warn("mailops: folders not listed before a rename; its children stay", "folder", rel, "err", err)
		return nil
	}
	prefix := rel + hs.HierarchySeparator()
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name, prefix) {
			out = append(out, e.Name)
		}
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) < len(out[j]) || len(out[i]) == len(out[j]) && out[i] < out[j] })
	return out
}

// Subscribed announces a subscription change the caller has written.
func (o *Ops) Subscribed(name string, on bool) {
	ev := locks.EventMailboxSubscribe
	if !on {
		ev = locks.EventMailboxUnsubscribe
	}
	o.EmitList(ev, name)
}

// EmitList publishes a change to the user's folder list; best effort.
func (o *Ops) EmitList(ev locks.EventType, payload string) {
	o.EmitListIn(nil, ev, payload)
}

// EmitListIn publishes a change to a folder of box, under its full name: for
// a SharedByAll store on its own key, where every user's sessions on it
// listen, and not on the user's as well, or their own sessions would hear it
// twice (#2600). Any other store's change, an owner's among them, goes on
// the user's key: the full name is the user's view of it.
func (o *Ops) EmitListIn(box mailbox.Box, ev locks.EventType, payload string) {
	if o.cfg.Locker == nil || o.user == nil || o.user.Username == "" {
		return
	}
	name := o.user.Username
	if store := mailbox.LockUserOf(box, name); mailbox.IsSharedStoreName(store) {
		name = store
	}
	o.EmitListTo(name, ev, payload)
}

// EmitListTo publishes a folder-list change on name's key: a user's, or a
// shared store's.
func (o *Ops) EmitListTo(name string, ev locks.EventType, payload string) {
	if o.cfg.Locker == nil || name == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := o.cfg.Locker.Emit(ctx, locks.MailboxListKey(name), ev, payload); err != nil {
		slog.Debug(o.cfg.Protocol+": emit list event failed", "type", string(ev), "payload", payload, "err", err)
	}
}

// ftsDropFolder retracts a deleted folder off the command path; a rescan's
// orphan sweep makes a lost one harmless (#2022).
func (o *Ops) ftsDropFolder(f *mailbox.Folder) {
	client := o.cfg.FTS
	if client == nil || o.user == nil || f == nil || f.Name == "" {
		return
	}
	user := o.user.Username
	if f.GUID == ([16]byte{}) {
		WarnFolderWithoutGUID(o.cfg.Protocol, user, f.Name)
		return
	}
	mbox := search.RefOf(f)
	go func() {
		if err := client.DropFolder(user, mbox); err != nil {
			slog.Warn(o.cfg.Protocol+": fts drop folder failed", "user", user, "folder", mbox.Name, "err", err)
		}
	}()
}

// deleteBatch is how many messages one removal of a folder's mail takes: one
// hold each, so a large folder does not hold its lock for its whole length.
var deleteBatch = 500

// deleteRounds bounds how often a delete empties the folder again when mail
// arrived after it looked: a folder that mail keeps reaching is refused, not
// chased for ever (#2838).
var deleteRounds = 5

// FolderBusyError is a folder that still held mail after deleteRounds rounds
// of emptying it: mail kept arriving while it was being deleted. The folder
// stays, with whatever arrived last.
type FolderBusyError struct {
	Folder string
	Rounds int
}

func (e *FolderBusyError) Error() string {
	return fmt.Sprintf("mailops: delete %s: mail kept arriving while the folder was being deleted (%d rounds), so it stays; try again", e.Folder, e.Rounds)
}

// Unwrap makes errors.Is(err, mailbox.ErrFolderNotEmpty) hold.
func (e *FolderBusyError) Unwrap() error { return mailbox.ErrFolderNotEmpty }

// emptyDeleter is a box that removes a folder only while it holds no message
// (mailboxbase.Box.DeleteEmpty).
type emptyDeleter interface {
	DeleteEmpty(f *mailbox.Folder, name string) error
}

// deletePause runs between a round's last listing of the folder and its
// delete, for a test that saves into the folder there.
var deletePause atomic.Pointer[func(folder string)]

// PauseDeleteForTest makes DeleteFolder call f between a round's last listing
// of the folder and the delete, and DeleteEmptyFolder before its delete; nil
// stops it. Tests only.
func PauseDeleteForTest(f func(folder string)) {
	if f == nil {
		deletePause.Store(nil)
		return
	}
	deletePause.Store(&f)
}

// emptyAndDelete removes every message of f the way a message is removed
// (ExpungeMarked), in batches, and then the folder, as the reference does:
// the messages go, the delete looks again under the hold every save takes
// and goes back for what arrived meanwhile (#2838). The body, its reference
// in a shared storage file, the quota, the full-text index and the events
// all go as for an expunge. A message it cannot remove keeps the folder:
// deleting it would leave that body on disk for good.
func (o *Ops) emptyAndDelete(box mailbox.Box, f *mailbox.Folder, rel string) error {
	del, holds := box.(emptyDeleter)
	for round := 1; ; round++ {
		if err := o.removeMessages(box, f, rel); err != nil {
			return err
		}
		if p := deletePause.Load(); p != nil {
			(*p)(rel)
		}
		if !holds {
			return box.Delete(rel)
		}
		err := del.DeleteEmpty(f, rel)
		if !errors.Is(err, mailbox.ErrFolderNotEmpty) {
			return err
		}
		if round >= deleteRounds {
			return &FolderBusyError{Folder: rel, Rounds: round}
		}
	}
}

// removeMessages expunges the messages one listing of f shows, in batches.
func (o *Ops) removeMessages(box mailbox.Box, f *mailbox.Folder, rel string) error {
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{})
	if err != nil {
		return fmt.Errorf("mailops: delete %s: read its messages: %w", rel, err)
	}
	for start := 0; start < len(msgs); start += deleteBatch {
		batch := msgs[start:min(start+deleteBatch, len(msgs))]
		_, failed, err := o.ExpungeMarked(box, f, rel, batch)
		if err != nil {
			return fmt.Errorf("mailops: delete %s: remove its messages: %w", rel, err)
		}
		if failed > 0 {
			return fmt.Errorf("mailops: delete %s: %d of its messages could not be removed, so the folder stays", rel, failed)
		}
	}
	return nil
}
