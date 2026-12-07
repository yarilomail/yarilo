package mailbox

import (
	"errors"
	"io"
	"time"
)

// Validating wraps a backend so every folder name is checked before a driver
// turns it into a path.
//
// It sits here, above the drivers, because a check inside one driver is a check
// one driver has. Two of the three had none, and the name arrives from six
// protocols: IMAP, LMTP (Sieve fileinto names the folder from a user-supplied
// script), POP3, JMAP, ManageSieve and the backend API. Putting the rule at the
// construction point makes it unbypassable by construction rather than by
// remembering -- the property #1063 turned out not to have (#1069).
//
// The drivers keep their own refusals. Not as a second copy of these rules, but
// as one: a path that resolved onto the mailbox root is not carried out. "The
// caller checked" is a promise, not a property, and it is the only thing left
// between a mistake and an account once validation moves up here.
func Validating(b MailboxBackend, rules NameRules) MailboxBackend {
	return &validatingBackend{inner: b, rules: rules}
}

type validatingBackend struct {
	inner MailboxBackend
	rules NameRules
}

func (v *validatingBackend) OpenUser(info *UserInfo) UserMailbox {
	return &validatingUser{
		inner:     v.inner.OpenUser(info),
		rules:     v.rules,
		nsSep:     SepOrDefault(info.Separator),
		layoutSep: LayoutSeparator(info.Driver),
	}
}

type validatingUser struct {
	inner     UserMailbox
	rules     NameRules
	nsSep     string
	layoutSep string
}

// Username is the wrapped handle's: the wrapper serves one account.
func (v *validatingUser) Username() string { return v.inner.Username() }

func (v *validatingUser) check(folder string) error {
	return ValidateName(folder, v.nsSep, v.layoutSep, v.rules)
}

func (v *validatingUser) Init() error { return v.inner.Init() }

func (v *validatingUser) Create(folder string) error {
	if err := v.check(folder); err != nil {
		return err
	}
	return v.inner.Create(folder)
}

func (v *validatingUser) Delete(folder string) error {
	if err := v.check(folder); err != nil {
		return err
	}
	return v.inner.Delete(folder)
}

func (v *validatingUser) Rename(oldName, newName string) error {
	if err := v.check(oldName); err != nil {
		return err
	}
	if err := v.check(newName); err != nil {
		return err
	}
	return v.inner.Rename(oldName, newName)
}

func (v *validatingUser) Save(folder string, r io.Reader, uid uint32, size int64, flags, keywords []string, guid [16]byte) (string, uint32, [16]byte, error) {
	if err := v.check(folder); err != nil {
		return "", 0, [16]byte{}, err
	}
	return v.inner.Save(folder, r, uid, size, flags, keywords, guid)
}

func (v *validatingUser) SaveReceived(folder string, r io.Reader, uid uint32, size int64, flags, keywords []string, guid [16]byte, received time.Time) (string, uint32, [16]byte, error) {
	if err := v.check(folder); err != nil {
		return "", 0, [16]byte{}, err
	}
	return v.inner.SaveReceived(folder, r, uid, size, flags, keywords, guid, received)
}

func (v *validatingUser) Move(srcFolder, dstFolder, filename string, guid [16]byte) (string, [16]byte, error) {
	if err := v.check(srcFolder); err != nil {
		return "", [16]byte{}, err
	}
	if err := v.check(dstFolder); err != nil {
		return "", [16]byte{}, err
	}
	return v.inner.Move(srcFolder, dstFolder, filename, guid)
}

func (v *validatingUser) Fetch(folder, filename string, altTier bool) (io.ReadCloser, error) {
	if err := v.check(folder); err != nil {
		return nil, err
	}
	return v.inner.Fetch(folder, filename, altTier)
}

func (v *validatingUser) Remove(folder, filename string) error {
	if err := v.check(folder); err != nil {
		return err
	}
	return v.inner.Remove(folder, filename)
}

func (v *validatingUser) List(folder string) ([]*MessageMeta, error) {
	if err := v.check(folder); err != nil {
		return nil, err
	}
	return v.inner.List(folder)
}

