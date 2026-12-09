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

// FormatReference marks a key taken from the reference's store (§14.2,
// §14.13): its value is the reference's attribute verbatim, opened by the
// reference's parser, never sealed to. A record without Format is ours.
const FormatReference = "reference"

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
	// Format is FormatReference for a copy the reference made: Private is
	// its attribute value, wrapped to the reader's reference user key, or
	// kept as it is for anyone (Wrap "none").
	Format  string `json:"format,omitempty"`
	Private string `json:"private,omitempty"`
	// User is the public half of the grantee's user key Private is wrapped
	// to; empty in a copy written before it was recorded, which counts as the
	// grantee's active key.
	User string `json:"user,omitempty"`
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

// UnwrapShare opens a copy of one of f's keys with the grantee's user key,
// and checks it against that key's public half.
func (f *Folder) UnwrapShare(sh Share, with age.Identity) (age.Identity, error) {
	id, err := unwrapIdentity(sh.Private, with)
	if err != nil {
		return nil, err
	}
	for i := range f.Keys {
		if f.Keys[i].ID == sh.Key {
			return id, matchPublic(id, f.Keys[i].Public)
		}
	}
	return nil, fmt.Errorf("keyfile: a copy names key %s, which the folder does not have", sh.Key)
}

// ErrPublicMismatch is a private half whose public half is not the one on
// file: a damaged or planted key file. Nothing is sealed to such a key.
var ErrPublicMismatch = errors.New("keyfile: the private half does not match the public half on file")

// PublicOf is the public half of an identity, as a key file stores it.
func PublicOf(id age.Identity) string {
	if r := recipientOfIdentity(id); r != nil {
		return RecipientString(r)
	}
	return ""
}

// RepairPublic sets key keyID's public half to id's, the private half it
// unwrapped to; false when f has no such key or it already matches.
func (f *Folder) RepairPublic(keyID string, id age.Identity) bool {
	pub := PublicOf(id)
	for i := range f.Keys {
		if f.Keys[i].ID == keyID && pub != "" && f.Keys[i].Public != pub {
			f.Keys[i].Public = pub
			return true
		}
	}
	return false
}

// RepairPublic sets the public half of the user key on file as old to id's,
// the active pointer with it; false when there is no such key.
func (u *User) RepairPublic(old string, id age.Identity) bool {
	pub := PublicOf(id)
	if pub == "" || pub == old {
		return false
	}
	for i := range u.Keys {
		if u.Keys[i].Public == old {
			u.Keys[i].Public = pub
			if u.Active == old {
				u.Active = pub
			}
			return true
		}
	}
	return false
}

// matchPublic checks an unwrapped identity against the public half on file.
func matchPublic(id age.Identity, public string) error {
	r := recipientOfIdentity(id)
	if r == nil || RecipientString(r) != public {
		return ErrPublicMismatch
	}
	return nil
}

// FolderKey is one key of a folder: its public half, and its private half
// wrapped to the user's key.
type FolderKey struct {
	ID string `json:"id"`
	// Format is FormatReference for a key taken from the reference's store:
	// ID is its key id, Public its public key attribute, Private its private
	// key attribute verbatim, User the key id of the reference user key that
	// wraps it.
	Format  string `json:"format,omitempty"`
	Public  string `json:"public"`
	Private string `json:"private"`
	// User is the public half of the user key Private is wrapped to, which
	// opens it (MAILCRYPT §14.2); a key wrapped to a user key that is no
	// longer the active one is replaced before the next save (§14.3). Empty
	// in a file written before it was recorded, which counts as the active.
	User string `json:"user,omitempty"`
}

// User is the content of UserFile: every key the user has had, each wrapped
// as it was made, and the active one, which new folder keys are wrapped to
// (MAILCRYPT §14.2). A new key is added and made active; an old one stays, so
// a folder key wrapped to it keeps opening.
type User struct {
	Version int       `json:"v"`
	Active  string    `json:"active"`
	Keys    []UserKey `json:"keys"`
}

// UserKey is one user key.
type UserKey struct {
	// Protection says what wraps Private: "server" (the server key),
	// "password" (a key derived from a login password by scrypt, its salt in
	// Private's header), or "none" (Private is the key itself, kept in the
	// METADATA dict, never on the mail volume).
	//
	// A FormatReference key's Public is its key id and Private its attribute
	// value: Protection "password" (the login password opens it), "key"
	// (wrapped to the reference's global key, a reference_keys entry),
	// "none" (kept in the METADATA dict) or "server" (a none value wrapped
	// with age to the server key, so it is never plain on the mail volume).
	Protection string `json:"protection"`
	Format     string `json:"format,omitempty"`
	Public     string `json:"public"`
	Private    string `json:"private,omitempty"`
}

