package mailcrypt

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// ErrNoFolderKey refuses a seal into a folder that has no key yet: the caller
// makes the key first, under the owner's thread lock (§14.3). A folder view
// never falls back to plaintext.
var ErrNoFolderKey = errors.New("mailcrypt: the folder has no key yet")

// FolderRef names where a folder's keys live: the owner, the account's store
// root (the user key file) and the folder's directory (the folder key file).
type FolderRef struct {
	User string
	Root string
	Dir  string
	// Key is the user key the session or request holds, under user_key:
	// password: the only way that mode opens anything. Nil elsewhere.
	Key age.Identity
	// FileKeys is the session's store of unwrapped file keys under
	// user_key: password, nil elsewhere (docs-internal#398).
	FileKeys *FileKeys
	// Public is a public namespace's folder: its keys belong to the store
	// (User is the store's name), and under user_key: password the server
	// key wraps them (owner, 2026-12-06).
	Public bool
	// Accessor is set when the folder is another user's: under password its
	// keys then open only through the accessor's copy (§14.7).
	Accessor *Accessor
	// Folder and ACL name the folder and where its ACL lives, for the
	// readers of a folder's first key (RingOptions.Readers).
	Folder string
	ACL    ACLPlace
}

// ACLPlace is where a store keeps its ACL files: the user's home and mail
// path, the driver, the separator and escape character of its names.
type ACLPlace struct {
	Home, MailPath, Driver, Separator, EscapeChar string
}

// UserKeyStore keeps user keys off the mail volume, for user_key: none: the
// METADATA dict, keyed by username (§14.4).
type UserKeyStore interface {
	// Get answers the user's key in its text form, and false when there is none.
	Get(user string) (string, bool, error)
	// Set stores it; the store's commit is awaited before it returns.
	Set(user, identity string) error
	// Delete removes it, once the key has moved to the user key file; none
	// there is not an error.
	Delete(user string) error
}

// RingOptions configure folder keys.
type RingOptions struct {
	// KeyType of the folder and user keys made: keyfile.X25519 or Hybrid.
	KeyType string
	// UserKey is "server", "none" or "password".
	UserKey string
	// PasswordDerivations bounds the scrypt derivations a process runs at
	// once under "password", 32 MiB each; the others wait. 0 is 1.
	PasswordDerivations int
	// ServerRecipient wraps new user keys under "server".
	ServerRecipient age.Recipient
	// ServerIdentities unwrap user keys under "server".
	ServerIdentities []age.Identity
	// ReferenceKeys are the reference's global keys (reference_keys), which
	// open reference user keys wrapped to them (§14.13).
	ReferenceKeys []*ecdh.PrivateKey
	// Store keeps user keys under "none".
	Store UserKeyStore
	// Readers lists a folder's readers for the copies its first key is made
	// with under "password" (§14.7). Set once by the process.
	Readers ReadersFunc
	// KeyLock runs fn under the owner's key-file lock, for a key file
	// rewritten where a mismatch is found; nil leaves the mismatch a refusal.
	KeyLock func(owner string, fn func() error) error
}

// Ring holds folder keys: the key files as last read, by directory, and the
// keys unwrapped from them, each for ringCacheTTL and at most ringCacheSize
// of each (§14.10). Safe for concurrent use.
type Ring struct {
	o RingOptions

	mu    sync.Mutex
	users *ringCache[age.Identity] // by store root
	// userFiles is each user key file's public half as last read, by store root.
	userFiles *ringCache[userFileEntry]
	folders   *ringCache[folderEntry] // by folder directory
	// fileKeys are the file keys folder views unwrapped under user_key:
	// server and none, scoped by each folder's key ids (docs-internal#398).
	fileKeys *keyStore
	// derive bounds the derivations at once under "password".
	derive chan struct{}
	// unlocked spares a login the derivation for ringCacheTTL under
	// "password", read only by Unlock and only for the same password: an
	// HMAC of it under macKey, a secret of this process, is kept beside the
	// key. Another login, with another password or none, never gets it.
	unlocked *ringCache[unlockedKey]
	macKey   []byte
}

type unlockedKey struct {
	id  age.Identity
	mac [32]byte
}

