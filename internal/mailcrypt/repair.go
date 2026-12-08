package mailcrypt

import (
	"errors"
	"fmt"
	"log/slog"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

// A key whose private half unwraps to another public half than the one on
// file is rewritten from the private half, under the owner's key-file lock,
// and the operation goes on (reviewer, 2026-12-08). The event is an Error
// line: mail delivered before it may have been sealed to the public half
// that was on file, and nothing here can open that. Without the lock the
// file is not rewritten and the mismatch stays a refusal.

// errNoKeyLock is a repair this process cannot make: it holds no key lock.
var errNoKeyLock = errors.New("mailcrypt: no key lock in this process to rewrite the key file")

// mismatched is id when err is a public-half mismatch with the private half
// unwrapped, nil otherwise.
func mismatched(id age.Identity, err error) age.Identity {
	if id != nil && errors.Is(err, keyfile.ErrPublicMismatch) {
		return id
	}
	return nil
}

// repairFolderPublic rewrites key keyID's public half in ref's folder key
// file from id.
func (r *Ring) repairFolderPublic(ref FolderRef, keyID string, id age.Identity) error {
	err := r.underKeyLock(ref.User, func() error {
		f, err := keyfile.ReadFolder(ref.Dir)
		if err != nil {
			return err
		}
		if f == nil || !f.RepairPublic(keyID, id) {
			return nil // gone, or rewritten by another process meanwhile
		}
		return keyfile.WriteFolder(ref.Dir, f)
	})
	r.mu.Lock()
	r.folders.remove(ref.Dir)
	r.mu.Unlock()
	logRepair(ref.User, ref.Folder, "folder", keyID, err)
	return err
}

// repairUserPublic rewrites the public half of ref's user key on file as old
// from id. A key in the METADATA dict carries no public half of its own.
func (r *Ring) repairUserPublic(ref FolderRef, old string, id age.Identity) error {
	err := r.underKeyLock(ref.User, func() error {
		u, err := keyfile.ReadUser(ref.Root)
		if err != nil {
			return err
		}
		if u == nil || !u.RepairPublic(old, id) {
			return nil
		}
		return keyfile.WriteUser(ref.Root, u)
	})
	r.mu.Lock()
	r.users.removePrefix(ref.Root + "\x00")
	r.userFiles.remove(ref.Root)
	r.mu.Unlock()
	logRepair(ref.User, "", "user", "", err)
	return err
}

// recreateCopy writes a reader's copy of key keyID again from the folder key
// itself, opened with the owner's user key, wrapped to the reader's public
// half rcpt; it answers the folder key's private half.
func (r *Ring) recreateCopy(ref FolderRef, grantee, keyID string, rcpt age.Recipient) (age.Identity, error) {
	var fid age.Identity
	err := r.underKeyLock(ref.User, func() error {
		f, err := keyfile.ReadFolder(ref.Dir)
		if err != nil || f == nil {
			return errors.Join(err, fmt.Errorf("mailcrypt: no key file for the copy"))
		}
		var fk *keyfile.FolderKey
		for i := range f.Keys {
			if f.Keys[i].ID == keyID {
				fk = &f.Keys[i]
			}
		}
		if fk == nil {
			return fmt.Errorf("mailcrypt: the copy names key %s, which the folder does not have", keyID)
		}
		owner, err := r.userIdentityFor(FolderRef{User: ref.User, Root: ref.Root, Dir: ref.Dir, Folder: ref.Folder, Public: ref.Public}, fk.User)
		if err != nil {
			return err
		}
		id, err := fk.Identity(owner)
		if m := mismatched(id, err); m != nil {
			f.RepairPublic(keyID, m)
			id, err = m, nil
		}
		if err != nil {
			return err
		}
		wrapped, err := keyfile.WrapIdentity(id, rcpt)
		if err != nil {
			return err
		}
		for i := range f.Shares {
			if f.Shares[i].Grantee == grantee && f.Shares[i].Key == keyID {
				f.Shares[i].Private = wrapped
			}
		}
		fid = id
		return keyfile.WriteFolder(ref.Dir, f)
	})
	r.mu.Lock()
	r.folders.remove(ref.Dir)
	r.mu.Unlock()
	logRepair(ref.User, ref.Folder, "copy of "+grantee, keyID, err)
	return fid, err
}

func (r *Ring) underKeyLock(owner string, fn func() error) error {
	if r.o.KeyLock == nil {
		return errNoKeyLock
	}
	return r.o.KeyLock(owner, fn)
}

// logRepair is the one line of a mismatch: who, which folder and key, and
// whether the file was rewritten. No key material.
func logRepair(user, folder, kind, keyID string, err error) {
	if err != nil {
		slog.Error("mailcrypt: a key's private half does not match its public half on file, and the file could not be rewritten",
			"user", user, "folder", folder, "key", kind, "key_id", keyID, "err", err)
		return
	}
	slog.Error("mailcrypt: a key's private half did not match its public half on file; the public half was rewritten from it. Mail delivered before may be sealed to the old public half and not open",
		"user", user, "folder", folder, "key", kind, "key_id", keyID)
}
