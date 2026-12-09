package mailcrypt

import (
	"errors"
	"fmt"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// ErrPasswordRequired is crypt user-key generate under password without the
// password that is to protect the new key (MAILCRYPT §14.8).
var ErrPasswordRequired = errors.New("mailcrypt: password mode: send the password that will protect the key")

// ErrServerKeyMissing is a key whose protection needs the server key, with no
// server key configured.
var ErrServerKeyMissing = errors.New("mailcrypt: the server key is not mounted")

// RewrapDirs names the key files user-key generate --rewrap-folders rewrites
// and the lock each step takes (mailbox.KeyRewrap).
type RewrapDirs = mailbox.KeyRewrap

func hold(h func(func() error) error, fn func() error) error {
	if h == nil {
		return fn()
	}
	return h(fn)
}

// GeneratedUserKey is what GenerateUserKey reports.
type GeneratedUserKey struct {
	Protection string
	// Folders and Copies count the folder keys and copies re-wrapped to the
	// active key; Locked those left because their user key did not open.
	Folders, Copies, Locked int
}

// rewrapSeam runs after each key file a re-wrap rewrites, for a test that
// stops the run there or writes into the account in the middle of it.
var rewrapSeam func(dir string) error

// GenerateUserKey adds a new user key for ref and makes it active, as the
// reference's generate -U does: every old key stays, so a folder key wrapped
// to one keeps opening (MAILCRYPT §14.2). Under password the key is wrapped
// with password, which is required. Without rw the caller holds the owner's
// thread lock, and each folder gets a key of the new user key at its next
// save (§14.3). With rw the key is added under rw.HoldOwn and then
// RewrapFolders runs.
func (r *Ring) GenerateUserKey(ref FolderRef, password []byte, rw *RewrapDirs) (GeneratedUserKey, error) {
	out := GeneratedUserKey{Protection: r.mode(ref)}
	add := func() error {
		_, err := r.addUserKey(ref, password)
		if err == nil {
			metricKeysGenerated.WithLabelValues("user", ReasonCommand).Inc()
		}
		return err
	}
	if rw == nil {
		return out, add()
	}
	if err := hold(rw.HoldOwn, add); err != nil {
		return out, err
	}
	g, err := r.RewrapFolders(ref, password, rw)
	g.Protection = out.Protection
	return g, err
}

// RewrapFolders re-wraps every folder key of ref's user, and the user's
// copies in other owners' folders, to the user's active key: each key file
// under its owner's lock, one at a time, never one lock inside another. The
// folders are listed after the active key is in place, so a folder made
// during the run is wrapped to it already. A key whose user key does not open
// (an old password key) is left and counted. A stopped run is run again: it
// re-wraps what is left.
func (r *Ring) RewrapFolders(ref FolderRef, password []byte, rw *RewrapDirs) (GeneratedUserKey, error) {
	var out GeneratedUserKey
	var active string
	var activeRcpt age.Recipient
	err := hold(rw.HoldOwn, func() error {
		u, err := r.readUsers(ref)
		if err != nil {
			return err
		}
		a := u.ActiveKey()
		if a == nil {
			return ErrNoUserKey
		}
		active = a.Public
		activeRcpt, err = a.Recipient()
		return err
	})
	if err != nil {
		return out, err
	}
	var own []string
	if rw.Own != nil {
		if own, err = rw.Own(); err != nil {
			return out, err
		}
	}
	for _, dir := range own {
		err := hold(rw.HoldOwn, func() error {
			n, locked, err := r.rewrapFolderKeys(ref, password, dir, active, activeRcpt)
			out.Folders += n
			out.Locked += locked
			return err
		})
		if err != nil {
			return out, err
		}
		if rewrapSeam != nil {
			if err := rewrapSeam(dir); err != nil {
				return out, err
			}
		}
	}
	var shared []mailbox.KeyDir
	if rw.Shared != nil {
		if shared, err = rw.Shared(); err != nil {
			return out, err
		}
	}
	for _, sd := range shared {
		err := hold(sd.Hold, func() error {
			n, locked, err := r.rewrapCopies(ref, password, sd.Dir, active, activeRcpt)
			out.Copies += n
			out.Locked += locked
			return err
		})
		if err != nil {
			return out, err
		}
		if rewrapSeam != nil {
			if err := rewrapSeam(sd.Dir); err != nil {
				return out, err
			}
		}
	}
	metricRewrapped.Add(float64(out.Folders + out.Copies))
	return out, nil
}

// rewrapFolderKeys re-wraps the keys of dir's folder that are not on the
// active user key; it reports how many, and how many it left locked.
func (r *Ring) rewrapFolderKeys(ref FolderRef, password []byte, dir, active string, to age.Recipient) (int, int, error) {
	f, err := keyfile.ReadFolder(dir)
	if err != nil || f == nil {
		return 0, 0, err
	}
	n, locked := 0, 0
	for i := range f.Keys {
		k := &f.Keys[i]
		if k.User == active || k.IsReference() {
			// A reference key stays wrapped as the reference wrapped it.
			continue
		}
		user, err := r.namedUserKey(ref, k.User, password)
		if errors.Is(err, ErrUserKeyLocked) || errors.Is(err, keyfile.ErrWrongPassword) {
			locked++
			continue
		}
		if err != nil {
			return n, locked, err
		}
		id, err := k.Identity(user)
		if err != nil {
			return n, locked, fmt.Errorf("mailcrypt: folder key %s in %s: %w", k.ID, dir, err)
		}
		if k.Private, err = keyfile.WrapIdentity(id, to); err != nil {
			return n, locked, err
		}
		k.User = active
		n++
	}
	if n == 0 {
		return 0, locked, nil
	}
	return n, locked, keyfile.WriteFolder(dir, f)
}

// rewrapCopies re-wraps ref's user's copies in another owner's dir that are
// not on the user's active key.
func (r *Ring) rewrapCopies(ref FolderRef, password []byte, dir, active string, to age.Recipient) (int, int, error) {
	f, err := keyfile.ReadFolder(dir)
	if err != nil || f == nil {
		return 0, 0, err
	}
	n, locked := 0, 0
	for i := range f.Shares {
		sh := &f.Shares[i]
		if sh.Grantee != ref.User || sh.Wrap != keyfile.WrapUser || sh.User == active {
			continue
		}
		user, err := r.namedUserKey(ref, sh.User, password)
		if errors.Is(err, ErrUserKeyLocked) || errors.Is(err, keyfile.ErrWrongPassword) {
			locked++
			continue
		}
		if err != nil {
			return n, locked, err
		}
		id, err := f.UnwrapShare(*sh, user)
		if err != nil {
			return n, locked, fmt.Errorf("mailcrypt: copy of %s in %s: %w", sh.Key, dir, err)
		}
		if sh.Private, err = keyfile.WrapIdentity(id, to); err != nil {
			return n, locked, err
		}
		sh.User = active
		n++
	}
	if n == 0 {
		return 0, locked, nil
	}
	return n, locked, keyfile.WriteFolder(dir, f)
}

// namedUserKey opens ref's user key with public half pub ("" for a key file
// written before the name was recorded: the first key the user had), with
// password for a password key.
func (r *Ring) namedUserKey(ref FolderRef, pub string, password []byte) (age.Identity, error) {
	u, err := r.readUsers(ref)
	if err != nil {
		return nil, err
	}
	var k *keyfile.UserKey
	if pub == "" {
		if len(u.Keys) > 0 {
			k = &u.Keys[0]
		}
	} else {
		k = u.Key(pub)
	}
	if k == nil {
		return nil, fmt.Errorf("mailcrypt: %s has no user key %q", ref.User, pub)
	}
	return r.openKey(FolderRef{User: ref.User, Root: ref.Root}, k, password)
}

// SetRewrapSeamForTest makes every re-wrap call f after each key file it
// rewrites; an error from f stops the run there. nil stops it. Tests only.
func SetRewrapSeamForTest(f func(dir string) error) { rewrapSeam = f }

// forget drops what this process keeps of ref's user keys.
func (r *Ring) forget(ref FolderRef) {
	r.mu.Lock()
	r.users.removePrefix(ref.Root + "\x00")
	r.unlocked.remove(ref.Root)
	r.userFiles.remove(ref.Root)
	r.mu.Unlock()
}
