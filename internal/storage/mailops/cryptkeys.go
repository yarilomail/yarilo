package mailops

import (
	"context"
	"errors"
	"fmt"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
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

// UnlockUserKey opens the user's key with the login password at the start of
// a session and holds it until release, under user_key: password (§14.4).
// The derivation runs without a lock; only a first login, which makes the
// key, takes the owner's thread lock, under which the key file is read again.
// keyfile.ErrWrongPassword is a password that does not open the key: the
// session goes on, writes and delivery work, reading answers locked.
func (o *Ops) UnlockUserKey(box mailbox.Box, password []byte) (release func(), err error) {
	u, ok := box.(interface {
		UnlockUser([]byte, bool) (func(), error)
	})
	if !ok || len(password) == 0 {
		return func() {}, nil
	}
	release, err = u.UnlockUser(password, false)
	if !errors.Is(err, mailcrypt.ErrNoUserKey) {
		return release, err
	}
	err = o.underKeyLock(box, func() error {
		var uerr error
		release, uerr = u.UnlockUser(password, true)
		return uerr
	})
	return release, err
}

// ChangeUserKeyPassword re-wraps the user's key from the old login password
// to the new one under the owner's thread lock, the one lock of every key
// file rewrite (MAILCRYPT §14.3, §14.8).
func (o *Ops) ChangeUserKeyPassword(box mailbox.Box, old, new []byte) error {
	c, ok := box.(interface{ ChangeUserPassword([]byte, []byte) error })
	if !ok {
		return mailcrypt.ErrNoPasswordKey
	}
	return o.underKeyLock(box, func() error { return c.ChangeUserPassword(old, new) })
}

// GenerateUserKey adds a new user key for box's owner and makes it active;
// every old key stays (MAILCRYPT §14.2, §14.8). Without rewrap it runs under
// the owner's thread lock, and each folder gets a key of the new user key at
// its next save (§14.3). With it every folder key of the owner is re-wrapped
// to the new key under the owner's lock, and shared, asked for after the key
// is active, names the key files of other owners' folders where the owner
// holds copies, each with its owner's lock (HoldKeys), taken one at a time.
func (o *Ops) GenerateUserKey(box mailbox.Box, password []byte, rewrap bool, shared func() ([]mailbox.KeyDir, error)) (folders, copies int, err error) {
	g, ok := box.(mailbox.UserKeyGenerator)
	if !ok {
		return 0, 0, mailbox.ErrNoKeyStore
	}
	if !rewrap {
		err = o.underKeyLock(box, func() error {
			var gerr error
			folders, copies, gerr = g.GenerateUserKey(password, nil)
			return gerr
		})
		return folders, copies, err
	}
	return g.GenerateUserKey(password, &mailbox.KeyRewrap{
		Own:     func() ([]string, error) { return ownKeyDirs(box) },
		Shared:  shared,
		HoldOwn: o.HoldKeys(box),
	})
}

// RewrapFolders re-wraps every folder key of box's owner, and the owner's
// copies shared names, to the active user key, adding none: a stopped
// generate --rewrap-folders run again (MAILCRYPT §14.8).
func (o *Ops) RewrapFolders(box mailbox.Box, password []byte, shared func() ([]mailbox.KeyDir, error)) (folders, copies int, err error) {
	g, ok := box.(mailbox.UserKeyGenerator)
	if !ok {
		return 0, 0, mailbox.ErrNoKeyStore
	}
	return g.RewrapFolders(password, &mailbox.KeyRewrap{
		Own:     func() ([]string, error) { return ownKeyDirs(box) },
		Shared:  shared,
		HoldOwn: o.HoldKeys(box),
	})
}

// HoldKeys runs a step under box's owner's thread lock, the lock of every key
// file of that owner (§14.3).
func (o *Ops) HoldKeys(box mailbox.Box) func(func() error) error {
	return func(fn func() error) error { return o.underKeyLock(box, fn) }
}

// ownKeyDirs are the key directories of every folder of box's owner.
func ownKeyDirs(box mailbox.Box) ([]string, error) {
	d, ok := mailbox.Driver(box.Store()).(interface{ CryptFolderDir(string) string })
	if !ok {
		return nil, mailbox.ErrNoKeyStore
	}
	entries, err := box.Store().ListFolders()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, d.CryptFolderDir(e.Name))
	}
	return out, nil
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
	ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), o.cfg.Protocol+"-crypt-key"), threadLockTimeout())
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

// sealedViews is a store whose bodies can be copied by a re-wrap.
type sealedViews interface {
	SealedRecord(folder string, m *mailbox.MessageMeta) ([]byte, error)
	CryptView(folder string) (*mailcrypt.Layer, error)
}

// SealedCopy is m's stored body re-wrapped from srcFolder to dstFolder, for a
// copy between one user's folders under folder keys: a new header for the
// destination folder's key, the payload as it is (MAILCRYPT §14.5). plain is
// the body's plaintext, which the caller read, for the sizes. It answers nil
// where the copy decrypts and seals again: global keys, another user, a body
// not sealed with age.
func (o *Ops) SealedCopy(src mailbox.Box, srcFolder string, m *mailbox.MessageMeta, plain []byte, dst mailbox.Box, dstFolder string) (*mailcrypt.Sealed, error) {
	if src.Username() != dst.Username() {
		return nil, nil
	}
	sd, ok := mailbox.Driver(src.Store()).(sealedViews)
	if !ok {
		return nil, nil
	}
	dd, ok := mailbox.Driver(dst.Store()).(sealedViews)
	if !ok {
		return nil, nil
	}
	from, err := sd.CryptView(srcFolder)
	if err != nil || !from.FolderKeys() {
		return nil, err
	}
	raw, err := sd.SealedRecord(srcFolder, m)
	if err != nil {
		return nil, err
	}
	if mailcrypt.Classify(raw) != mailcrypt.Age {
		return nil, nil
	}
	if err := o.ensureFolderKey(dst, dstFolder); err != nil {
		return nil, err
	}
	to, err := dd.CryptView(dstFolder)
	if err != nil {
		return nil, err
	}
	return mailcrypt.Rewrap(from, to, raw, plain)
}

// folderKeys reports whether box's store seals each folder to its own key.
func folderKeys(box mailbox.Box, folder string) bool {
	d, ok := mailbox.Driver(box.Store()).(sealedViews)
	if !ok {
		return false
	}
	v, err := d.CryptView(folder)
	return err == nil && v.FolderKeys()
}
