// Package keyfile reads and writes MAILCRYPT's key files (§14.2): a folder's
// keys in the folder's own directory, beside its mail, and the user's key in
// the account's store root. Every private key in them is wrapped: a folder key
// to the user's key, the user key to the server key. Nothing here takes a
// lock; the caller holds the owner's thread lock for every rewrite (§14.3).
package keyfile

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

const (
	// FolderFile holds a folder's keys, in the folder's directory.
	FolderFile = "yarilo-crypt-keys"
	// UserFile holds the user's key, in the account's store root.
	UserFile = "yarilo-crypt-user"
)

// Key types (§14.1, storage.mail_crypt.key_type).
const (
	X25519 = "x25519"
	Hybrid = "hybrid"
)

// Folder is the content of FolderFile.
type Folder struct {
	Version int `json:"v"`
	// Active is the key new mail of the folder is sealed to.
	Active string      `json:"active"`
	Keys   []FolderKey `json:"keys"`
	// Shares are the copies of the folder's keys for those granted the read
	// right (§14.7).
	Shares []Share `json:"shares,omitempty"`
}

// WrapUser is a Share wrapped to the grantee's own user key, the only kind.
const WrapUser = "user"

// Share is one grantee's copy of one folder key, under user_key: password.
type Share struct {
	// Grantee is the user's name.
	Grantee string `json:"grantee"`
	Key     string `json:"key"`
	Wrap    string `json:"wrap"`
	Private string `json:"private,omitempty"`
	// Next is the same key wrapped to the grantee's next user key, while
	// user-key generate --rewrap-folders runs (see FolderKey.Next).
	Next string `json:"next,omitempty"`
}

// SharesOf are the grantee's copies.
func (f *Folder) SharesOf(grantee string) []Share {
	if f == nil {
		return nil
	}
	var out []Share
	for _, sh := range f.Shares {
		if sh.Grantee == grantee {
			out = append(out, sh)
		}
	}
	return out
}

// UnwrapShare opens a copy with the grantee's user key.
func UnwrapShare(sh Share, with age.Identity) (age.Identity, error) {
	return unwrapEither(sh.Private, sh.Next, with)
}

// FolderKey is one key of a folder: its public half, and its private half
// wrapped to the user's key.
type FolderKey struct {
	ID      string `json:"id"`
	Public  string `json:"public"`
	Private string `json:"private"`
	// User is the public half of the user key Private is wrapped to; a key
	// wrapped to a user key that is no longer the user's is replaced before
	// the next save (MAILCRYPT §14.3). Empty in a file written before it was
	// recorded, which counts as the current one.
	User string `json:"user,omitempty"`
	// Next and NextUser are the same key wrapped to the user key that
	// user-key generate --rewrap-folders is about to install. They are
	// written to every folder before the new user key file, so a crash at any
	// point leaves each key opening with whichever user key the file holds;
	// Promote moves them into Private and User once the user key is in place.
	Next     string `json:"next,omitempty"`
	NextUser string `json:"next_user,omitempty"`
}

// Promote makes the next wrapping the key's own, once the user key it is
// wrapped to is installed.
func (k *FolderKey) Promote() {
	if k.Next == "" {
		return
	}
	k.Private, k.User, k.Next, k.NextUser = k.Next, k.NextUser, "", ""
}

// PromoteShare does the same for a copy.
func (sh *Share) PromoteShare() {
	if sh.Next == "" {
		return
	}
	sh.Private, sh.Next = sh.Next, ""
}

// User is the content of UserFile.
type User struct {
	Version int `json:"v"`
	// Protection says what wraps Private: "server" (the server key) or
	// "password" (a key derived from the login password by scrypt, its salt in
	// Private's header); under "none" Private is empty, the key being kept off
	// the mail volume.
	Protection string `json:"protection"`
	Public     string `json:"public"`
	Private    string `json:"private,omitempty"`
}

// ActiveKey is the key new mail is sealed to, nil when there is none.
func (f *Folder) ActiveKey() *FolderKey {
	if f == nil {
		return nil
	}
	for i := range f.Keys {
		if f.Keys[i].ID == f.Active {
			return &f.Keys[i]
		}
	}
	return nil
}

// Recipient is the key's public half.
func (k *FolderKey) Recipient() (age.Recipient, error) { return parseRecipient(k.Public) }

