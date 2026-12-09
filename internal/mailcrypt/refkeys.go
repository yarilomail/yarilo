package mailcrypt

import (
	"crypto/ecdh"
	"errors"
	"fmt"
	"strings"
	"sync"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
)

// refIdentity is a key taken from the reference's store (§14.13), carried
// through the ring's caches beside our identities. It opens only bodies in
// the reference's format: as an age identity it unwraps nothing.
type refIdentity struct {
	key *ecdh.PrivateKey
}

func (refIdentity) Unwrap([]*age.Stanza) ([]byte, error) { return nil, age.ErrIncorrectIdentity }

// splitReference takes the reference keys out of ids.
func splitReference(ids []age.Identity) (own []age.Identity, ref []*ecdh.PrivateKey) {
	for _, id := range ids {
		if r, ok := id.(refIdentity); ok {
			ref = append(ref, r.key)
			continue
		}
		own = append(own, id)
	}
	return own, ref
}

// ErrReferenceKeyMissing is a reference user key wrapped to a reference
// global key that storage.mail_crypt.reference_keys does not hold.
var ErrReferenceKeyMissing = errors.New("mailcrypt: the reference global key this user key is wrapped to is not configured")

// sessionRef is what a session holds of the reference's password keys,
// opened at login with its password, by key id.
type sessionRef struct {
	mu   sync.Mutex
	keys map[string]*ecdh.PrivateKey
}

func (s *sessionRef) get(id string) *ecdh.PrivateKey {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys[id]
}

func (s *sessionRef) put(id string, k *ecdh.PrivateKey) {
	s.mu.Lock()
	if s.keys == nil {
		s.keys = map[string]*ecdh.PrivateKey{}
	}
	s.keys[id] = k
	s.mu.Unlock()
}

// HoldReferenceKeys opens ref's reference user keys under "password" with
// the login password and keeps them in fk, the session's store, for as long
// as it holds its own key. A key the password does not open stays locked
// (the reference's key password was another field than the login's); its
// mail answers ErrUserKeyLocked. It answers how many opened and how many
// stayed locked.
func (r *Ring) HoldReferenceKeys(ref FolderRef, password []byte, fk *FileKeys) (opened, locked int, err error) {
	if fk == nil || len(password) == 0 {
		return 0, 0, nil
	}
	u, err := r.readUsers(ref)
	if err != nil || u == nil {
		return 0, 0, err
	}
	for i := range u.Keys {
		k := &u.Keys[i]
		if !k.IsReference() || k.Protection != "password" {
			continue
		}
		key, err := r.openReferencePassword(k, password)
		if err == nil {
			fk.ref.put(k.Public, key)
			metricKeyUnwrap.WithLabelValues("reference_user", "ok").Inc()
			opened++
			continue
		}
		metricKeyUnwrap.WithLabelValues("reference_user", "locked").Inc()
		locked++
	}
	return opened, locked, nil
}

// refUserKey opens ref's reference user key id by its protection: a
// password key only from the session that opened it at login, a key wrapped
// to the reference's global key with reference_keys, a none key as it is, a
// server-wrapped none key with the server key.
func (r *Ring) refUserKey(ref FolderRef, id string) (*ecdh.PrivateKey, error) {
	u, err := r.readUsers(ref)
	if err != nil {
		return nil, err
	}
	k := u.Key(id)
	if k == nil || !k.IsReference() {
		return nil, fmt.Errorf("mailcrypt: %s has no reference user key %s", ref.User, id)
	}
	value := k.Private
	switch k.Protection {
	case "password":
		if ref.FileKeys != nil {
			if key := ref.FileKeys.ref.get(id); key != nil {
				return key, nil
			}
		}
		return nil, ErrUserKeyLocked
	case "server":
		if len(r.o.ServerIdentities) == 0 {
			return nil, ErrServerKeyMissing
		}
		if value, err = keyfile.UnwrapText(value, r.o.ServerIdentities); err != nil {
			return nil, err
		}
	case "none", "key":
	default:
		return nil, fmt.Errorf("mailcrypt: reference user key protection %q", k.Protection)
	}
	a, err := refstream.ParseKeyAttr(value)
	if err != nil {
		return nil, err
	}
	var wrap *ecdh.PrivateKey
	if a.Protection == refstream.ProtectKey {
		for _, g := range r.o.ReferenceKeys {
			if gid, err := refstream.KeyIDHex(g.PublicKey()); err == nil && gid == a.WrapID {
				wrap = g
				break
			}
		}
		if wrap == nil {
			return nil, ErrReferenceKeyMissing
		}
	}
	return a.Open(nil, wrap)
}

// refFolderKey opens a reference folder key with the reference user key it
// is wrapped to.
func (r *Ring) refFolderKey(ref FolderRef, k *keyfile.FolderKey) (age.Identity, error) {
	user, err := r.refUserKey(ref, k.User)
	if err != nil {
		return nil, err
	}
	a, err := refstream.ParseKeyAttr(k.Private)
	if err != nil {
		return nil, err
	}
	key, err := a.Open(nil, user)
	if err != nil {
		return nil, err
	}
	return refIdentity{key: key}, nil
}

// refLocked reports whether err leaves a reference key locked rather than
// failing the folder: its password not given at login, or its global key not
// configured.
func refLocked(err error) bool {
	return errors.Is(err, ErrUserKeyLocked) || errors.Is(err, ErrReferenceKeyMissing) || errors.Is(err, ErrServerKeyMissing)
}

