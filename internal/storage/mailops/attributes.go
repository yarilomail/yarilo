package mailops

import (
	"context"
	"fmt"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// DropFolderAttributes removes every METADATA attribute of the folder whose
// GUID is guid from owner's dict, private and shared alike: a deleted folder
// leaves none behind (MAILCRYPT §14.12). home is the owner's home, which a
// dict kept in the home (%h) needs to find the owner's file, as the METADATA
// writes pass it. A nil dict has nothing to drop.
func DropFolderAttributes(d dict.Dict, owner, home string, guid [16]byte) error {
	if d == nil || guid == ([16]byte{}) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	set := &dict.OpSettings{Username: owner, HomeDir: home, HideLogValues: true}
	var keys []string
	for _, scope := range []mailbox.AttrScope{mailbox.AttrPrivate, mailbox.AttrShared} {
		it, err := d.Iterate(ctx, set, mailbox.AttrPrefix(scope, guid), dict.IterRecurse|dict.IterNoValue)
		if err != nil {
			return fmt.Errorf("mailops: folder attributes: %w", err)
		}
		for it.Next() {
			keys = append(keys, it.Key())
		}
		err = it.Err()
		_ = it.Close()
		if err != nil {
			return fmt.Errorf("mailops: folder attributes: %w", err)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	tx, err := d.Begin(ctx, set)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if err := tx.Unset(k); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if res, err := tx.Commit(); err != nil || res != dict.CommitOK {
		return fmt.Errorf("mailops: folder attributes commit: %v %v", res, err)
	}
	return nil
}

// homeOf is the home of box's owner when it is this session's user, whose
// METADATA writes carry it; "" for another user's store.
func (o *Ops) homeOf(box mailbox.Box) string {
	if o.user != nil && o.user.Username == box.Username() {
		return o.user.Home
	}
	return ""
}