// FolderExists answers false for a name no folder may have, rather than
// refusing. Every caller asks it to decide between "answer for this mailbox"
// and "say it is not there", and an invalid name is not there.
func (v *validatingUser) FolderExists(folder string) (bool, error) {
	if err := v.check(folder); err != nil {
		return false, nil
	}
	return v.inner.FolderExists(folder)
}

func (v *validatingUser) ListFolders() ([]FolderEntry, error) { return v.inner.ListFolders() }

// KeptFolders passes the store's kept list on where it keeps one (#2773).
func (v *validatingUser) KeptFolders() ([]FolderEntry, error) {
	if kl, ok := v.inner.(interface{ KeptFolders() ([]FolderEntry, error) }); ok {
		return kl.KeptFolders()
	}
	return v.inner.ListFolders()
}

func (v *validatingUser) Scan(folder string) ([]ScanRecord, error) {
	if err := v.check(folder); err != nil {
		return nil, err
	}
	return v.inner.Scan(folder)
}

func (v *validatingUser) Close() error { return v.inner.Close() }

// Unwrap returns the driver handle underneath. Optional driver capabilities
// (mdbox purge, alt-move, proactive maildir sync, reactive heal) are reached by
// type assertion, and a wrapper hides every one of them -- so a call site that
// asks the wrapper whether it can purge is told no, however capable the driver
// is.
//
// Callers therefore assert against Unwrap, not against the handle. A site that
// forgets loses a capability rather than a check: the endpoint answers "this
// driver does not support it", which is visible and harmless, whereas the
// reverse arrangement would lose the check silently.
func (v *validatingUser) Unwrap() UserMailbox { return v.inner }

// Driver peels any wrappers off box so an optional-capability assertion sees
// the driver's own handle.
func Driver(box UserMailbox) UserMailbox {
	for {
		u, ok := box.(interface{ Unwrap() UserMailbox })
		if !ok {
			return box
		}
		box = u.Unwrap()
	}
}

// Unwrap returns the wrapped backend, the factory-level counterpart of the
// per-handle Unwrap.
func (v *validatingBackend) Unwrap() MailboxBackend { return v.inner }

// DriverBackend peels any wrappers off b. Used where a caller needs the
// driver's own type, such as a test asserting which driver a namespace built.
func DriverBackend(b MailboxBackend) MailboxBackend {
	for {
		u, ok := b.(interface{ Unwrap() MailboxBackend })
		if !ok {
			return b
		}
		b = u.Unwrap()
	}
}

// NameValidator is implemented by a wrapped backend that checks folder names.
type NameValidator interface {
	ValidateName(folder string) error
}

func (v *validatingUser) ValidateName(folder string) error { return v.check(folder) }

// CheckName applies the deployment's folder-name rules without performing an
// operation, for a command that has a name to judge but nothing to do with it
// yet -- SUBSCRIBE may name a mailbox that does not exist (RFC 9051 6.3.7), but
// storing a name no other command will ever accept can only produce a
// subscription that cannot be acted on.
//
// An unwrapped backend validates nothing and says so by returning nil, rather
// than this reaching for a default set of rules the deployment did not choose.
func CheckName(box UserMailbox, folder string) error {
	if nv, ok := box.(NameValidator); ok {
		return nv.ValidateName(folder)
	}
	return nil
}

// KeepsFlagsInNames says the driver behind box stores flags in file names, so
// an index record is ahead of storage until its rename lands.
func KeepsFlagsInNames(box UserMailbox) bool {
	switch Driver(box).(type) {
	case FlagWriterMulti, FlagWriter:
		return true
	}
	return false
}

// cryptKeys is what a store under keys: folder offers mailops (MAILCRYPT
// §14.3).
type cryptKeys interface {
	NeedsFolderKey(folder string) bool
	EnsureFolderKey(folder string) error
	EnsureUserKey() error
}

