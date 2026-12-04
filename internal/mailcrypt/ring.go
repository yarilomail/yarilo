package mailcrypt

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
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
	// UserKey is "server" or "none".
	UserKey string
	// ServerRecipient wraps new user keys under "server".
	ServerRecipient age.Recipient
	// ServerIdentities unwrap user keys under "server".
	ServerIdentities []age.Identity
	// Store keeps user keys under "none".
	Store UserKeyStore
}

// Ring holds folder keys: the key files as last read, by directory, and the
// keys unwrapped from them, each for ringCacheTTL and at most ringCacheSize
// of each (§14.10). Safe for concurrent use.
type Ring struct {
	o RingOptions

	mu      sync.Mutex
	users   *ringCache[age.Identity] // by store root
	folders *ringCache[folderEntry]  // by folder directory
}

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
	return &Ring{o: o, users: newRingCache[age.Identity](limit, ttl, now),
		folders: newRingCache[folderEntry](limit, ttl, now)}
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
	r.mu.Lock()
	id, ok := r.users.get(ref.Root)
	r.mu.Unlock()
	if ok {
		return id, nil
	}
	id, _, err := r.loadUser(ref)
	if err != nil {
		return nil, err
	}
	if id == nil {
		return nil, fmt.Errorf("mailcrypt: %s has no user key", ref.User)
	}
	r.mu.Lock()
	r.users.put(ref.Root, id)
	r.mu.Unlock()
	return id, nil
}

// loadUser reads the user's key where user_key keeps it; nil when none yet.
func (r *Ring) loadUser(ref FolderRef) (age.Identity, age.Recipient, error) {
	if r.o.UserKey == "none" {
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
	if f.ActiveKey() != nil {
		return nil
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
	fk, _, err := keyfile.NewFolderKey(r.o.KeyType, userRcpt)
	if err != nil {
		return err
	}
	if f == nil {
		f = &keyfile.Folder{}
	}
	f.Keys = append(f.Keys, fk)
	f.Active = fk.ID
	if err := keyfile.WriteFolder(ref.Dir, f); err != nil {
		return err
	}
	metricKeysGenerated.WithLabelValues("folder").Inc()
	return nil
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
	id, pub, err := keyfile.NewIdentity(r.o.KeyType)
	if err != nil {
		return nil, err
	}
	if r.o.UserKey == "none" {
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
	metricKeysGenerated.WithLabelValues("user").Inc()
	return recipientOf(id), nil
}

// folderIdentities are every key of the folder, unwrapped, for reading.
func (r *Ring) folderIdentities(ref FolderRef, f *keyfile.Folder) ([]age.Identity, error) {
	if f == nil || len(f.Keys) == 0 {
		return nil, nil
	}
	user, err := r.userIdentity(ref)
	if err != nil {
		return nil, err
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
				return nil, err
			}
			r.mu.Lock()
			if e, ok := r.folders.get(ref.Dir); ok {
				e.ids[k.ID] = id
			}
			r.mu.Unlock()
		}
		out = append(out, id)
	}
	return out, nil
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