// Identity unwraps the key's private half with the user's key.
func (k *FolderKey) Identity(user age.Identity) (age.Identity, error) {
	return unwrapEither(k.Private, k.Next, user)
}

// unwrapEither opens wrapped, and next when the identity is not the one
// wrapped was made for: a user key replaced while its folders were re-wrapped.
func unwrapEither(wrapped, next string, with age.Identity) (age.Identity, error) {
	id, err := unwrapIdentity(wrapped, with)
	if err != nil && next != "" && errors.Is(err, age.ErrIncorrectIdentity) {
		return unwrapIdentity(next, with)
	}
	return id, err
}

// NewIdentity makes a key of keyType, the identity and its recipient string.
func NewIdentity(keyType string) (age.Identity, string, error) {
	switch keyType {
	case X25519, "":
		id, err := age.GenerateX25519Identity()
		if err != nil {
			return nil, "", err
		}
		return id, id.Recipient().String(), nil
	case Hybrid:
		id, err := age.GenerateHybridIdentity()
		if err != nil {
			return nil, "", err
		}
		return id, id.Recipient().String(), nil
	}
	return nil, "", fmt.Errorf("keyfile: key type %q is neither x25519 nor hybrid", keyType)
}

// NewFolderKey makes a folder key of keyType with its private half wrapped to
// the user's key, and returns its identity for the caller's cache.
func NewFolderKey(keyType string, user age.Recipient) (FolderKey, age.Identity, error) {
	id, pub, err := NewIdentity(keyType)
	if err != nil {
		return FolderKey{}, nil, err
	}
	priv, err := WrapIdentity(id, user)
	if err != nil {
		return FolderKey{}, nil, err
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return FolderKey{}, nil, err
	}
	return FolderKey{ID: hex.EncodeToString(raw[:]), Public: pub, Private: priv, User: RecipientString(user)}, id, nil
}

// RecipientString is a recipient's text form, "" for one without it.
func RecipientString(r age.Recipient) string {
	if s, ok := r.(fmt.Stringer); ok {
		return s.String()
	}
	return ""
}

