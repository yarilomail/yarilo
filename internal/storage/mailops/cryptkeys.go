package mailops

import (
	"context"
	"fmt"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// cryptKeys is a store under keys: folder (MAILCRYPT §14.3).
type cryptKeys interface {
	NeedsFolderKey(folder string) bool
	EnsureFolderKey(folder string) error
	EnsureUserKey() error
}

// ensureFolderKey makes folder's key before the first save into it. The check
// is without a lock; only a folder with no key yet takes a lock pair of its
// own, the owner's thread lock, under which the key file is read again, so two
// first saves at once make one key. The key file is on disk, fsynced, when
// this returns, before any body is sealed to it.
func (o *Ops) ensureFolderKey(box mailbox.Box, folder string) error {
	c, ok := box.(cryptKeys)
	if !ok || !c.NeedsFolderKey(folder) {
		return nil
	}
	return o.underKeyLock(box, func() error { return c.EnsureFolderKey(folder) })
}

// EnsureFolderKey makes folder's key now, for a caller that seals for the
// folder itself before its save: a re-wrap into it (§14.5).
func (o *Ops) EnsureFolderKey(box mailbox.Box, folder string) error {
	return o.ensureFolderKey(box, folder)
}

// EnsureUserKey makes the account's own key, for what belongs to no folder
// (JMAP uploads), under the owner's thread lock.
func (o *Ops) EnsureUserKey(box mailbox.Box) error {
	c, ok := box.(cryptKeys)
	if !ok {
		return nil
	}
	return o.underKeyLock(box, c.EnsureUserKey)
}

// underKeyLock runs fn under the owner's thread lock, the one lock of every
// key file rewrite (§14.3, reviewer 2026-12-04); without a locker, as in a
// single process, fn runs alone.
func (o *Ops) underKeyLock(box mailbox.Box, fn func() error) error {
	owner := box.Username()
	if o.cfg.Locker == nil || owner == "" {
		return fn()
	}
	lockID := "crypt"
	if o.user != nil && o.user.LockID() != "" {
		lockID = o.user.LockID()
	}
	ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), o.cfg.Protocol+"-crypt-key"), threadLockTimeout)
	defer cancel()
	var ferr error
	err := withThreadLock(ctx, o.cfg.Locker, owner, locks.Owner(owner, lockID), func(context.Context) error {
		ferr = fn()
		return nil
	})
	if err != nil {
		return fmt.Errorf("mailops: crypt key lock: %w", err)
	}
	return ferr
}