// CryptFolderDir passes on where the store keeps a folder's keys.
func (v *validatingUser) CryptFolderDir(folder string) string {
	if c, ok := v.inner.(interface{ CryptFolderDir(string) string }); ok {
		return c.CryptFolderDir(folder)
	}
	return ""
}

// NeedsFolderKey passes the store's answer on; a store without folder keys
// needs none.
func (v *validatingUser) NeedsFolderKey(folder string) bool {
	if c, ok := v.inner.(cryptKeys); ok {
		return c.NeedsFolderKey(folder)
	}
	return false
}

// EnsureFolderKey passes the call on.
func (v *validatingUser) EnsureFolderKey(folder string) error {
	if c, ok := v.inner.(cryptKeys); ok {
		return c.EnsureFolderKey(folder)
	}
	return nil
}

// GenerateUserKey passes the call on.
func (v *validatingUser) GenerateUserKey(password []byte, rw *KeyRewrap) (int, int, error) {
	if c, ok := v.inner.(UserKeyGenerator); ok {
		return c.GenerateUserKey(password, rw)
	}
	return 0, 0, ErrNoKeyStore
}

// RewrapFolders passes the call on.
func (v *validatingUser) RewrapFolders(password []byte, rw *KeyRewrap) (int, int, error) {
	if c, ok := v.inner.(UserKeyGenerator); ok {
		return c.RewrapFolders(password, rw)
	}
	return 0, 0, ErrNoKeyStore
}

// ChangeUserPassword passes the call on.
func (v *validatingUser) ChangeUserPassword(old, new []byte) error {
	if c, ok := v.inner.(interface{ ChangeUserPassword([]byte, []byte) error }); ok {
		return c.ChangeUserPassword(old, new)
	}
	return ErrNoPasswordKey
}

// UnlockUser passes the call on.
func (v *validatingUser) UnlockUser(password []byte, create bool) (func(), error) {
	if c, ok := v.inner.(interface {
		UnlockUser([]byte, bool) (func(), error)
	}); ok {
		return c.UnlockUser(password, create)
	}
	return func() {}, nil
}

// EnsureUserKey passes the call on.
func (v *validatingUser) EnsureUserKey() error {
	if c, ok := v.inner.(cryptKeys); ok {
		return c.EnsureUserKey()
	}
	return nil
}

// StoreRoot passes the store's root on where it names one (#2812).
func (v *validatingUser) StoreRoot() string {
	if r, ok := v.inner.(interface{ StoreRoot() string }); ok {
		return r.StoreRoot()
	}
	return ""
}

// ErrNoPasswordKey is a user whose key is not wrapped by a password, under
// storage.mail_crypt user_key: password or a store that keeps no keys.
var ErrNoPasswordKey = errors.New("mailbox: the user has no key wrapped by a password")

// ErrNoKeyStore is a store that keeps no folder or user keys: global keys, or
// no encryption.
var ErrNoKeyStore = errors.New("mailbox: the store keeps no folder or user keys (storage.mail_crypt keys: folder)")

// UserKeyGenerator is a store that makes a new user key, re-wrapping the
// named key files to it (MAILCRYPT §14.8); the caller holds the owner's
// thread lock.
type UserKeyGenerator interface {
	GenerateUserKey(password []byte, rw *KeyRewrap) (folders, copies int, err error)
	// RewrapFolders re-wraps to the active user key, adding none: a stopped
	// generate --rewrap-folders run again.
	RewrapFolders(password []byte, rw *KeyRewrap) (folders, copies int, err error)
}

// KeyRewrap names the key files user-key generate --rewrap-folders rewrites
// and the locks it takes for them: the user's own folders under HoldOwn, the
// user's copies in other owners' folders each under its owner's Hold, never
// one inside the other. Both lists are asked for after the new key is
// active, so a folder made or shared during the run is wrapped to it.
type KeyRewrap struct {
	Own     func() ([]string, error)
	Shared  func() ([]KeyDir, error)
	HoldOwn func(func() error) error
}

// KeyDir is a key directory and the lock its rewrite takes.
type KeyDir struct {
	Dir  string
	Hold func(func() error) error
}
