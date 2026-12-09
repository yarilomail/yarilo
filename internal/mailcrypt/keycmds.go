package mailcrypt

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
)

// ErrNoFolderKeyFile is a folder with no key yet.
var ErrNoFolderKeyFile = errors.New("mailcrypt: the folder has no key yet")

// UserKeyInfo is what crypt user-key list shows: every key of the user and
// the active one, never key material.
type UserKeyInfo struct {
	User string `json:"user"`
	// Protection is the active key's: server, password, none, or "" without
	// a key.
	Protection string        `json:"protection"`
	Active     string        `json:"active,omitempty"`
	Keys       []UserKeyItem `json:"keys,omitempty"`
}

// UserKeyItem is one key in the list.
type UserKeyItem struct {
	Public     string `json:"public"`
	Protection string `json:"protection"`
	// Format is "reference" for a key taken from the reference's store,
	// with its curve; empty for ours.
	Format string `json:"format,omitempty"`
	Curve  string `json:"curve,omitempty"`
}

// FolderKeyInfo is what crypt folder-key list shows: never key material.
type FolderKeyInfo struct {
	Active string   `json:"active"`
	Keys   []string `json:"keys"`
	// Sharees are the users holding copies, under password.
	Sharees []string `json:"sharees,omitempty"`
	// Reference are the folder's keys taken from the reference's store,
	// among Keys.
	Reference []ReferenceKeyItem `json:"reference,omitempty"`
}

// ReferenceKeyItem is a reference key in a list: never key material.
type ReferenceKeyItem struct {
	ID         string `json:"id"`
	Curve      string `json:"curve"`
	Protection string `json:"protection"`
}

// referenceCurve names a reference key's curve, "" when its value does not
// parse.
func referenceCurve(value string) string {
	a, err := refstream.ParseKeyAttr(value)
	if err != nil {
		return ""
	}
	return refstream.CurveName(a.Curve)
}

