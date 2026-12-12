package mailboxbase

import (
	"github.com/yarilomail/yarilo/v2/internal/mailboxcreate"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Auto is what a namespace makes for its user on any open, whichever server
// opens it, as the reference's storage library does; hooks are the caller's.
type Auto struct {
	Mailboxes map[string]mailbox.AutoMailbox
	Limit     int64
	// Created runs after a folder is made: the caller's ACL and list event.
	Created func(rel string)
	// Subscribe records a made folder as subscribed; nil keeps none.
	Subscribe func(rel string) error
}

// WithAuto makes the configured mailboxes on any open, list or existence check.
func WithAuto(a Auto) BoxOption {
	return func(b *Box) {
		if len(a.Mailboxes) > 0 {
			b.auto = &a
		}
	}
}

func (b *Box) autoTarget() mailboxcreate.Target {
	return mailboxcreate.Target{Store: b.store, Box: b, Limit: b.auto.Limit,
		Created: b.auto.Created, Subscribe: b.auto.Subscribe}
}

// makesFolders is false for a diagnostic, which reads an account as it is.
func (b *Box) makesFolders() bool { return b.auto != nil && b.mode != openReadOnly }

func (b *Box) makeConfigured(name string) {
	if b.makesFolders() {
		mailboxcreate.One(b.autoTarget(), b.auto.Mailboxes, name)
	}
}

// ListFolders lists the store's folders, the configured ones made first.
func (b *Box) ListFolders() ([]mailbox.FolderEntry, error) {
	entries, err := b.store.ListFolders()
	if err != nil || !b.makesFolders() {
		return entries, err
	}
	if len(mailboxcreate.Ensure(b.autoTarget(), b.auto.Mailboxes, entries)) == 0 {
		return entries, nil
	}
	return b.store.ListFolders()
}

// KeptFolders is ListFolders for the delivery's quota check: the store's kept
// list where it keeps one (#2773), the configured folders made first.
func (b *Box) KeptFolders() ([]mailbox.FolderEntry, error) {
	kl, ok := b.store.(interface {
		KeptFolders() ([]mailbox.FolderEntry, error)
	})
	if !ok {
		return b.ListFolders()
	}
	entries, err := kl.KeptFolders()
	if err != nil || !b.makesFolders() {
		return entries, err
	}
	if len(mailboxcreate.Ensure(b.autoTarget(), b.auto.Mailboxes, entries)) == 0 {
		return entries, nil
	}
	return kl.KeptFolders()
}

// FolderExists answers for the store, making the folder first when configured.
func (b *Box) FolderExists(name string) (bool, error) {
	b.makeConfigured(name)
	return b.store.FolderExists(name)
}

// CryptFolderDir passes on where the store keeps a folder's keys.
func (b *Box) CryptFolderDir(folder string) string {
	if c, ok := b.store.(interface{ CryptFolderDir(string) string }); ok {
		return c.CryptFolderDir(folder)
	}
	return ""
}

// NeedsFolderKey passes the store's answer on (MAILCRYPT §14.3).
func (b *Box) NeedsFolderKey(folder string) bool {
	if c, ok := b.store.(interface{ NeedsFolderKey(string) bool }); ok {
		return c.NeedsFolderKey(folder)
	}
	return false
}

// EnsureFolderKey passes the call on; the caller holds the owner's lock.
func (b *Box) EnsureFolderKey(folder string) error {
	if c, ok := b.store.(interface{ EnsureFolderKey(string) error }); ok {
		return c.EnsureFolderKey(folder)
	}
	return nil
}

// EnsureUserKey passes the call on; the caller holds the owner's lock.
func (b *Box) EnsureUserKey() error {
	if c, ok := b.store.(interface{ EnsureUserKey() error }); ok {
		return c.EnsureUserKey()
	}
	return nil
}

// GenerateUserKey passes the call on; the caller holds the owner's lock.
func (b *Box) GenerateUserKey(password []byte, rw *mailbox.KeyRewrap) (int, int, error) {
	if c, ok := b.store.(mailbox.UserKeyGenerator); ok {
		return c.GenerateUserKey(password, rw)
	}
	return 0, 0, mailbox.ErrNoKeyStore
}

// RewrapFolders passes the call on.
func (b *Box) RewrapFolders(password []byte, rw *mailbox.KeyRewrap) (int, int, error) {
	if c, ok := b.store.(mailbox.UserKeyGenerator); ok {
		return c.RewrapFolders(password, rw)
	}
	return 0, 0, mailbox.ErrNoKeyStore
}

// ChangeUserPassword passes the call on; the caller holds the owner's lock.
func (b *Box) ChangeUserPassword(old, new []byte) error {
	if c, ok := b.store.(interface{ ChangeUserPassword([]byte, []byte) error }); ok {
		return c.ChangeUserPassword(old, new)
	}
	return mailcrypt.ErrNoPasswordKey
}

// UnlockUser passes the call on; the caller holds the owner's lock.
func (b *Box) UnlockUser(password []byte, create bool) (func(), error) {
	if c, ok := b.store.(interface {
		UnlockUser([]byte, bool) (func(), error)
	}); ok {
		return c.UnlockUser(password, create)
	}
	return func() {}, nil
}

// StoreRoot is the store's root, "" where it names none (#2812).
func (b *Box) StoreRoot() string {
	if r, ok := b.store.(interface{ StoreRoot() string }); ok {
		return r.StoreRoot()
	}
	return ""
}