// SessionFileKeys is a session's store, made when it unlocks its user key
// with the login password, holding the reference's password keys that
// password opens (Ring.HoldReferenceKeys).
func (l *Layer) SessionFileKeys(ref FolderRef, password []byte) *FileKeys {
	fk := NewFileKeys()
	if r := l.readRing(); r != nil {
		if _, _, err := r.HoldReferenceKeys(ref, password, fk); err != nil {
			countUnwrapFailed("reference_user", err)
		}
	}
	return fk
}

// GlobalReferenceKeys are the reference's global keys the layer holds
// (reference_keys).
func (l *Layer) GlobalReferenceKeys() []*ecdh.PrivateKey {
	if l == nil {
		return nil
	}
	return l.opts().ReferenceKeys
}

// OpenReferenceUserKeys opens a user's reference keys in memory, for a copy
// out of the reference's store (§14.13): the user keys by their
// protection, with globals for those wrapped to a global key, then every
// folder key and copy wrapped to them. A user with a key under a password
// answers ErrUserKeyLocked: a copy has no login, so it skips such a user.
func OpenReferenceUserKeys(userKeys map[string]string, folderKeys []string, globals []*ecdh.PrivateKey) ([]*ecdh.PrivateKey, error) {
	users := map[string]*ecdh.PrivateKey{}
	for id, value := range userKeys {
		a, err := refstream.ParseKeyAttr(value)
		if err != nil {
			return nil, fmt.Errorf("mailcrypt: reference user key %s: %w", id, err)
		}
		var wrap *ecdh.PrivateKey
		switch a.Protection {
		case refstream.ProtectPassword:
			return nil, ErrUserKeyLocked
		case refstream.ProtectKey:
			for _, g := range globals {
				if gid, err := refstream.KeyIDHex(g.PublicKey()); err == nil && gid == a.WrapID {
					wrap = g
				}
			}
			if wrap == nil {
				return nil, ErrReferenceKeyMissing
			}
		}
		k, err := a.Open(nil, wrap)
		if err != nil {
			return nil, fmt.Errorf("mailcrypt: reference user key %s: %w", id, err)
		}
		users[a.ID] = k
	}
	var out []*ecdh.PrivateKey
	for _, value := range folderKeys {
		a, err := refstream.ParseKeyAttr(value)
		if err != nil {
			return nil, err
		}
		var wrap *ecdh.PrivateKey
		if a.Protection == refstream.ProtectKey {
			if wrap = users[a.WrapID]; wrap == nil {
				// A copy wrapped to another user's key, or a key of a user key
				// this dict does not hold: it opens nothing of this user's.
				continue
			}
		}
		k, err := a.Open(nil, wrap)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	for _, k := range users {
		out = append(out, k)
	}
	return out, nil
}

// openReferencePassword opens a reference user key under "password": the
// value as the reference wrote it, or the value our password wrapping holds
// once a password change carried it (§14.2). keyfile.ErrWrongPassword when
// password does not open it.
func (r *Ring) openReferencePassword(k *keyfile.UserKey, password []byte) (*ecdh.PrivateKey, error) {
	value, err := r.referenceValue(k, password)
	if err != nil {
		return nil, err
	}
	a, err := refstream.ParseKeyAttr(value)
	if err != nil {
		return nil, err
	}
	return a.Open(nil, nil)
}

// referenceValue is a reference user key's value unprotected, by the
// protection its record names: a password one opened with password, a
// server one with the server key, a none one as it is. A "key" one, wrapped
// to the reference's global key, stays as it is and is not asked for here.
func (r *Ring) referenceValue(k *keyfile.UserKey, password []byte) (string, error) {
	switch k.Protection {
	case "password":
		if !strings.HasPrefix(k.Private, "2:") {
			r.derive <- struct{}{}
			defer func() { <-r.derive }()
			return keyfile.UnwrapTextWithPassword(k.Private, password)
		}
		a, err := refstream.ParseKeyAttr(k.Private)
		if err != nil {
			return "", err
		}
		r.derive <- struct{}{}
		key, err := a.Open(password, nil)
		<-r.derive
		if errors.Is(err, refstream.ErrKeyIDMismatch) || errors.Is(err, refstream.ErrPasswordNeeded) {
			return "", keyfile.ErrWrongPassword
		}
		if err != nil {
			return "", err
		}
		return refstream.NoneAttr(key)
	case "server":
		if len(r.o.ServerIdentities) == 0 {
			return "", ErrServerKeyMissing
		}
		return keyfile.UnwrapText(k.Private, r.o.ServerIdentities)
	case "none":
		return k.Private, nil
	}
	return "", fmt.Errorf("mailcrypt: reference user key protection %q", k.Protection)
}

// rewrapReference keeps a reference user key's value under password when
// one is given, else under the server key, else unwrapped for the METADATA
// dict: our layer around the reference's value, which keeps its format and
// its mark (§14.2).
func (r *Ring) rewrapReference(k *keyfile.UserKey, value string, password []byte) error {
	var err error
	switch {
	case len(password) > 0:
		r.derive <- struct{}{}
		k.Private, err = keyfile.WrapTextWithPassword(value, password)
		<-r.derive
		k.Protection = "password"
	case r.o.ServerRecipient != nil:
		k.Private, err = keyfile.WrapText(value, r.o.ServerRecipient)
		k.Protection = "server"
	default:
		k.Private, k.Protection = value, "none"
	}
	return err
}