// passwordMAC is what the cache compares a login's password by.
func (r *Ring) passwordMAC(password []byte) [32]byte {
	m := hmac.New(sha256.New, r.macKey)
	m.Write(password)
	var out [32]byte
	copy(out[:], m.Sum(nil))
	return out
}

// remember keeps id for the next login with this password.
func (r *Ring) remember(ref FolderRef, id age.Identity, password []byte) {
	mac := r.passwordMAC(password)
	r.mu.Lock()
	r.unlocked.put(ref.Root, unlockedKey{id: id, mac: mac})
	r.mu.Unlock()
}

// ErrUserKeyLocked is a user key under "password" that no session of this
// process holds and the cache does not: only the login password opens it.
var ErrUserKeyLocked = errors.New("mailcrypt: the user's key is locked: password mode")

// ErrNoUserKey is a user with no key under "password": the first login makes
// it, so nothing can be sealed for the user before then (§14.4).
var ErrNoUserKey = errors.New("mailcrypt: user has no mail key yet: first login creates it")

type folderEntry struct {
	mtime time.Time
	size  int64
	f     *keyfile.Folder
	ids   map[string]age.Identity // unwrapped, by key id
	// rcpts are the public keys parsed, by key id, once for this version of
	// the file (docs-internal#399).
	rcpts map[string]age.Recipient
}

// recipientOf is key k's public key, parsed once for the version of dir's
// key file in the cache; a file changed since is read again first.
func (r *Ring) recipientOf(dir string, k keyfile.FolderKey) (age.Recipient, error) {
	if _, err := r.folder(dir); err != nil {
		return nil, err
	}
	r.mu.Lock()
	e, ok := r.folders.get(dir)
	if ok {
		if rc, hit := e.rcpts[k.ID]; hit {
			r.mu.Unlock()
			return rc, nil
		}
	}
	r.mu.Unlock()
	if testRecipientParsed != nil {
		testRecipientParsed()
	}
	rc, err := k.Recipient()
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if e, ok := r.folders.get(dir); ok && e.rcpts != nil {
		for i := range e.f.Keys {
			if e.f.Keys[i].ID == k.ID && e.f.Keys[i].Public == k.Public {
				e.rcpts[k.ID] = rc
			}
		}
	}
	r.mu.Unlock()
	return rc, nil
}

// testRecipientParsed runs before each parse of a folder's public key. Test
// seam: a view that only reads parses none.
var testRecipientParsed func()

// NewRing returns a ring for o.
func NewRing(o RingOptions) *Ring {
	return newRingWith(o, ringCacheSize, time.Now)
}

func newRingWith(o RingOptions, limit int, now func() time.Time) *Ring {
	ttl := ringCacheTTL
	n := o.PasswordDerivations
	if n < 1 {
		n = 1
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		panic("mailcrypt: no randomness for the password cache: " + err.Error())
	}
	return &Ring{o: o, users: newRingCache[age.Identity](limit, ttl, now),
		unlocked: newRingCache[unlockedKey](limit, ttl, now), macKey: secret,
		folders:   newRingCache[folderEntry](limit, ttl, now),
		userFiles: newRingCache[userFileEntry](limit, ttl, now),
		fileKeys:  newKeyStore(keyCacheSize, cacheTTL),
		derive:    make(chan struct{}, n)}
}

// fileKeysFor is the store a folder view's unwrapped file keys go to, by
// what opens the folder's keys, not by user_key: a ref that carries the
// session's key keeps them in the session's store, where none outlives that
// key or reaches another user, and none when it carries no store; any other
// (the server key, the METADATA dict, a public folder) in the process's
// (docs-internal#398).
func (r *Ring) fileKeysFor(ref FolderRef) *keyStore {
	if ref.Key == nil {
		return r.fileKeys
	}
	if ref.FileKeys == nil {
		return nil
	}
	return ref.FileKeys.s
}

// folderScope names a folder's keys, the scope of their cached file keys.
func folderScope(f *keyfile.Folder) []byte {
	var b []byte
	for i := range f.Keys {
		b = append(b, f.Keys[i].ID...)
		b = append(b, 0)
	}
	return b
}

