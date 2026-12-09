package mailcrypt

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
)

// KeyFiles names the key material of storage.mail_crypt.
type KeyFiles struct {
	Write         string   // "off" (or empty, a config never loaded) or "age"
	PublicKey     string   // age recipient(s), read only when Write is "age"
	PrivateKeys   string   // age identities, read when the file exists
	ReferenceKeys []string // PEM keys of the reference format, each required

	// Folder keys (§14.1, §14.4): Keys "folder" makes a Ring; under
	// "global" a read-only one when the keys that open it are there (§14.6).
	Keys    string // "global" (or empty) or "folder"
	KeyType string // "x25519" or "hybrid"
	UserKey string // "server", "none" or "password"
	// PasswordDerivations bounds the derivations at once under "password".
	PasswordDerivations int
	ServerPublicKey     string // wraps new user keys under "server"
	ServerPrivateKeys   string // unwrap user keys under "server"
	// UserKeyStore keeps user keys under "none"; set by the process that
	// opens the METADATA dict.
	UserKeyStore UserKeyStore
	// Readers lists a folder's readers for the copies of its first key under
	// "password"; set by the process that opens mail (§14.7).
	Readers ReadersFunc
	// KeyLock runs fn under the owner's key-file lock; set by the process
	// that opens mail, for a key file rewritten where a mismatch is found.
	KeyLock func(owner string, fn func() error) error
	// PublicNamespace names a public namespace; under "password" the server
	// key pair is then read too, for its folders (owner, 2026-12-06).
	PublicNamespace string
}

// LoadKeys reads the key files into Options; the loader and the store builder
// call it alike, so a file that fails here fails the start.
func LoadKeys(k KeyFiles) (Options, error) {
	var o Options
	folder := k.Keys == "folder"
	switch k.Write {
	case "off", "":
	case "age":
		if folder {
			// New mail seals to its folder's key; the loader refuses a
			// global public key beside folder keys.
			break
		}
		f, err := os.Open(k.PublicKey)
		if err != nil {
			return o, fmt.Errorf("public_key: %w", err)
		}
		o.Recipients, err = age.ParseRecipients(f)
		_ = f.Close()
		if err != nil {
			return o, fmt.Errorf("public_key %s: %w", k.PublicKey, err)
		}
		// A set age refuses to write to (hybrid beside classic) fails here,
		// at start, not at the first save.
		if w, err := age.Encrypt(io.Discard, o.Recipients...); err != nil {
			return o, fmt.Errorf("public_key %s: %w", k.PublicKey, err)
		} else if err := w.Close(); err != nil {
			return o, fmt.Errorf("public_key %s: %w", k.PublicKey, err)
		}
	default:
		return o, fmt.Errorf("write: %q is neither off nor age", k.Write)
	}
	if k.PrivateKeys != "" {
		f, err := os.Open(k.PrivateKeys)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return o, fmt.Errorf("private_keys: %w", err)
		default:
			o.Identities, err = age.ParseIdentities(f)
			_ = f.Close()
			if err != nil {
				return o, fmt.Errorf("private_keys %s: %w", k.PrivateKeys, err)
			}
		}
	}
	switch {
	case folder:
		ring, err := loadRing(k)
		if err != nil {
			return o, err
		}
		o.Ring = ring
	case k.Write == "age" || k.PrivateKeys != "":
		// Under keys: global the folder keys a store already has still open
		// its mail (§14.6), read only: none is made and none sealed to.
		ring, err := loadReadRing(k)
		if err != nil {
			return o, err
		}
		o.Ring, o.RingReadOnly = ring, ring != nil
	}
	for _, p := range k.ReferenceKeys {
		data, err := os.ReadFile(p)
		if err != nil {
			return o, fmt.Errorf("reference_keys: %w", err)
		}
		key, err := refstream.ParsePrivateKeyPEM(data)
		if err != nil {
			return o, fmt.Errorf("reference_keys %s: %w", p, err)
		}
		o.ReferenceKeys = append(o.ReferenceKeys, key)
	}
	if o.Ring != nil {
		// Reference user keys wrapped to these open with them (§14.13).
		o.Ring.o.ReferenceKeys = o.ReferenceKeys
	}
	return o, nil
}

// Under reports whether dir lies in or below root; both are cleaned absolute
// paths, root may end where a template variable begins.
func Under(dir, root string) bool {
	root = strings.TrimRight(root, "/")
	if root == "" {
		return false
	}
	return dir == root || strings.HasPrefix(dir, root+"/")
}

// loadRing reads the server key pair under user_key: server and makes the
// ring of folder keys.
func loadRing(k KeyFiles) (*Ring, error) {
	ro := RingOptions{KeyType: k.KeyType, UserKey: k.UserKey, Store: k.UserKeyStore,
		PasswordDerivations: k.PasswordDerivations, Readers: k.Readers, KeyLock: k.KeyLock}
	if ro.UserKey == "" {
		ro.UserKey = "server"
	}
	switch {
	case ro.UserKey == "server":
		if err := loadServerKeys(k, &ro); err != nil {
			return nil, err
		}
	case ro.UserKey == "password" && k.PublicNamespace != "":
		if err := loadServerKeys(k, &ro); err != nil {
			return nil, fmt.Errorf("%w (user_key: password with the public namespace %q: the server key opens its folders)", err, k.PublicNamespace)
		}
	}
	return NewRing(ro), nil
}

// loadReadRing is the ring that reads folder keys under keys: global. Under
// user_key: server it needs the server's private keys and is nil when that
// file is absent: a store that never had folder keys mounts none.
func loadReadRing(k KeyFiles) (*Ring, error) {
	if k.UserKey == "" || k.UserKey == "server" {
		if _, err := os.Stat(k.ServerPrivateKeys); k.ServerPrivateKeys == "" || errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	return loadRing(k)
}

// loadServerKeys reads the server key pair into ro.
func loadServerKeys(k KeyFiles, ro *RingOptions) error {
	f, err := os.Open(k.ServerPublicKey)
	if err != nil {
		return fmt.Errorf("server_public_key: %w", err)
	}
	rs, err := age.ParseRecipients(f)
	_ = f.Close()
	if err != nil || len(rs) == 0 {
		return fmt.Errorf("server_public_key %s: no recipient (%v)", k.ServerPublicKey, err)
	}
	ro.ServerRecipient = rs[0]
	g, err := os.Open(k.ServerPrivateKeys)
	if err != nil {
		return fmt.Errorf("server_private_keys: %w", err)
	}
	ro.ServerIdentities, err = age.ParseIdentities(g)
	_ = g.Close()
	if err != nil {
		return fmt.Errorf("server_private_keys %s: %w", k.ServerPrivateKeys, err)
	}
	return nil
}
