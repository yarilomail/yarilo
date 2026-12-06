package mailops

import (
	"context"
	"fmt"
	"log/slog"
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
	} else if err := o.emptyFolder(box, f, rel); err != nil {
		return err
	}
	if err := box.Delete(rel); err != nil {
		return err
	}
	if ferr == nil {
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
	return nil
}

// RenameFolder renames oldRel to newRel in box, moves its ACL file when acl
// is set, and announces the full names.
func (o *Ops) RenameFolder(box mailbox.Box, acl FolderACL, oldRel, newRel, oldName, newName string) error {
	if err := box.Rename(oldRel, newRel); err != nil {
		return err
	}
	if acl != nil {
		if err := acl.Rename(oldRel, newRel); err != nil {
			slog.Warn(o.cfg.Protocol+": acl rename failed", "from", oldName, "to", newName, "err", err)
		}
	}
	o.EmitListIn(box, locks.EventMailboxRename, oldName+RenameSeparator+newName)
	o.markRenamed(box)
	o.FlushCounts()
	return nil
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

// emptyFolder removes every message of f the way a message is removed
// (ExpungeMarked), in batches, before the folder itself goes: the body, its
// reference in a shared storage file, the quota, the full-text index and the
// events, all as for an expunge (#2838). A message it cannot remove keeps
// the folder: deleting it would leave that body on disk for good.
func (o *Ops) emptyFolder(box mailbox.Box, f *mailbox.Folder, rel string) error {
	for {
		msgs, err := box.Messages(f.ID, mailbox.SeqSet{})
		if err != nil {
			return fmt.Errorf("mailops: delete %s: read its messages: %w", rel, err)
		}
		if len(msgs) == 0 {
			return nil
		}
		removedAny := false
		for start := 0; start < len(msgs); start += deleteBatch {
			batch := msgs[start:min(start+deleteBatch, len(msgs))]
			removed, failed, err := o.ExpungeMarked(box, f, rel, batch)
			if err != nil {
				return fmt.Errorf("mailops: delete %s: remove its messages: %w", rel, err)
			}
			if failed > 0 {
				return fmt.Errorf("mailops: delete %s: %d of its messages could not be removed, so the folder stays", rel, failed)
			}
			removedAny = removedAny || len(removed) > 0
		}
		if !removedAny {
			return fmt.Errorf("mailops: delete %s: its messages are not being removed, so the folder stays", rel)
		}
	}
}