// folder reads ref's key file, again only when its size or mtime moved.
func (r *Ring) folder(dir string) (*keyfile.Folder, error) {
	st, err := os.Stat(filepath.Join(dir, keyfile.FolderFile))
	if errors.Is(err, os.ErrNotExist) {
		r.mu.Lock()
		r.folders.remove(dir)
		r.mu.Unlock()
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	e, ok := r.folders.get(dir)
	r.mu.Unlock()
	if ok && e.mtime.Equal(st.ModTime()) && e.size == st.Size() {
		return e.f, nil
	}
	f, err := keyfile.ReadFolder(dir)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.folders.put(dir, folderEntry{mtime: st.ModTime(), size: st.Size(), f: f, ids: map[string]age.Identity{}, rcpts: map[string]age.Recipient{}})
	r.mu.Unlock()
	return f, nil
}

// userIdentity is the user's active key, unwrapped, from the cache while it
// is fresh.
func (r *Ring) userIdentity(ref FolderRef) (age.Identity, error) {
	return r.userIdentityFor(ref, "")
}

// loadUser is the public half of the user's active key, which new folder keys
// are wrapped to; nil when the user has none.
func (r *Ring) loadUser(ref FolderRef) (age.Recipient, error) {
	u, err := r.readUsers(ref)
	if err != nil {
		return nil, err
	}
	a := u.ActiveKey()
	if a == nil {
		return nil, nil
	}
	return a.Recipient()
}

// EnsureFolderKey makes ref's folder key when it has none, and the user key
// first when the user has none. The caller holds the owner's thread lock, so
// the files are read again here, under it, and two first saves make one key
// (§14.3). Every file is on disk, fsynced, before this returns.
func (r *Ring) EnsureFolderKey(ref FolderRef) error {
	f, err := keyfile.ReadFolder(ref.Dir)
	if err != nil {
		return err
	}
	active := f.ActiveKey()
	if active != nil {
		stale, err := r.wrappedToOldUserKey(ref, active)
		if err != nil || !stale {
			return err
		}
	}
	if err := os.MkdirAll(ref.Dir, 0o700); err != nil {
		return err
	}
	userRcpt, err := r.loadUser(ref)
	if err != nil {
		return err
	}
	if userRcpt == nil {
		if userRcpt, err = r.makeUser(ref); err != nil {
			return err
		}
	}
	reason := ReasonFirst
	if active != nil {
		reason = ReasonNewUserKey
	}
	return r.addFolderKey(ref, f, userRcpt, "folder", reason)
}

// Reasons a folder key is made, the label of mailbox_crypt_keys_generated_total.
const (
	// ReasonFirst is a folder's first key, at its first save.
	ReasonFirst = "first"
	// ReasonNewUserKey replaces an active key wrapped to a user key that is
	// no longer the user's, a reset password among the causes (§14.3).
	ReasonNewUserKey = "new_user_key"
	// ReasonCommand is a key made by crypt folder-key generate.
	ReasonCommand = "command"
)

// addFolderKey makes a new active key for f, wrapped to userRcpt, keeps the old
// ones for reading, and under password gives it copies for the folder's
// readers in the same write, as the first key gets (§14.7). The caller holds
// the owner's thread lock and read f under it.
func (r *Ring) addFolderKey(ref FolderRef, f *keyfile.Folder, userRcpt age.Recipient, kind, reason string) error {
	fk, fid, err := keyfile.NewFolderKey(r.o.KeyType, userRcpt)
	if err != nil {
		return err
	}
	if f == nil {
		f = &keyfile.Folder{}
	}
	f.Keys = append(f.Keys, fk)
	f.Active = fk.ID
	if r.Sharing() && !ref.Public && r.o.Readers != nil {
		// Whichever writer makes the key, a delivery included: copies for
		// whoever holds the read right now. One that cannot be made is
		// skipped and counted; the save goes on.
		gs, err := r.o.Readers(ref)
		if err != nil {
			return err
		}
		if err := r.addShares(f, fk.ID, fid, gs); err != nil {
			return err
		}
	}
	if err := keyfile.WriteFolder(ref.Dir, f); err != nil {
		return err
	}
	metricKeysGenerated.WithLabelValues(kind, reason).Inc()
	return nil
}

// addShares gives each reader who can hold one a copy of the one key id,
// leaving every other copy as it is. A reader refused a copy is skipped and
// counted, as for the first key.
func (r *Ring) addShares(f *keyfile.Folder, keyID string, id age.Identity, grantees []Grantee) error {
	for _, g := range grantees {
		to, err := r.refusal(g)
		var refused *ShareRefusedError
		if errors.As(err, &refused) {
			metricShares.WithLabelValues("missing", refused.Kind).Inc()
			continue
		}
		if err != nil {
			return err
		}
		w, err := keyfile.WrapIdentity(id, to)
		if err != nil {
			return err
		}
		f.Shares = append(f.Shares, keyfile.Share{Grantee: g.ID, Key: keyID, Wrap: keyfile.WrapUser, Private: w, User: keyfile.RecipientString(to)})
		metricShares.WithLabelValues("grant", KindUser).Inc()
	}
	return nil
}

// wrappedToOldUserKey reports whether k is wrapped to a user key other than the
// user's current one. A key with no record of its user key, or a user with no
// key, is not.
func (r *Ring) wrappedToOldUserKey(ref FolderRef, k *keyfile.FolderKey) (bool, error) {
	if k == nil || k.User == "" {
		return false, nil
	}
	cur, err := r.currentUserPublic(ref)
	if err != nil || cur == "" {
		return false, err
	}
	return cur != k.User, nil
}

// currentUserPublic is the public half of ref's active user key: the one the
// session holds under password, else the user's keys as last read.
func (r *Ring) currentUserPublic(ref FolderRef) (string, error) {
	if ref.Key != nil && r.mode(ref) == "password" {
		return keyfile.RecipientString(recipientOf(ref.Key)), nil
	}
	u, err := r.readUsers(ref)
	if err != nil || u == nil {
		return "", err
	}
	return u.Active, nil
}

type userFileEntry struct {
	mtime time.Time
	size  int64
	u     *keyfile.User
}

// EnsureUserKey makes the user's key when there is none; the caller holds the
// owner's thread lock, so two first uses make one key.
func (r *Ring) EnsureUserKey(ref FolderRef) error {
	rcpt, err := r.loadUser(ref)
	if err != nil || rcpt != nil {
		return err
	}
	_, err = r.makeUser(ref)
	return err
}

// makeUser makes the user's first key and keeps it where user_key says.
func (r *Ring) makeUser(ref FolderRef) (age.Recipient, error) {
	if r.mode(ref) == "password" {
		return nil, ErrNoUserKey
	}
	id, err := r.addUserKey(ref, nil)
	if err != nil {
		return nil, err
	}
	metricKeysGenerated.WithLabelValues("user", ReasonFirst).Inc()
	return recipientOf(id), nil
}

// folderIdentities are the folder's keys unwrapped, for reading, each with the
// user key it names (§14.2); oldKeys reports keys left out because their user
// key does not open here: an old password key, after a reset.
func (r *Ring) folderIdentities(ref FolderRef, f *keyfile.Folder) (_ []age.Identity, oldKeys bool, _ error) {
	if f == nil || len(f.Keys) == 0 {
		return nil, false, nil
	}
	if r.readsThroughCopy(ref) {
		ids, err := r.accessorIdentities(ref, f)
		return ids, false, err
	}
	// The active key first: a session that holds none reads nothing, cached
	// folder keys included (§14.4).
	if _, err := r.userIdentity(ref); err != nil {
		return nil, false, err
	}
	out := make([]age.Identity, 0, len(f.Keys))
	for i := range f.Keys {
		k := &f.Keys[i]
		r.mu.Lock()
		var id age.Identity
		if e, ok := r.folders.get(ref.Dir); ok {
			id = e.ids[k.ID]
		}
		r.mu.Unlock()
		if id == nil && k.IsReference() {
			var err error
			if id, err = r.refFolderKey(ref, k); err != nil {
				if refLocked(err) {
					// Its mail answers as locked; the rest opens.
					metricKeyUnwrap.WithLabelValues("reference_folder", "locked").Inc()
					oldKeys = true
					continue
				}
				countUnwrapFailed("reference_folder", err)
				return nil, false, fmt.Errorf("mailcrypt: %s, folder %q, reference key %s: %w", ref.User, ref.Folder, k.ID, err)
			}
			metricKeyUnwrap.WithLabelValues("reference_folder", "ok").Inc()
			r.cacheFolderIdentity(ref, k, id)
		}
		if id == nil {
			user, err := r.userIdentityFor(ref, k.User)
			if err == nil {
				id, err = k.Identity(user)
				if m := mismatched(id, err); m != nil {
					metricKeyUnwrap.WithLabelValues("folder", "public_mismatch").Inc()
					if err = r.repairFolderPublic(ref, k.ID, m); err == nil {
						id = m
					} else {
						err = errors.Join(keyfile.ErrPublicMismatch, err)
					}
				}
			}
			if errors.Is(err, ErrUserKeyLocked) {
				// A key wrapped to a user key this session cannot open, a
				// reset password's: its mail stays locked, the rest opens.
				metricKeyUnwrap.WithLabelValues("folder", "old_user_key").Inc()
				oldKeys = true
				continue
			}
			if err != nil {
				countUnwrapFailed("folder", err)
				return nil, false, fmt.Errorf("mailcrypt: %s, folder %q, key %s: %w", ref.User, ref.Folder, k.ID, err)
			}
			metricKeyUnwrap.WithLabelValues("folder", "ok").Inc()
			r.mu.Lock()
			if e, ok := r.folders.get(ref.Dir); ok {
				e.ids[k.ID] = id
			}
			r.mu.Unlock()
		}
		out = append(out, id)
	}
	return out, oldKeys, nil
}

// cacheFolderIdentity keeps a reference folder key opened for the version of
// the key file in the cache, unless it was opened from the session's own
// password key: such a key stays with the session (§14.4).
func (r *Ring) cacheFolderIdentity(ref FolderRef, k *keyfile.FolderKey, id age.Identity) {
	if u, err := r.readUsers(ref); err != nil || u.Key(k.User) == nil || u.Key(k.User).Protection == "password" {
		return
	}
	r.mu.Lock()
	if e, ok := r.folders.get(ref.Dir); ok {
		e.ids[k.ID] = id
	}
	r.mu.Unlock()
}

func recipientOf(id age.Identity) age.Recipient {
	switch k := id.(type) {
	case *age.X25519Identity:
		return k.Recipient()
	case *age.HybridIdentity:
		return k.Recipient()
	}
	return nil
}

// Unlock opens the user's key with the login password under "password", for
// a session that holds it from then on (Hold). The 60 s cache spares a
// second login the derivation; otherwise one runs, at most
// PasswordDerivations at once. A user with no key gets one, wrapped with
// this password when create is set, and then the caller holds the owner's
// thread lock; without it such a user answers ErrNoUserKey. A password that
// does not open the key is keyfile.ErrWrongPassword. The password is not kept.
func (r *Ring) Unlock(ref FolderRef, password []byte, create bool) (age.Identity, error) {
	if r.o.UserKey != "password" {
		return nil, fmt.Errorf("mailcrypt: user_key %q is not opened by a password", r.o.UserKey)
	}
	u, err := r.readUsers(ref)
	if err != nil {
		return nil, err
	}
	a := u.ActiveKey()
	if a == nil {
		if !create {
			return nil, ErrNoUserKey
		}
		return r.makeUserWithPassword(ref, password)
	}
	if a.Protection != "password" {
		// A key not yet protected after a move to password, or cleared
		// before a move back: it opens the way its entry names (§14.4), and
		// without the server key it stays locked.
		id, err := r.openKey(FolderRef{User: ref.User, Root: ref.Root}, a, nil)
		if errors.Is(err, ErrServerKeyMissing) {
			return nil, ErrUserKeyLocked
		}
		return id, err
	}
	r.mu.Lock()
	e, ok := r.unlocked.get(ref.Root)
	r.mu.Unlock()
	if ok && e.mac == r.passwordMAC(password) && sameKey(e.id, u) {
		return e.id, nil
	}
	start := time.Now()
	r.derive <- struct{}{}
	metricPasswordWait.Observe(time.Since(start).Seconds())
	start = time.Now()
	id, err := a.IdentityWithPassword(password)
	metricPasswordDerive.Observe(time.Since(start).Seconds())
	<-r.derive
	if m := mismatched(id, err); m != nil {
		metricKeyUnwrap.WithLabelValues("user", "public_mismatch").Inc()
		if err = r.repairUserPublic(ref, a.Public, m); err == nil {
			id = m
		} else {
			err = errors.Join(keyfile.ErrPublicMismatch, err)
		}
	}
	if errors.Is(err, keyfile.ErrWrongPassword) {
		metricUserKeyLocked.Inc()
		metricKeyUnwrap.WithLabelValues("user", "wrong_password").Inc()
		return nil, err
	}
	if err != nil {
		countUnwrapFailed("user", err)
		return nil, fmt.Errorf("mailcrypt: %s, user key: %w", ref.User, err)
	}
	metricKeyUnwrap.WithLabelValues("user", "ok").Inc()
	r.remember(ref, id, password)
	return id, nil
}

// sameKey reports whether a cached key is the active one of the file: a
// password change rewrites the file, not the key, so this stays true; a new
// key would not be.
func sameKey(id age.Identity, u *keyfile.User) bool {
	return keyfile.RecipientString(recipientOf(id)) == u.Active
}

// makeUserWithPassword makes the user's key at the first login under
// "password", wrapped with that login's password.
func (r *Ring) makeUserWithPassword(ref FolderRef, password []byte) (age.Identity, error) {
	id, err := r.addUserKey(ref, password)
	if err != nil {
		return nil, err
	}
	metricKeysGenerated.WithLabelValues("user", ReasonFirst).Inc()
	r.remember(ref, id, password)
	return id, nil
}

// ErrNoPasswordKey is a user whose key is not wrapped by a password: no key
// yet, or another protection.
// It is the store's sentinel, so a store that keeps no keys answers the same.
var ErrNoPasswordKey = mailbox.ErrNoPasswordKey

// ErrAlreadyPassword is a protect for a user whose active key is already
// wrapped by a password.
var ErrAlreadyPassword = errors.New("mailcrypt: the user's key is already wrapped by a password")

// ChangePassword changes how ref's user keys are protected, in three forms
// (MAILCRYPT §14.8), each by the keys' own protection whatever user_key
// says (§14.4):
//   - change, old and new: password keys re-wrapped from the old login
//     password to the new one, as the reference's password command does;
//   - clear, old only: password keys rewritten wrapped to the server key, or
//     into the METADATA dict when no server key is mounted and the dict is
//     there; else ErrServerKeyMissing;
//   - protect, new only: server and none keys opened the old way and
//     rewritten wrapped with the new password; a none key's dict entry goes
//     after the file is renamed.
//
// The keys stay, so every folder key and every body keep opening. The active
// key must open with old; an older key that does not (a reset's) is left as
// it is. The caller holds the owner's thread lock, so the keys are read again
// here, under it; the file is written aside, fsynced and renamed, and after a
// failure the keys still open as before. keyfile.ErrWrongPassword is an old
// password that does not open the active key; ErrNoPasswordKey a change or a
// clear for a user whose active key is not wrapped by a password;
// ErrAlreadyPassword a protect for one whose is.
func (r *Ring) ChangePassword(ref FolderRef, old, new []byte) error {
	if len(old) == 0 && len(new) == 0 {
		return errors.New("mailcrypt: a password change names the old password, the new one, or both")
	}
	u, err := r.readUsers(ref)
	if err != nil {
		return err
	}
	if len(old) == 0 {
		return r.protect(ref, u, new)
	}
	a := u.ActiveKey()
	if a == nil || a.Protection != "password" {
		return ErrNoPasswordKey
	}
	if len(new) == 0 && r.o.ServerRecipient == nil && r.o.Store == nil {
		return ErrServerKeyMissing
	}
	var active age.Identity
	for i := range u.Keys {
		k := &u.Keys[i]
		if k.IsReference() && k.Protection == "password" {
			// The route carries an imported key with the user's own: opened
			// with the old password, kept under the new one or, cleared,
			// under the server key (reviewer, 2026-12-09). One the old
			// password does not open is left as it is, as an old key of ours.
			value, err := r.referenceValue(k, old)
			if errors.Is(err, keyfile.ErrWrongPassword) {
				continue
			}
			if err != nil {
				return err
			}
			if err := r.rewrapReference(k, value, new); err != nil {
				return err
			}
			continue
		}
		if k.Protection != "password" || k.IsReference() {
			continue
		}
		r.derive <- struct{}{}
		id, err := k.IdentityWithPassword(old)
		<-r.derive
		if errors.Is(err, keyfile.ErrWrongPassword) && k.Public != u.Active {
			continue
		}
		if err != nil {
			return err
		}
		if err := r.rewrapUserKey(k, id, new); err != nil {
			return err
		}
		if k.Public == u.Active {
			active = id
		}
	}
	if err := r.writeUsers(ref, u); err != nil {
		return err
	}
	r.forget(ref)
	if len(new) > 0 {
		r.remember(ref, active, new)
	}
	return nil
}

// protect is ChangePassword's protect form.
func (r *Ring) protect(ref FolderRef, u *keyfile.User, password []byte) error {
	a := u.ActiveKey()
	if a == nil {
		return ErrNoUserKey
	}
	if a.Protection == "password" {
		return ErrAlreadyPassword
	}
	fromDict := a.Protection == "none"
	var active age.Identity
	for i := range u.Keys {
		k := &u.Keys[i]
		if k.IsReference() {
			if k.Protection != "server" && k.Protection != "none" {
				// A key wrapped to the reference's global key, or already
				// under a password, stays as it is.
				continue
			}
			value, err := r.referenceValue(k, nil)
			if err != nil {
				return err
			}
			if err := r.rewrapReference(k, value, password); err != nil {
				return err
			}
			continue
		}
		if k.Protection == "password" {
			continue
		}
		id, err := r.openKey(FolderRef{User: ref.User, Root: ref.Root}, k, nil)
		if err != nil {
			return err
		}
		if err := r.rewrapUserKey(k, id, password); err != nil {
			return err
		}
		if k.Public == u.Active {
			active = id
		}
	}
	if err := keyfile.WriteUser(ref.Root, u); err != nil {
		return err
	}
	if fromDict && r.o.Store != nil {
		if err := r.o.Store.Delete(ref.User); err != nil {
			return err
		}
	}
	r.forget(ref)
	r.remember(ref, active, password)
	return nil
}

// rewrapUserKey rewrites k's private half for id: with password when one is
// given, else to the server key, else unwrapped for the METADATA dict.
func (r *Ring) rewrapUserKey(k *keyfile.UserKey, id age.Identity, password []byte) error {
	var err error
	switch {
	case len(password) > 0:
		r.derive <- struct{}{}
		k.Private, err = keyfile.WrapIdentityWithPassword(id, password)
		<-r.derive
		k.Protection = "password"
	case r.o.ServerRecipient != nil:
		k.Private, err = keyfile.WrapIdentity(id, r.o.ServerRecipient)
		k.Protection = "server"
	default:
		text, ok := id.(fmt.Stringer)
		if !ok {
			return fmt.Errorf("mailcrypt: user key %T has no text form", id)
		}
		k.Private, k.Protection = text.String(), "none"
	}
	return err
}

// accessorIdentities are the folder's keys as the accessor's copies open
// them, cached apart from the owner's: a key the owner opened in this
// process never reaches a reader without a copy.
func (r *Ring) accessorIdentities(ref FolderRef, f *keyfile.Folder) ([]age.Identity, error) {
	cacheKey := ref.Dir + "\x00" + ref.Accessor.User
	out := make([]age.Identity, 0, len(f.Keys))
	for i := range f.Keys {
		k := &f.Keys[i]
		r.mu.Lock()
		var id age.Identity
		if e, ok := r.folders.get(cacheKey); ok && e.f == f {
			id = e.ids[k.ID]
		}
		r.mu.Unlock()
		if id == nil {
			var err error
			if id, err = r.accessorKey(ref, f, k.ID); err != nil {
				return nil, err
			}
			r.mu.Lock()
			e, ok := r.folders.get(cacheKey)
			if !ok || e.f != f {
				e = folderEntry{f: f, ids: map[string]age.Identity{}, rcpts: map[string]age.Recipient{}}
				r.folders.put(cacheKey, e)
			}
			e.ids[k.ID] = id
			r.mu.Unlock()
		}
		out = append(out, id)
	}
	return out, nil
}

// mode is the user_key protection of ref's keys: a public namespace's are
// the server key's under "password", nobody's password reaching them.
func (r *Ring) mode(ref FolderRef) string {
	if ref.Public && r.o.UserKey == "password" {
		return "server"
	}
	return r.o.UserKey
}

// countUnwrapFailed counts a failed unwrap; a public-half mismatch was
// counted where it was found.
func countUnwrapFailed(kind string, err error) {
	if !errors.Is(err, keyfile.ErrPublicMismatch) {
		metricKeyUnwrap.WithLabelValues(kind, "failed").Inc()
	}
}
