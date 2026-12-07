package mailcrypt

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	// Store keeps user keys under "none".
	Store UserKeyStore
	// Readers lists a folder's readers for the copies its first key is made
	// with under "password" (§14.7). Set once by the process.
	Readers ReadersFunc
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
}

// NewRing returns a ring for o.
func NewRing(o RingOptions) *Ring {
	return newRingWith(o, ringCacheSize, ringCacheTTL, time.Now)
}

func newRingWith(o RingOptions, limit int, ttl time.Duration, now func() time.Time) *Ring {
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
		derive:    make(chan struct{}, n)}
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
	r.folders.put(dir, folderEntry{mtime: st.ModTime(), size: st.Size(), f: f, ids: map[string]age.Identity{}})
	r.mu.Unlock()
	return f, nil
}

// userIdentity unwraps the user's key, from the cache while it is fresh.
func (r *Ring) userIdentity(ref FolderRef) (age.Identity, error) {
	// Under "password" the key is the one the session brought, never one
	// another session left in this process (§14.4).
	if r.mode(ref) == "password" {
		if ref.Key != nil {
			return ref.Key, nil
		}
		return nil, ErrUserKeyLocked
	}
	r.mu.Lock()
	id, ok := r.users.get(ref.Root)
	r.mu.Unlock()
	if ok {
		return id, nil
	}
	id, _, err := r.loadUser(ref)
	if err != nil {
		metricKeyUnwrap.WithLabelValues("user", "failed").Inc()
		return nil, err
	}
	if id == nil {
		return nil, fmt.Errorf("mailcrypt: %s has no user key", ref.User)
	}
	metricKeyUnwrap.WithLabelValues("user", "ok").Inc()
	r.mu.Lock()
	r.users.put(ref.Root, id)
	r.mu.Unlock()
	return id, nil
}

