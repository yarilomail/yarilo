// Package mailboxcreate makes a folder for a protocol server, and the folders a
// namespace's configuration says every user has (#2005).
package mailboxcreate

import (
	"errors"
	"log/slog"
	"sort"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// ErrLimit is quota_mailbox_count reached.
var ErrLimit = errors.New("mailboxcreate: the mailbox count limit is reached")

// Folder makes one folder in the store and its index; limit is
// quota_mailbox_count, zero for none.
func Folder(box mailbox.Box, rel string, limit int64) error {
	return folder(box.ListFolders, box.Create, box, rel, limit)
}

// folder counts and creates through the store for a configured mailbox: its
// creation runs inside Box.ListFolders, which must not be asked again.
func folder(list func() ([]mailbox.FolderEntry, error), create func(string) error, box mailbox.Box, rel string, limit int64) error {
	if limit > 0 {
		if entries, err := list(); err == nil && int64(len(entries)) >= limit {
			return ErrLimit
		}
	}
	if err := create(rel); err != nil {
		return err
	}
	box.CreateFolder(rel, uint32(time.Now().Unix()))
	return nil
}

// Target is one namespace's store and what its caller adds to a creation.
type Target struct {
	Store mailbox.UserMailbox
	Box   mailbox.Box
	Limit int64
	// Created runs after a folder is made: the caller's ACL and event.
	Created func(rel string)
	// Subscribe records a made folder as subscribed; nil keeps none.
	Subscribe func(rel string) error
}

// Ensure makes every configured mailbox the namespace lacks, subscribing the
// ones marked subscribe, and answers the names it made.
func Ensure(t Target, boxes map[string]mailbox.AutoMailbox, existing []mailbox.FolderEntry) []string {
	if len(boxes) == 0 {
		return nil
	}
	have := make(map[string]bool, len(existing))
	for _, e := range existing {
		have[e.Name] = true
	}
	var made []string
	for _, rel := range autoNames(boxes) {
		if have[rel] {
			continue
		}
		if createOne(t, rel, boxes[rel]) {
			made = append(made, rel)
		}
	}
	return made
}

// One makes rel when it is configured and absent, for a SELECT or STATUS that
// names it before any LIST did.
func One(t Target, boxes map[string]mailbox.AutoMailbox, rel string) bool {
	made, _ := OneErr(t, boxes, rel)
	return made
}

// OneErr is One that also answers why a configured mailbox was not made.
func OneErr(t Target, boxes map[string]mailbox.AutoMailbox, rel string) (bool, error) {
	mb, ok := boxes[rel]
	if !ok || mb.Auto == mailbox.AutoNo || mb.Auto == "" {
		return false, nil
	}
	if exists, err := t.Store.FolderExists(rel); err != nil || exists {
		return false, err
	}
	err := createOneErr(t, rel, mb)
	return err == nil, err
}

func createOne(t Target, rel string, mb mailbox.AutoMailbox) bool {
	return createOneErr(t, rel, mb) == nil
}

func createOneErr(t Target, rel string, mb mailbox.AutoMailbox) error {
	create := func(rel string) error {
		if c, ok := t.Box.(interface{ ClearDeleted(string) error }); ok {
			if err := c.ClearDeleted(rel); err != nil {
				return err
			}
		}
		return t.Store.Create(rel)
	}
	if err := folder(t.Store.ListFolders, create, t.Box, rel, t.Limit); err != nil {
		slog.Warn("mailboxcreate: configured mailbox not created", "user", t.Store.Username(), "folder", rel, "err", err)
		return err
	}
	if t.Created != nil {
		t.Created(rel)
	}
	if mb.Auto == mailbox.AutoSubscribe && t.Subscribe != nil {
		if err := t.Subscribe(rel); err != nil {
			slog.Warn("mailboxcreate: configured mailbox not subscribed", "user", t.Store.Username(), "folder", rel, "err", err)
		}
	}
	return nil
}

func autoNames(boxes map[string]mailbox.AutoMailbox) []string {
	out := make([]string, 0, len(boxes))
	for name, mb := range boxes {
		if mb.Auto == mailbox.AutoCreate || mb.Auto == mailbox.AutoSubscribe {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
