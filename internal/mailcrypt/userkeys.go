package mailcrypt

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

// readUsers is every key of ref's user: the user key file when there is one,
// whatever user_key says, else the METADATA dict's entry, where none keys
// live; nil when the user has none. A key is read by the protection its entry
// names (§14.4). The file is read again only when its size or mtime moved, so
// a save or a delivery reads no file it did not read before.
func (r *Ring) readUsers(ref FolderRef) (*keyfile.User, error) {
	st, err := os.Stat(filepath.Join(ref.Root, keyfile.UserFile))
	switch {
	case err == nil:
		r.mu.Lock()
		e, ok := r.userFiles.get(ref.Root)
		r.mu.Unlock()
		if ok && e.mtime.Equal(st.ModTime()) && e.size == st.Size() {
			return e.u.Clone(), nil
		}
		u, err := keyfile.ReadUser(ref.Root)
		if err != nil || u == nil {
			return u, err
		}
		r.mu.Lock()
		r.userFiles.put(ref.Root, userFileEntry{mtime: st.ModTime(), size: st.Size(), u: u.Clone()})
		r.mu.Unlock()
		return u, nil
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	if r.o.Store == nil {
		return nil, nil
	}
	text, ok, err := r.o.Store.Get(ref.User)
	if err != nil || !ok {
		return nil, err
	}
	return keyfile.ParseUser(text)
}

// writeUsers keeps u where its active key's protection says: a none key in
// the METADATA dict, whose commit is awaited, and never on the mail volume, so
// the user key file then goes; any other in the user key file.
func (r *Ring) writeUsers(ref FolderRef, u *keyfile.User) error {
	if a := u.ActiveKey(); a == nil || a.Protection != "none" {
		return keyfile.WriteUser(ref.Root, u)
	}
	if r.o.Store == nil {
		return errors.New("mailcrypt: user_key none without a METADATA dict")
	}
	text, err := u.Format()
	if err != nil {
		return err
	}
	if err := r.o.Store.Set(ref.User, text); err != nil {
		return err
	}
	return keyfile.RemoveUser(ref.Root)
}

// addUserKey makes a new key for ref's user, wrapped as ref's mode says (with
// password under password), adds it to the user's keys as the active one and
// keeps every other (MAILCRYPT §14.2). The caller holds the owner's thread
// lock.
func (r *Ring) addUserKey(ref FolderRef, password []byte) (age.Identity, error) {
	mode := r.mode(ref)
	if mode == "password" && len(password) == 0 {
		return nil, ErrPasswordRequired
	}
	if mode == "server" && r.o.ServerRecipient == nil {
		return nil, ErrServerKeyMissing
	}
	u, err := r.readUsers(ref)
	if err != nil {
		return nil, err
	}
	if u == nil {
		u = &keyfile.User{}
	}
	id, pub, err := keyfile.NewIdentity(r.o.KeyType)
	if err != nil {
		return nil, err
	}
	if err := keyfile.CheckPair(id, pub); err != nil {
		return nil, fmt.Errorf("mailcrypt: %s, new user key: %w", ref.User, err)
	}
	k := keyfile.UserKey{Protection: mode, Public: pub}
	switch mode {
	case "password":
		r.derive <- struct{}{}
		k.Private, err = keyfile.WrapIdentityWithPassword(id, password)
		<-r.derive
	case "none":
		text, ok := id.(fmt.Stringer)
		if !ok {
			return nil, fmt.Errorf("mailcrypt: user key %T has no text form", id)
		}
		k.Private = text.String()
	default:
		k.Private, err = keyfile.WrapIdentity(id, r.o.ServerRecipient)
	}
	if err != nil {
		return nil, err
	}
	u.Add(k)
	if err := r.writeUsers(ref, u); err != nil {
		return nil, err
	}
	r.forget(ref)
	return id, nil
}

// openKey opens one of ref's user keys by its own protection (§14.4): a
// server key with the server key, a none key as it is, a password key with
// password, or the session's key when it is that key; otherwise
// ErrUserKeyLocked.
func (r *Ring) openKey(ref FolderRef, k *keyfile.UserKey, password []byte) (age.Identity, error) {
	switch k.Protection {
	case "server":
		if len(r.o.ServerIdentities) == 0 {
			return nil, ErrServerKeyMissing
		}
		return k.Identity(r.o.ServerIdentities)
	case "none":
		return k.IdentityNone()
	case "password":
		if ref.Key != nil && keyfile.RecipientString(recipientOf(ref.Key)) == k.Public {
			return ref.Key, nil
		}
		if len(password) == 0 {
			return nil, ErrUserKeyLocked
		}
		r.derive <- struct{}{}
		defer func() { <-r.derive }()
		return k.IdentityWithPassword(password)
	}
	return nil, fmt.Errorf("mailcrypt: user key protection %q", k.Protection)
}

// userIdentityFor is the user key with public half pub, the active one for
// "", unwrapped, from the cache while it is fresh. A folder key or a copy
// names the user key it is wrapped to, and opens with that one (§14.2).
// Under password only the session's key opens: another answers
// ErrUserKeyLocked, never one another session left in this process (§14.4).
func (r *Ring) userIdentityFor(ref FolderRef, pub string) (age.Identity, error) {
	if ref.Key != nil && (pub == "" || keyfile.RecipientString(recipientOf(ref.Key)) == pub) {
		return ref.Key, nil
	}
	cacheKey := ref.Root + "\x00" + pub
	r.mu.Lock()
	id, ok := r.users.get(cacheKey)
	if !ok && pub != "" {
		// The active key, cached as such, is usually the one named.
		if a, aok := r.users.get(ref.Root + "\x00"); aok && keyfile.RecipientString(recipientOf(a)) == pub {
			id, ok = a, true
		}
	}
	r.mu.Unlock()
	if ok {
		return id, nil
	}
	u, err := r.readUsers(ref)
	if err != nil {
		metricKeyUnwrap.WithLabelValues("user", "failed").Inc()
		return nil, err
	}
	want := pub
	if want == "" {
		want = u.Active
	}
	k := u.Key(want)
	if k == nil {
		if pub == "" {
			return nil, fmt.Errorf("mailcrypt: %s has no user key", ref.User)
		}
		return nil, fmt.Errorf("mailcrypt: %s has no user key %s", ref.User, pub)
	}
	if k.Protection == "password" {
		// Only the session's own key opens a password key, never one another
		// session left in this process (§14.4).
		return nil, ErrUserKeyLocked
	}
	id, err = r.openKey(ref, k, nil)
	if m := mismatched(id, err); m != nil {
		metricKeyUnwrap.WithLabelValues("user", "public_mismatch").Inc()
		if err = r.repairUserPublic(ref, k.Public, m); err == nil {
			id = m
		} else {
			err = errors.Join(keyfile.ErrPublicMismatch, err)
		}
	}
	if err != nil {
		countUnwrapFailed("user", err)
		return nil, fmt.Errorf("mailcrypt: %s, user key: %w", ref.User, err)
	}
	metricKeyUnwrap.WithLabelValues("user", "ok").Inc()
	r.mu.Lock()
	r.users.put(cacheKey, id)
	r.mu.Unlock()
	return id, nil
}

// ActiveUserKey is the public half of ref's active user key, "" without one.
func (r *Ring) ActiveUserKey(ref FolderRef) (string, error) {
	u, err := r.readUsers(ref)
	if err != nil || u == nil {
		return "", err
	}
	return u.Active, nil
}
