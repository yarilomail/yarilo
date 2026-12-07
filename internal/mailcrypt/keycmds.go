package mailcrypt

import (
	"errors"
	"fmt"
	"sort"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

// ErrNoFolderKeyFile is a folder with no key yet.
var ErrNoFolderKeyFile = errors.New("mailcrypt: the folder has no key yet")

// UserKeyInfo is what crypt user-key list shows: never key material.
type UserKeyInfo struct {
	User       string `json:"user"`
	Protection string `json:"protection"` // server, password, none, or "" without a key
	Public     string `json:"public,omitempty"`
}

// FolderKeyInfo is what crypt folder-key list shows: never key material.
type FolderKeyInfo struct {
	Active string   `json:"active"`
	Keys   []string `json:"keys"`
	// Sharees are the users holding copies, under password.
	Sharees []string `json:"sharees,omitempty"`
}

// UserKey reports ref's user key: its protection is the one its file names
// (MAILCRYPT §14.4), under none the dict's.
func (r *Ring) UserKey(ref FolderRef) (UserKeyInfo, error) {
	out := UserKeyInfo{User: ref.User}
	u, err := keyfile.ReadUser(ref.Root)
	if err != nil {
		return out, err
	}
	if u != nil {
		out.Protection, out.Public = u.Protection, u.Public
		return out, nil
	}
	if r.o.Store != nil {
		id, _, err := r.loadUserFromStore(ref)
		if err != nil || id == nil {
			return out, err
		}
		out.Protection, out.Public = "none", keyfile.RecipientString(recipientOf(id))
	}
	return out, nil
}

func (r *Ring) loadUserFromStore(ref FolderRef) (age.Identity, age.Recipient, error) {
	text, ok, err := r.o.Store.Get(ref.User)
	if err != nil || !ok {
		return nil, nil, err
	}
	id, err := parseIdentity(text)
	if err != nil {
		return nil, nil, err
	}
	return id, recipientOf(id), nil
}

// FolderKeys reports dir's keys, nil without a key file.
func (r *Ring) FolderKeys(dir string) (*FolderKeyInfo, error) {
	f, err := keyfile.ReadFolder(dir)
	if err != nil || f == nil || len(f.Keys) == 0 {
		return nil, err
	}
	out := &FolderKeyInfo{Active: f.Active}
	for _, k := range f.Keys {
		out.Keys = append(out.Keys, k.ID)
	}
	seen := map[string]bool{}
	for _, sh := range f.Shares {
		if !seen[sh.Grantee] {
			seen[sh.Grantee] = true
			out.Sharees = append(out.Sharees, sh.Grantee)
		}
	}
	sort.Strings(out.Sharees)
	return out, nil
}

// GenerateFolderKey makes a new active key for ref's folder, keeping the old
// ones for reading, with copies for its readers under password (§14.7,
// §14.8). Wrapping needs public keys only, so it runs in every mode. The
// caller holds the owner's thread lock.
func (r *Ring) GenerateFolderKey(ref FolderRef) (string, error) {
	f, err := keyfile.ReadFolder(ref.Dir)
	if err != nil {
		return "", err
	}
	_, userRcpt, err := r.loadUser(ref)
	if err != nil {
		return "", err
	}
	if userRcpt == nil {
		if userRcpt, err = r.makeUser(ref); err != nil {
			return "", err
		}
	}
	if f == nil {
		f = &keyfile.Folder{}
	}
	if err := r.addFolderKey(ref, f, userRcpt, "folder", ReasonCommand); err != nil {
		return "", err
	}
	return f.Active, nil
}

// OpenUserKeyFor opens ref's user key by the protection its file names, for a
// command: a password key with password (keyfile.ErrWrongPassword, or
// ErrPasswordRequired without one), a server key with the server key
// (ErrServerKeyMissing), a none key from the dict.
func (r *Ring) OpenUserKeyFor(ref FolderRef, password []byte) (age.Identity, string, error) {
	u, err := keyfile.ReadUser(ref.Root)
	if err != nil {
		return nil, "", err
	}
	if u == nil {
		if r.o.Store != nil {
			id, _, err := r.loadUserFromStore(ref)
			if err != nil {
				return nil, "", err
			}
			if id != nil {
				return id, "none", nil
			}
		}
		return nil, "", ErrNoUserKey
	}
	switch u.Protection {
	case "password":
		if len(password) == 0 {
			return nil, u.Protection, ErrUserKeyLocked
		}
		r.derive <- struct{}{}
		defer func() { <-r.derive }()
		id, err := u.IdentityWithPassword(password)
		return id, u.Protection, err
	case "server":
		if len(r.o.ServerIdentities) == 0 {
			return nil, u.Protection, ErrServerKeyMissing
		}
		id, err := u.Identity(r.o.ServerIdentities)
		return id, u.Protection, err
	}
	return nil, u.Protection, fmt.Errorf("mailcrypt: user key protection %q", u.Protection)
}

// ExportedKey is one exported private key, in age's text form.
type ExportedKey struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

// ExportUserKey is ref's user key, opened as OpenUserKeyFor opens it.
func (r *Ring) ExportUserKey(ref FolderRef, password []byte) (ExportedKey, error) {
	id, _, err := r.OpenUserKeyFor(ref, password)
	if err != nil {
		return ExportedKey{}, err
	}
	text, ok := id.(fmt.Stringer)
	if !ok {
		return ExportedKey{}, fmt.Errorf("mailcrypt: user key %T has no text form", id)
	}
	return ExportedKey{ID: keyfile.RecipientString(recipientOf(id)), Secret: text.String()}, nil
}

// ExportFolderKeys are every key of ref's folder: a public folder's open with
// the server key, a personal one's with the owner's user key, opened as
// OpenUserKeyFor opens it.
func (r *Ring) ExportFolderKeys(ref FolderRef, password []byte) ([]ExportedKey, error) {
	f, err := keyfile.ReadFolder(ref.Dir)
	if err != nil {
		return nil, err
	}
	if f == nil || len(f.Keys) == 0 {
		return nil, ErrNoFolderKeyFile
	}
	user, _, err := r.OpenUserKeyFor(ref, password)
	if err != nil {
		return nil, err
	}
	out := make([]ExportedKey, 0, len(f.Keys))
	for i := range f.Keys {
		k := &f.Keys[i]
		id, err := k.Identity(user)
		if err != nil {
			return nil, fmt.Errorf("mailcrypt: folder key %s: %w", k.ID, err)
		}
		text, ok := id.(fmt.Stringer)
		if !ok {
			return nil, fmt.Errorf("mailcrypt: folder key %T has no text form", id)
		}
		out = append(out, ExportedKey{ID: k.ID, Secret: text.String()})
	}
	return out, nil
}

// RewrapUserKey re-wraps ref's server-protected user key to the newest server
// key, for a rotation of the server key (§14.4). A password key answers
// ErrUserKeyLocked: only its password opens it. The caller holds the owner's
// thread lock; the key stays, so every folder key keeps opening.
func (r *Ring) RewrapUserKey(ref FolderRef) (bool, error) {
	u, err := keyfile.ReadUser(ref.Root)
	if err != nil || u == nil {
		return false, err
	}
	switch u.Protection {
	case "password":
		return false, ErrUserKeyLocked
	case "server":
	default:
		return false, nil
	}
	if r.o.ServerRecipient == nil || len(r.o.ServerIdentities) == 0 {
		return false, ErrServerKeyMissing
	}
	id, err := u.Identity(r.o.ServerIdentities)
	if err != nil {
		return false, err
	}
	wrapped, err := keyfile.WrapIdentity(id, r.o.ServerRecipient)
	if err != nil {
		return false, err
	}
	if err := keyfile.WriteUser(ref.Root, &keyfile.User{Version: u.Version, Protection: "server", Public: u.Public, Private: wrapped}); err != nil {
		return false, err
	}
	metricRewrapped.Inc()
	r.forget(ref)
	return true, nil
}