// WrapIdentity seals an identity's text form to to, base64 for the JSON.
func WrapIdentity(id age.Identity, to age.Recipient) (string, error) {
	s, ok := id.(fmt.Stringer)
	if !ok {
		return "", fmt.Errorf("keyfile: identity %T has no text form", id)
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, to)
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(w, s.String()); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func unwrapIdentity(wrapped string, with age.Identity) (age.Identity, error) {
	raw, err := base64.StdEncoding.DecodeString(wrapped)
	if err != nil {
		return nil, fmt.Errorf("keyfile: wrapped key: %w", err)
	}
	r, err := age.Decrypt(bytes.NewReader(raw), with)
	if err != nil {
		return nil, fmt.Errorf("keyfile: unwrap: %w", err)
	}
	text, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	ids, err := age.ParseIdentities(bytes.NewReader(text))
	if err != nil || len(ids) != 1 {
		return nil, fmt.Errorf("keyfile: unwrapped key does not parse")
	}
	return ids[0], nil
}

func parseRecipient(s string) (age.Recipient, error) {
	rs, err := age.ParseRecipients(bytes.NewReader([]byte(s)))
	if err != nil || len(rs) != 1 {
		return nil, fmt.Errorf("keyfile: public key %q does not parse", s)
	}
	return rs[0], nil
}

// UserRecipient is the user key's public half.
func (u *User) Recipient() (age.Recipient, error) { return parseRecipient(u.Public) }

// Identity unwraps the user key with the server key (protection "server").
func (u *User) Identity(server []age.Identity) (age.Identity, error) {
	if u.Protection != "server" {
		return nil, fmt.Errorf("keyfile: user key protection %q is not unwrapped by the server key", u.Protection)
	}
	raw, err := base64.StdEncoding.DecodeString(u.Private)
	if err != nil {
		return nil, fmt.Errorf("keyfile: wrapped user key: %w", err)
	}
	r, err := age.Decrypt(bytes.NewReader(raw), server...)
	if err != nil {
		return nil, fmt.Errorf("keyfile: unwrap user key: %w", err)
	}
	text, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	ids, err := age.ParseIdentities(bytes.NewReader(text))
	if err != nil || len(ids) != 1 {
		return nil, errors.New("keyfile: unwrapped user key does not parse")
	}
	return ids[0], nil
}

// PasswordWorkFactor is the scrypt cost of a user key under "password":
// N = 2^15 with r = 8 and p = 1, 32 MiB of memory a derivation (§14.4). A
// file asking for more is refused, so a planted one cannot make a login
// derive for minutes.
const PasswordWorkFactor = 15

// ErrWrongPassword is a password that does not open the user key.
var ErrWrongPassword = errors.New("keyfile: the password does not open the user key")

// WrapIdentityWithPassword seals an identity's text form under password,
// through age's scrypt recipient: a fresh 16-byte salt each time.
func WrapIdentityWithPassword(id age.Identity, password []byte) (string, error) {
	s, ok := id.(fmt.Stringer)
	if !ok {
		return "", fmt.Errorf("keyfile: identity %T has no text form", id)
	}
	r, err := age.NewScryptRecipient(string(password))
	if err != nil {
		return "", errors.New("keyfile: an empty password wraps nothing")
	}
	r.SetWorkFactor(PasswordWorkFactor)
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, r)
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(w, s.String()); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// IdentityWithPassword unwraps the user key with the login password
// (protection "password"); ErrWrongPassword when it does not open it.
func (u *User) IdentityWithPassword(password []byte) (age.Identity, error) {
	if u.Protection != "password" {
		return nil, fmt.Errorf("keyfile: user key protection %q is not unwrapped by a password", u.Protection)
	}
	i, err := age.NewScryptIdentity(string(password))
	if err != nil {
		return nil, ErrWrongPassword
	}
	i.SetMaxWorkFactor(PasswordWorkFactor)
	id, err := unwrapIdentity(u.Private, i)
	if errors.Is(err, age.ErrIncorrectIdentity) {
		return nil, ErrWrongPassword
	}
	return id, err
}

// ReadFolder reads dir's FolderFile; a folder without one answers nil.
func ReadFolder(dir string) (*Folder, error) {
	var f Folder
	ok, err := readJSON(filepath.Join(dir, FolderFile), &f)
	if !ok || err != nil {
		return nil, err
	}
	return &f, nil
}

// ReadUser reads root's UserFile; an account without one answers nil.
func ReadUser(root string) (*User, error) {
	var u User
	ok, err := readJSON(filepath.Join(root, UserFile), &u)
	if !ok || err != nil {
		return nil, err
	}
	return &u, nil
}

// WriteFolder replaces dir's FolderFile durably.
func WriteFolder(dir string, f *Folder) error {
	f.Version = 1
	return writeJSON(dir, FolderFile, f)
}

// WriteUser replaces root's UserFile durably.
func WriteUser(root string, u *User) error {
	u.Version = 1
	return writeJSON(root, UserFile, u)
}

// reads counts the key files read, for a test that a save reads none it did
// not read before.
var reads atomic.Int64

// Reads is how many key files this process has read.
func Reads() int64 { return reads.Load() }

func readJSON(path string, v any) (bool, error) {
	reads.Add(1)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return false, fmt.Errorf("keyfile: %s: %w", path, err)
	}
	return true, nil
}

// TempPrefix starts the name of a key file being written: name + TempPrefix +
// a random part. Not a leading dot, which maildir reads as a subfolder. A
// driver's walk skips the key files and these by their names.
const TempPrefix = ".tmp-"

// IsKeyFile reports whether a directory entry is a key file or one being
// written, which a driver's walk treats as neither a folder nor a message.
func IsKeyFile(name string) bool {
	for _, f := range []string{FolderFile, UserFile} {
		if name == f || strings.HasPrefix(name, f+TempPrefix) {
			return true
		}
	}
	return false
}

// writeJSON is the durability order of §14.3: write aside, fsync, rename into
// place, fsync the directory. A key the caller then seals to is on disk
// before the first body sealed to it. A file left aside by a crash between
// the write and the rename is removed here, at the next rewrite.
func writeJSON(dir, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	// By name, not a glob: a folder named [Gmail] would read as a pattern.
	if ents, err := os.ReadDir(dir); err == nil {
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), name+TempPrefix) {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	tmp, err := os.CreateTemp(dir, name+TempPrefix+"*")
	if err != nil {
		return err
	}
	clean := func(e error) error {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return e
	}
	if _, err := tmp.Write(data); err != nil {
		return clean(err)
	}
	if err := tmp.Sync(); err != nil {
		return clean(err)
	}
	if err := tmp.Close(); err != nil {
		return clean(err)
	}
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