// loadUser reads the user's key where user_key keeps it; nil when none yet.
func (r *Ring) loadUser(ref FolderRef) (age.Identity, age.Recipient, error) {
	if r.mode(ref) == "none" {
		if r.o.Store == nil {
			return nil, nil, errors.New("mailcrypt: user_key none without a METADATA dict")
		}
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
	u, err := keyfile.ReadUser(ref.Root)
	if err != nil || u == nil {
		return nil, nil, err
	}
	if r.mode(ref) == "password" {
		// The public half is enough to seal; the private one waits for the
		// password (Unlock).
		rcpt, err := u.Recipient()
		return nil, rcpt, err
	}
	id, err := u.Identity(r.o.ServerIdentities)
	if err != nil {
		return nil, nil, err
	}
	rcpt, err := u.Recipient()
	return id, rcpt, err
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
	_, userRcpt, err := r.loadUser(ref)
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
		f.Shares = append(f.Shares, keyfile.Share{Grantee: g.ID, Key: keyID, Wrap: keyfile.WrapUser, Private: w})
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
	return cur != k.User && cur != k.NextUser, nil
}

// currentUserPublic is the public half of ref's user key: the one the session
// holds under password, else the user key file as last read, again only when
// its size or mtime moved, so a save reads no file it did not read before.
func (r *Ring) currentUserPublic(ref FolderRef) (string, error) {
	if ref.Key != nil && r.mode(ref) == "password" {
		return keyfile.RecipientString(recipientOf(ref.Key)), nil
	}
	if r.mode(ref) == "none" {
		_, rcpt, err := r.loadUserCached(ref)
		if err != nil || rcpt == nil {
			return "", err
		}
		return keyfile.RecipientString(rcpt), nil
	}
	path := filepath.Join(ref.Root, keyfile.UserFile)
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	e, ok := r.userFiles.get(ref.Root)
	r.mu.Unlock()
	if ok && e.mtime.Equal(st.ModTime()) && e.size == st.Size() {
		return e.public, nil
	}
	u, err := keyfile.ReadUser(ref.Root)
	if err != nil || u == nil {
		return "", err
	}
	r.mu.Lock()
	r.userFiles.put(ref.Root, userFileEntry{mtime: st.ModTime(), size: st.Size(), public: u.Public})
	r.mu.Unlock()
	return u.Public, nil
}

// loadUserCached is loadUser under none, from the unwrapped-key cache while it
// is fresh.
func (r *Ring) loadUserCached(ref FolderRef) (age.Identity, age.Recipient, error) {
	r.mu.Lock()
	id, ok := r.users.get(ref.Root)
	r.mu.Unlock()
	if ok {
		return id, recipientOf(id), nil
	}
	id, rcpt, err := r.loadUser(ref)
	if err != nil || id == nil {
		return id, rcpt, err
	}
	r.mu.Lock()
	r.users.put(ref.Root, id)
	r.mu.Unlock()
	return id, rcpt, nil
}

type userFileEntry struct {
	mtime  time.Time
	size   int64
	public string
}

// EnsureUserKey makes the user's key when there is none; the caller holds the
// owner's thread lock, so two first uses make one key.
func (r *Ring) EnsureUserKey(ref FolderRef) error {
	_, rcpt, err := r.loadUser(ref)
	if err != nil || rcpt != nil {
		return err
	}
	_, err = r.makeUser(ref)
	return err
}

// makeUser makes the user's key and keeps it where user_key says.
func (r *Ring) makeUser(ref FolderRef) (age.Recipient, error) {
	if r.mode(ref) == "password" {
		return nil, ErrNoUserKey
	}
	id, pub, err := keyfile.NewIdentity(r.o.KeyType)
	if err != nil {
		return nil, err
	}
	if r.mode(ref) == "none" {
		if r.o.Store == nil {
			return nil, errors.New("mailcrypt: user_key none without a METADATA dict")
		}
		text, ok := id.(fmt.Stringer)
		if !ok {
			return nil, fmt.Errorf("mailcrypt: user key %T has no text form", id)
		}
		if err := r.o.Store.Set(ref.User, text.String()); err != nil {
			return nil, err
		}
	} else {
		wrapped, err := keyfile.WrapIdentity(id, r.o.ServerRecipient)
		if err != nil {
			return nil, err
		}
		if err := keyfile.WriteUser(ref.Root, &keyfile.User{Protection: "server", Public: pub, Private: wrapped}); err != nil {
			return nil, err
		}
	}
	metricKeysGenerated.WithLabelValues("user", ReasonFirst).Inc()
	return recipientOf(id), nil
}

// folderIdentities are every key of the folder the user's key opens, unwrapped,
// for reading; oldKeys reports keys left out because they are wrapped to a
// user key the user no longer has.
func (r *Ring) folderIdentities(ref FolderRef, f *keyfile.Folder) (_ []age.Identity, oldKeys bool, _ error) {
	if f == nil || len(f.Keys) == 0 {
		return nil, false, nil
	}
	if r.readsThroughCopy(ref) {
		ids, err := r.accessorIdentities(ref, f)
		return ids, false, err
	}
	user, err := r.userIdentity(ref)
	if err != nil {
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
		if id == nil {
			if id, err = k.Identity(user); err != nil {
				if errors.Is(err, age.ErrIncorrectIdentity) {
					// A key wrapped to a user key the user no longer has, a
					// reset password: its mail stays locked, the rest opens.
					metricKeyUnwrap.WithLabelValues("folder", "old_user_key").Inc()
					oldKeys = true
					continue
				}
				metricKeyUnwrap.WithLabelValues("folder", "failed").Inc()
				return nil, false, err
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

func parseIdentity(text string) (age.Identity, error) {
	ids, err := age.ParseIdentities(stringsReader(text))
	if err != nil || len(ids) != 1 {
		return nil, errors.New("mailcrypt: a stored user key does not parse")
	}
	return ids[0], nil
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

func stringsReader(s string) *strings.Reader { return strings.NewReader(s) }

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
	u, err := keyfile.ReadUser(ref.Root)
	if err != nil {
		return nil, err
	}
	if u == nil {
		if !create {
			return nil, ErrNoUserKey
		}
		return r.makeUserWithPassword(ref, password)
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
	id, err := u.IdentityWithPassword(password)
	metricPasswordDerive.Observe(time.Since(start).Seconds())
	<-r.derive
	if errors.Is(err, keyfile.ErrWrongPassword) {
		metricUserKeyLocked.Inc()
		metricKeyUnwrap.WithLabelValues("user", "wrong_password").Inc()
		return nil, err
	}
	if err != nil {
		metricKeyUnwrap.WithLabelValues("user", "failed").Inc()
		return nil, err
	}
	metricKeyUnwrap.WithLabelValues("user", "ok").Inc()
	r.remember(ref, id, password)
	return id, nil
}

// sameKey reports whether a cached key is the one the file holds now: a
// password change through the route rewrites the file, not the key, so this
// stays true; a key made again would not be.
func sameKey(id age.Identity, u *keyfile.User) bool {
	r := recipientOf(id)
	s, ok := r.(fmt.Stringer)
	return ok && s.String() == u.Public
}

// makeUserWithPassword makes the user's key at the first login under
// "password", wrapped with that login's password.
func (r *Ring) makeUserWithPassword(ref FolderRef, password []byte) (age.Identity, error) {
	id, pub, err := keyfile.NewIdentity(r.o.KeyType)
	if err != nil {
		return nil, err
	}
	r.derive <- struct{}{}
	wrapped, err := keyfile.WrapIdentityWithPassword(id, password)
	<-r.derive
	if err != nil {
		return nil, err
	}
	if err := keyfile.WriteUser(ref.Root, &keyfile.User{Protection: "password", Public: pub, Private: wrapped}); err != nil {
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

// ChangePassword re-wraps ref's user key from the old login password to the
// new one, as the reference's password command does: the key stays, so every
// folder key and every body keep opening. The caller holds the owner's thread
// lock, so the file is read again here, under it; it is written aside,
// fsynced and renamed, and after a failure it still opens with the old
// password. keyfile.ErrWrongPassword is an old password that does not open
// it; ErrNoPasswordKey a user with no password-wrapped key.
func (r *Ring) ChangePassword(ref FolderRef, old, new []byte) error {
	if r.o.UserKey != "password" {
		return ErrNoPasswordKey
	}
	u, err := keyfile.ReadUser(ref.Root)
	if err != nil {
		return err
	}
	if u == nil || u.Protection != "password" {
		return ErrNoPasswordKey
	}
	r.derive <- struct{}{}
	id, err := u.IdentityWithPassword(old)
	if err == nil {
		var wrapped string
		wrapped, err = keyfile.WrapIdentityWithPassword(id, new)
		if err == nil {
			err = keyfile.WriteUser(ref.Root, &keyfile.User{Protection: "password", Public: u.Public, Private: wrapped})
		}
	}
	<-r.derive
	if err != nil {
		return err
	}
	r.remember(ref, id, new)
	return nil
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
				e = folderEntry{f: f, ids: map[string]age.Identity{}}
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