// IsReference reports whether k was taken from the reference's store.
func (k *UserKey) IsReference() bool { return k != nil && k.Format == FormatReference }

// IsReference reports whether k was taken from the reference's store.
func (k *FolderKey) IsReference() bool { return k != nil && k.Format == FormatReference }

// ActiveKey is the active key, nil in an empty file.
func (u *User) ActiveKey() *UserKey {
	if u == nil {
		return nil
	}
	return u.Key(u.Active)
}

// Key is the key with public half pub, nil when the user has none.
func (u *User) Key(pub string) *UserKey {
	if u == nil {
		return nil
	}
	for i := range u.Keys {
		if u.Keys[i].Public == pub {
			return &u.Keys[i]
		}
	}
	return nil
}

// Clone is a copy a caller may change.
func (u *User) Clone() *User {
	if u == nil {
		return nil
	}
	c := *u
	c.Keys = append([]UserKey(nil), u.Keys...)
	return &c
}

// Add makes k the active key, keeping every other.
func (u *User) Add(k UserKey) {
	u.Keys = append(u.Keys, k)
	u.Active = k.Public
}

// userFileV0 is the file as written before it held several keys: one key,
// which reads as the only and active one.
type userFileV0 struct {
	Protection string `json:"protection"`
	Public     string `json:"public"`
	Private    string `json:"private"`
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
	id, err := unwrapIdentity(k.Private, user)
	if err != nil {
		return nil, err
	}
	return id, matchPublic(id, k.Public)
}

// NewIdentity makes a key of keyType, the identity and its recipient string;
// "" is Hybrid, the default.
func NewIdentity(keyType string) (age.Identity, string, error) {
	id, pub, err := newIdentity(keyType)
	if err == nil && TestNewPublic != nil {
		pub = TestNewPublic(pub)
	}
	return id, pub, err
}

// TestNewPublic replaces a new key's public half. Test seam: the check
// before a key file is written must catch a pair that does not match.
var TestNewPublic func(string) string

// CheckPair checks a key's public half against its private half, before the
// key is written and after it is unwrapped.
func CheckPair(id age.Identity, public string) error { return matchPublic(id, public) }