// UserKey reports ref's user keys: each with the protection its entry
// names (MAILCRYPT §14.4), and the active one.
func (r *Ring) UserKey(ref FolderRef) (UserKeyInfo, error) {
	out := UserKeyInfo{User: ref.User}
	u, err := r.readUsers(ref)
	if err != nil || u == nil {
		return out, err
	}
	out.Active = u.Active
	if a := u.ActiveKey(); a != nil {
		out.Protection = a.Protection
	}
	for _, k := range u.Keys {
		item := UserKeyItem{Public: k.Public, Protection: k.Protection}
		if k.IsReference() {
			item.Format = keyfile.FormatReference
			if k.Protection != "server" {
				item.Curve = referenceCurve(k.Private)
			}
		}
		out.Keys = append(out.Keys, item)
	}
	return out, nil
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
		if k.IsReference() {
			out.Reference = append(out.Reference, ReferenceKeyItem{ID: k.ID, Curve: referenceCurve(k.Private), Protection: "key"})
		}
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
	userRcpt, err := r.loadUser(ref)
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

// OpenUserKeyFor opens ref's active user key by the protection its entry
// names, for a command: a password key with password (keyfile.ErrWrongPassword,
// or ErrUserKeyLocked without one), a server key with the server key
// (ErrServerKeyMissing), a none key as it is.
func (r *Ring) OpenUserKeyFor(ref FolderRef, password []byte) (age.Identity, string, error) {
	u, err := r.readUsers(ref)
	if err != nil {
		return nil, "", err
	}
	a := u.ActiveKey()
	if a == nil {
		return nil, "", ErrNoUserKey
	}
	id, err := r.openKey(FolderRef{User: ref.User, Root: ref.Root}, a, password)
	return id, a.Protection, err
}

// ExportedKey is one exported private key, in age's text form.
type ExportedKey struct {
	ID     string `json:"id"`
	Secret string `json:"secret,omitempty"`
	// NotExported says why a key is named without its secret: a key taken
	// from the reference's store is not exported (§14.2).
	NotExported string `json:"not_exported,omitempty"`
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

// ExportFolderKeys are every key of ref's folder, each opened with the user
// key it names: a public folder's with the server key, a personal one's as
// OpenUserKeyFor opens a key. The active user key must open; a key whose old
// password key does not open with password is left out.
func (r *Ring) ExportFolderKeys(ref FolderRef, password []byte) ([]ExportedKey, error) {
	f, err := keyfile.ReadFolder(ref.Dir)
	if err != nil {
		return nil, err
	}
	if f == nil || len(f.Keys) == 0 {
		return nil, ErrNoFolderKeyFile
	}
	if _, _, err := r.OpenUserKeyFor(ref, password); err != nil {
		return nil, err
	}
	out := make([]ExportedKey, 0, len(f.Keys))
	for i := range f.Keys {
		k := &f.Keys[i]
		if k.IsReference() {
			out = append(out, ExportedKey{ID: k.ID, NotExported: "reference key"})
			continue
		}
		user, err := r.namedUserKey(ref, k.User, password)
		if errors.Is(err, ErrUserKeyLocked) || errors.Is(err, keyfile.ErrWrongPassword) {
			continue
		}
		if err != nil {
			return nil, err
		}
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

// RewrapUserKey re-wraps ref's server-protected user keys to the newest
// server key, for a rotation of the server key (§14.4). An active password
// key answers ErrUserKeyLocked: only its password opens it. The caller holds
// the owner's thread lock; the keys stay, so every folder key keeps opening.
func (r *Ring) RewrapUserKey(ref FolderRef) (bool, error) {
	u, err := keyfile.ReadUser(ref.Root)
	if err != nil || u == nil {
		return false, err
	}
	if a := u.ActiveKey(); a != nil && a.Protection == "password" {
		return false, ErrUserKeyLocked
	}
	changed := false
	for i := range u.Keys {
		k := &u.Keys[i]
		if k.Protection != "server" {
			continue
		}
		if r.o.ServerRecipient == nil || len(r.o.ServerIdentities) == 0 {
			return false, ErrServerKeyMissing
		}
		if k.IsReference() {
			// Only our age layer around the reference's value moves to the
			// new server key; the value stays as the reference wrote it.
			text, err := keyfile.UnwrapText(k.Private, r.o.ServerIdentities)
			if err != nil {
				return false, err
			}
			if k.Private, err = keyfile.WrapText(text, r.o.ServerRecipient); err != nil {
				return false, err
			}
			changed = true
			continue
		}
		id, err := k.Identity(r.o.ServerIdentities)
		if err != nil {
			return false, err
		}
		if k.Private, err = keyfile.WrapIdentity(id, r.o.ServerRecipient); err != nil {
			return false, err
		}
		changed = true
	}
	if !changed {
		return false, nil
	}
	if err := keyfile.WriteUser(ref.Root, u); err != nil {
		return false, err
	}
	metricRewrapped.Inc()
	r.forget(ref)
	return true, nil
}

// ErrActiveFolderKey is a drop of the folder's active key: new mail is
// sealed to it, so a new key is made first (folder-key generate).
var ErrActiveFolderKey = errors.New("mailcrypt: the folder's active key is not dropped; generate a new one first")

// ErrNoSuchFolderKey is a drop of a key id the folder does not have.
var ErrNoSuchFolderKey = errors.New("mailcrypt: the folder has no such key")

// SealedToKeyError is a drop refused because messages are still sealed to
// the key.
type SealedToKeyError struct{ N int }

func (e *SealedToKeyError) Error() string {
	return fmt.Sprintf("mailcrypt: messages are sealed to this key: %d", e.N)
}

// DropFolderKey removes one of ref's folder keys, its private half and every
// sharee's copy, once sealed, given the key opened, counts no message sealed
// to it (MAILCRYPT §14.9). The key opens as an export opens it: under a
// password key only with password. The active key is never dropped, and an
// old key is never dropped by a re-encryption, only by this command. The
// caller holds the owner's thread lock, the one every key file rewrite and
// every first save takes, so the count and the rewrite see the same folder.
func (r *Ring) DropFolderKey(ref FolderRef, keyID string, password []byte, sealed func(age.Identity) (int, error)) error {
	f, err := keyfile.ReadFolder(ref.Dir)
	if err != nil {
		return err
	}
	if f == nil || len(f.Keys) == 0 {
		return ErrNoFolderKeyFile
	}
	if keyID == f.Active {
		return ErrActiveFolderKey
	}
	at := slices.IndexFunc(f.Keys, func(k keyfile.FolderKey) bool { return k.ID == keyID })
	if at < 0 {
		return ErrNoSuchFolderKey
	}
	k := &f.Keys[at]
	var id age.Identity
	if k.IsReference() {
		if id, err = r.refFolderKey(ref, k); err != nil {
			return fmt.Errorf("mailcrypt: reference folder key %s: %w", k.ID, err)
		}
	} else {
		user, err := r.namedUserKey(ref, k.User, password)
		if err != nil {
			return err
		}
		if id, err = k.Identity(user); err != nil {
			return fmt.Errorf("mailcrypt: folder key %s: %w", k.ID, err)
		}
	}
	n, err := sealed(id)
	if err != nil {
		return err
	}
	if n > 0 {
		return &SealedToKeyError{N: n}
	}
	f.Keys = slices.Delete(f.Keys, at, at+1)
	f.Shares = slices.DeleteFunc(f.Shares, func(sh keyfile.Share) bool { return sh.Key == keyID })
	if err := keyfile.WriteFolder(ref.Dir, f); err != nil {
		return err
	}
	r.mu.Lock()
	r.folders.removePrefix(ref.Dir)
	r.mu.Unlock()
	metricKeysDropped.Inc()
	return nil
}
