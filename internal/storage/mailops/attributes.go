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
// leaves none behind (MAILCRYPT §14.12). A nil dict has nothing to drop.
func DropFolderAttributes(d dict.Dict, owner string, guid [16]byte) error {
	if d == nil || guid == ([16]byte{}) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	set := &dict.OpSettings{Username: owner, HideLogValues: true}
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