func newIdentity(keyType string) (age.Identity, string, error) {
	switch keyType {
	case X25519:
		id, err := age.GenerateX25519Identity()
		if err != nil {
			return nil, "", err
		}
		return id, id.Recipient().String(), nil
	case Hybrid, "":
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
	if err := CheckPair(id, pub); err != nil {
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

// ParseRecipient parses one public half as a key file stores it.
func ParseRecipient(s string) (age.Recipient, error) { return parseRecipient(s) }

func parseRecipient(s string) (age.Recipient, error) {
	rs, err := age.ParseRecipients(bytes.NewReader([]byte(s)))
	if err != nil || len(rs) != 1 {
		return nil, fmt.Errorf("keyfile: public key %q does not parse", s)
	}
	return rs[0], nil
}

// Recipient is the key's public half.
func (u *UserKey) Recipient() (age.Recipient, error) { return parseRecipient(u.Public) }

// Identity unwraps the user key with the server key (protection "server").
func (u *UserKey) Identity(server []age.Identity) (age.Identity, error) {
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
	return ids[0], matchPublic(ids[0], u.Public)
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
func (u *UserKey) IdentityWithPassword(password []byte) (age.Identity, error) {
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
	if err != nil {
		return nil, err
	}
	return id, matchPublic(id, u.Public)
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
	var u struct {
		User
		userFileV0
	}
	ok, err := readJSON(filepath.Join(root, UserFile), &u)
	if !ok || err != nil {
		return nil, err
	}
	out := u.User
	if len(out.Keys) == 0 && u.Public != "" {
		out.Add(UserKey{Protection: u.userFileV0.Protection, Public: u.userFileV0.Public, Private: u.userFileV0.Private})
	}
	return &out, nil
}

// ParseUser reads a User from its JSON text, the form the METADATA dict keeps
// under none; text that is one identity, as written before, is its only key.
func ParseUser(text string) (*User, error) {
	var u User
	if strings.HasPrefix(strings.TrimSpace(text), "{") {
		if err := json.Unmarshal([]byte(text), &u); err != nil {
			return nil, fmt.Errorf("keyfile: stored user keys: %w", err)
		}
		return &u, nil
	}
	ids, err := age.ParseIdentities(strings.NewReader(text))
	if err != nil || len(ids) != 1 {
		return nil, errors.New("keyfile: a stored user key does not parse")
	}
	pub := RecipientString(recipientOfIdentity(ids[0]))
	u.Add(UserKey{Protection: "none", Public: pub, Private: strings.TrimSpace(text)})
	return &u, nil
}

// Format is u's JSON text, for the METADATA dict.
func (u *User) Format() (string, error) {
	u.Version = 1
	b, err := json.Marshal(u)
	return string(b), err
}

// IdentityNone is a none key's identity: Private is the key itself.
func (u *UserKey) IdentityNone() (age.Identity, error) {
	if u.Protection != "none" {
		return nil, fmt.Errorf("keyfile: user key protection %q is not kept in clear", u.Protection)
	}
	ids, err := age.ParseIdentities(strings.NewReader(u.Private))
	if err != nil || len(ids) != 1 {
		return nil, errors.New("keyfile: a stored user key does not parse")
	}
	return ids[0], nil
}

func recipientOfIdentity(id age.Identity) age.Recipient {
	switch k := id.(type) {
	case *age.X25519Identity:
		return k.Recipient()
	case *age.HybridIdentity:
		return k.Recipient()
	}
	return nil
}

// WriteFolder replaces dir's FolderFile durably.
func WriteFolder(dir string, f *Folder) error {
	f.Version = 1
	return writeJSON(dir, FolderFile, f)
}

// RemoveUser removes root's UserFile, when the keys move to the METADATA
// dict; none there is not an error.
func RemoveUser(root string) error {
	err := os.Remove(filepath.Join(root, UserFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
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

// WrapText seals text to to with age, base64: a reference user key kept as
// it is by the reference is wrapped so on the mail volume (§14.2).
func WrapText(text string, to age.Recipient) (string, error) {
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, to)
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(w, text); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// UnwrapText opens what WrapText sealed.
func UnwrapText(wrapped string, ids []age.Identity) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(wrapped)
	if err != nil {
		return "", fmt.Errorf("keyfile: wrapped value: %w", err)
	}
	r, err := age.Decrypt(bytes.NewReader(raw), ids...)
	if err != nil {
		return "", fmt.Errorf("keyfile: unwrap value: %w", err)
	}
	b, err := io.ReadAll(r)
	return string(b), err
}

// AddReference adds a reference user key unless the user has it already; it
// never becomes the active key.
func (u *User) AddReference(k UserKey) bool {
	k.Format = FormatReference
	if u.Key(k.Public) != nil {
		return false
	}
	u.Keys = append(u.Keys, k)
	return true
}

// AddReference adds a reference folder key unless the folder has it already;
// it never becomes the active key.
func (f *Folder) AddReference(k FolderKey) bool {
	k.Format = FormatReference
	for i := range f.Keys {
		if f.Keys[i].ID == k.ID {
			return false
		}
	}
	f.Keys = append(f.Keys, k)
	return true
}

// AddReferenceShare adds a reference copy unless the folder has it already.
func (f *Folder) AddReferenceShare(sh Share) bool {
	sh.Format = FormatReference
	for _, o := range f.Shares {
		if o.Grantee == sh.Grantee && o.Key == sh.Key {
			return false
		}
	}
	f.Shares = append(f.Shares, sh)
	return true
}

// WrapTextWithPassword seals text under password with age's scrypt
// recipient, as a user key of ours is: a reference user key carried through
// a password change (§14.2).
func WrapTextWithPassword(text string, password []byte) (string, error) {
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
	if _, err := io.WriteString(w, text); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// UnwrapTextWithPassword opens what WrapTextWithPassword sealed;
// ErrWrongPassword when password does not.
func UnwrapTextWithPassword(wrapped string, password []byte) (string, error) {
	i, err := age.NewScryptIdentity(string(password))
	if err != nil {
		return "", ErrWrongPassword
	}
	i.SetMaxWorkFactor(PasswordWorkFactor)
	raw, err := base64.StdEncoding.DecodeString(wrapped)
	if err != nil {
		return "", fmt.Errorf("keyfile: wrapped value: %w", err)
	}
	r, err := age.Decrypt(bytes.NewReader(raw), i)
	if errors.Is(err, age.ErrIncorrectIdentity) {
		return "", ErrWrongPassword
	}
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(r)
	return string(b), err
}
