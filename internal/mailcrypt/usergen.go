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
	// Folders and Copies count the key files and copies re-wrapped.
	Folders, Copies int
}

// GenerateUserKey makes a new user key for ref, as the reference's
// generate -U does. Without rw the caller holds the owner's thread lock; with
// it each step takes the lock it needs through rw's holds: the own folders'
// next wrappings, each other owner's copies, the user key file with the
// promotion of the own folders, then each other owner's promotion.
//
// Under password the key is wrapped with password, which is required
// (ErrPasswordRequired). Without rewrap the old key is simply replaced: its
// folders get a new active key at their next save (§14.3), and mail sealed
// before stays with the old key, which under password is the reset-password
// case. With rewrap the old key is opened first (under password with the same
// password: keyfile.ErrWrongPassword otherwise), every folder key and copy
// under rw gains a wrapping to the new key, the user key file is written, and
// then the wrappings are promoted. A crash at any point leaves every key
// opening with whichever user key the file holds.
func (r *Ring) GenerateUserKey(ref FolderRef, password []byte, rw *RewrapDirs) (GeneratedUserKey, error) {
	mode := r.mode(ref)
	if mode == "password" && len(password) == 0 {
		return GeneratedUserKey{}, ErrPasswordRequired
	}
	if mode == "server" && r.o.ServerRecipient == nil {
		return GeneratedUserKey{}, ErrServerKeyMissing
	}
	var old age.Identity
	if rw != nil {
		err := hold(rw.HoldOwn, func() error {
			var err error
			old, err = r.openStoredUserKey(ref, password)
			return err
		})
		if err != nil {
			return GeneratedUserKey{}, err
		}
	}
	id, pub, err := keyfile.NewIdentity(r.o.KeyType)
	if err != nil {
		return GeneratedUserKey{}, err
	}
	next := recipientOf(id)
	out := GeneratedUserKey{Protection: mode}
	if rw == nil || old == nil {
		if err := r.storeUserKey(ref, id, pub, password); err != nil {
			return out, err
		}
		metricKeysGenerated.WithLabelValues("user", ReasonCommand).Inc()
		r.forget(ref)
		return out, nil
	}
	err = hold(rw.HoldOwn, func() error {
		for _, dir := range rw.Own {
			wrote, err := r.addNextWrapping(dir, old, next, pub)
			if err != nil {
				return err
			}
			if wrote {
				out.Folders++
			}
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	for _, sd := range rw.Shared {
		err := hold(sd.Hold, func() error {
			n, err := r.addNextShare(sd.Dir, ref.User, old, next)
			out.Copies += n
			return err
		})
		if err != nil {
			return out, err
		}
	}
	err = hold(rw.HoldOwn, func() error {
		if err := r.storeUserKey(ref, id, pub, password); err != nil {
			return err
		}
		metricKeysGenerated.WithLabelValues("user", ReasonCommand).Inc()
		r.forget(ref)
		for _, dir := range rw.Own {
			if err := promoteFolder(dir, ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	for _, sd := range rw.Shared {
		if err := hold(sd.Hold, func() error { return promoteFolder(sd.Dir, ref.User) }); err != nil {
			return out, err
		}
	}
	metricRewrapped.Add(float64(out.Folders + out.Copies))
	r.forget(ref)
	return out, nil
}

// openStoredUserKey opens ref's present key by the protection its file names.
func (r *Ring) openStoredUserKey(ref FolderRef, password []byte) (age.Identity, error) {
	if r.mode(ref) == "none" {
		id, _, err := r.loadUser(ref)
		return id, err
	}
	u, err := keyfile.ReadUser(ref.Root)
	if err != nil || u == nil {
		return nil, err
	}
	switch u.Protection {
	case "password":
		r.derive <- struct{}{}
		defer func() { <-r.derive }()
		return u.IdentityWithPassword(password)
	case "server":
		if len(r.o.ServerIdentities) == 0 {
			return nil, ErrServerKeyMissing
		}
		return u.Identity(r.o.ServerIdentities)
	}
	return nil, fmt.Errorf("mailcrypt: user key protection %q", u.Protection)
}

// storeUserKey keeps id where ref's mode says, replacing the present key.
func (r *Ring) storeUserKey(ref FolderRef, id age.Identity, pub string, password []byte) error {
	switch r.mode(ref) {
	case "password":
		r.derive <- struct{}{}
		wrapped, err := keyfile.WrapIdentityWithPassword(id, password)
		<-r.derive
		if err != nil {
			return err
		}
		return keyfile.WriteUser(ref.Root, &keyfile.User{Protection: "password", Public: pub, Private: wrapped})
	case "none":
		if r.o.Store == nil {
			return errors.New("mailcrypt: user_key none without a METADATA dict")
		}
		text, ok := id.(fmt.Stringer)
		if !ok {
			return fmt.Errorf("mailcrypt: user key %T has no text form", id)
		}
		return r.o.Store.Set(ref.User, text.String())
	default:
		wrapped, err := keyfile.WrapIdentity(id, r.o.ServerRecipient)
		if err != nil {
			return err
		}
		return keyfile.WriteUser(ref.Root, &keyfile.User{Protection: "server", Public: pub, Private: wrapped})
	}
}

// addNextWrapping gives every key of dir's folder a wrapping to next; it
// reports whether the folder has a key file to rewrite.
func (r *Ring) addNextWrapping(dir string, old age.Identity, next age.Recipient, nextPub string) (bool, error) {
	f, err := keyfile.ReadFolder(dir)
	if err != nil || f == nil || len(f.Keys) == 0 {
		return false, err
	}
	for i := range f.Keys {
		k := &f.Keys[i]
		id, err := k.Identity(old)
		if err != nil {
			return false, fmt.Errorf("mailcrypt: folder key %s in %s: %w", k.ID, dir, err)
		}
		if k.Next, err = keyfile.WrapIdentity(id, next); err != nil {
			return false, err
		}
		k.NextUser = nextPub
	}
	return true, keyfile.WriteFolder(dir, f)
}

// addNextShare gives grantee's copies in dir a wrapping to next; it reports
// how many.
func (r *Ring) addNextShare(dir, grantee string, old age.Identity, next age.Recipient) (int, error) {
	f, err := keyfile.ReadFolder(dir)
	if err != nil || f == nil {
		return 0, err
	}
	n := 0
	for i := range f.Shares {
		sh := &f.Shares[i]
		if sh.Grantee != grantee || sh.Wrap != keyfile.WrapUser {
			continue
		}
		id, err := keyfile.UnwrapShare(*sh, old)
		if err != nil {
			return n, fmt.Errorf("mailcrypt: copy of %s in %s: %w", sh.Key, dir, err)
		}
		if sh.Next, err = keyfile.WrapIdentity(id, next); err != nil {
			return n, err
		}
		n++
	}
	if n == 0 {
		return 0, nil
	}
	return n, keyfile.WriteFolder(dir, f)
}

// promoteFolder makes the next wrappings in dir the keys' own: every key's
// when grantee is "", else grantee's copies.
func promoteFolder(dir, grantee string) error {
	f, err := keyfile.ReadFolder(dir)
	if err != nil || f == nil {
		return err
	}
	if grantee == "" {
		for i := range f.Keys {
			f.Keys[i].Promote()
		}
	} else {
		for i := range f.Shares {
			if f.Shares[i].Grantee == grantee {
				f.Shares[i].PromoteShare()
			}
		}
	}
	return keyfile.WriteFolder(dir, f)
}

// forget drops what this process keeps of ref's user key.
func (r *Ring) forget(ref FolderRef) {
	r.mu.Lock()
	r.users.remove(ref.Root)
	r.unlocked.remove(ref.Root)
	r.userFiles.remove(ref.Root)
	r.mu.Unlock()
}
