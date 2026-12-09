package mailcrypt

import (
	"bufio"
	"crypto/ecdh"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/agestream"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// ErrPlanted refuses a body that already carries an encryption signature
// yarilo did not put there.
var ErrPlanted = errors.New("mailcrypt: body already carries an encryption signature")

// ErrNoKey is a body whose key is not configured.
var ErrNoKey = errors.New("mailcrypt: no key for this body")

// ErrKeyless refuses a save in a process that holds no keys.
var ErrKeyless = errors.New("mailcrypt: this process holds no keys and saves no body")

// Options configure a Layer; the zero value writes plaintext and still
// refuses planted ciphertext.
type Options struct {
	// Recipients encrypt new bodies; none writes plaintext.
	Recipients []age.Recipient
	// Identities open age bodies; several during a key rotation.
	Identities []age.Identity
	// ReferenceKeys open bodies in the reference format.
	ReferenceKeys []*ecdh.PrivateKey
	// Cache holds decrypted reference-format bodies; nil streams them.
	Cache *Cache
	// Ring holds folder keys under keys: folder. Under keys: global it is
	// nil, or reads the folder keys a store already has (RingReadOnly).
	Ring *Ring
	// RingReadOnly is keys: global with a Ring: folder keys open the mail
	// sealed to them (§14.6), none is made and the layer seals to
	// Recipients.
	RingReadOnly bool

	// ids are Identities as configured, outside the key cache: Probe asks
	// which one opens a stanza, which the cache does not answer.
	ids []age.Identity
	// sealTo is a folder view's recipient, parsed only when the view seals:
	// a view built to read never parses the folder's public key. sealPubs
	// are its text, which Writes and Probe read (docs-internal#399).
	sealTo   func() ([]age.Recipient, error)
	sealPubs []string
}

// recipients are what a body is sealed to: Recipients, or a folder view's,
// parsed now.
func (l *Layer) recipients() ([]age.Recipient, error) {
	o := l.opts()
	if len(o.Recipients) > 0 || o.sealTo == nil {
		return o.Recipients, nil
	}
	return o.sealTo()
}

// Layer seals bodies on their way to a storage driver and opens them on the
// way back. It is safe for concurrent use.
type Layer struct {
	o       Options
	driver  string // the metrics' driver label
	keyless bool   // Keyless: no keys read, no body saved
	// noKey is a folder view of a folder without a key yet: Seal refuses
	// rather than write plaintext.
	noKey bool
	// base is the layer a view was taken from, nil for the layer itself.
	base *Layer
	// locked is a folder view whose user key is locked (password mode, no
	// session holding it): it seals, and a body only its folder key opens
	// answers ErrUserKeyLocked; or another user's folder the reader has no
	// copy of the key for, answering ErrNoShareCopy (lockErr).
	locked  bool
	lockErr error
	// keyLocked is a view of which no key of the folder opens: the user key
	// they are wrapped to is locked, or the reader holds no copy. Mail of the
	// folder sealed to a folder key does not open in it.
	keyLocked bool
	// user, folder and dir name a folder view in the log of a refusal.
	user, folder, dir string
}

// KeyLocked reports whether no key of the folder opens in this view: under
// user_key: password a process without the session's key, or a reader
// without a copy. A caller that would only fail opening the folder's sealed
// mail decides before it tries (docs-internal#402).
func (l *Layer) KeyLocked() bool { return l != nil && l.keyLocked }

// Base is the layer a view was taken from, the layer itself when it is one.
func (l *Layer) Base() *Layer {
	if l != nil && l.base != nil {
		return l.base
	}
	return l
}

// New returns a Layer; a nil *Layer behaves as New(Options{}). The
// identities are wrapped in one key cache, which every ForDriver copy shares.
func New(o Options) *Layer {
	if len(o.Identities) > 0 {
		o.ids = o.Identities
		o.Identities = []age.Identity{newKeyCache(o.Identities, keyCacheSize, cacheTTL)}
	}
	// Under folder keys only a view seals: a caller that skipped For or
	// ForUser is refused, never written plaintext.
	return &Layer{o: o, noKey: o.Ring != nil && !o.RingReadOnly}
}

// Keyless is the layer of a process that reads sizes and never a body: it
// reads no key file, opens plaintext, tells an age body's size from its header,
// fails a reference-format size and refuses every save, so the configured
// write mode cannot fall back to plaintext in it.
func Keyless() *Layer { return &Layer{keyless: true} }

// ForDriver is the same layer counting its metrics under driver.
func (l *Layer) ForDriver(driver string) *Layer {
	return &Layer{o: l.opts(), driver: driver, keyless: l != nil && l.keyless, noKey: l != nil && l.noKey}
}

// HasKey reports whether a view can seal: false for a folder or user view
// whose key is not made yet, and for the layer itself under folder keys.
func (l *Layer) HasKey() bool { return l == nil || !l.noKey }

// KeyRing is the folder keys' ring, nil under global keys.
func (l *Layer) KeyRing() *Ring {
	if !l.FolderKeys() || l.keyless {
		return nil
	}
	return l.o.Ring
}

// FolderKeys reports whether the layer seals each folder to its own key.
func (l *Layer) FolderKeys() bool { return l != nil && l.o.Ring != nil && !l.o.RingReadOnly }

// Locked reports whether a folder view cannot open what its folder key
// sealed: user_key: password with no session holding the key. It seals.
func (l *Layer) Locked() bool { return l != nil && l.locked }

// ReadsFolderKeys reports whether folder keys are read: under keys: folder,
// and under keys: global with a read-only ring (§14.6).
func (l *Layer) ReadsFolderKeys() bool { return l.readRing() != nil }

// readRing is the ring folder keys are read through, under either keys
// setting; nil when there is none.
func (l *Layer) readRing() *Ring {
	if l == nil || l.keyless {
		return nil
	}
	return l.o.Ring
}

// EnsureFolderKey makes ref's key when it has none; the caller holds the
// owner's thread lock. Under global keys it does nothing.
func (l *Layer) EnsureFolderKey(ref FolderRef) error {
	if !l.FolderKeys() || l.keyless {
		return nil
	}
	return l.o.Ring.EnsureFolderKey(ref)
}

// NeedsFolderKey reports, without a lock, whether ref's folder has no key yet,
// or an active key wrapped to a user key that is no longer the user's: the
// caller then takes the owner's thread lock and calls EnsureFolderKey.
func (l *Layer) NeedsFolderKey(ref FolderRef) bool {
	if !l.FolderKeys() || l.keyless {
		return false
	}
	f, err := l.o.Ring.folder(ref.Dir)
	if err != nil {
		return false
	}
	active := f.ActiveKey()
	if active == nil {
		return true
	}
	stale, err := l.o.Ring.wrappedToOldUserKey(ref, active)
	return err == nil && stale
}

// EnsureUserKey makes the user's key when there is none; the caller holds the
// owner's thread lock. Under global keys it does nothing.
func (l *Layer) EnsureUserKey(ref FolderRef) error {
	if !l.FolderKeys() || l.keyless {
		return nil
	}
	return l.o.Ring.EnsureUserKey(ref)
}

// PasswordMode reports whether user keys open only with the login password,
// under keys: folder or, with folder keys to read, keys: global (§14.6).
func (l *Layer) PasswordMode() bool {
	return l.readRing() != nil && l.o.Ring.o.UserKey == "password"
}

// UnlockUser opens ref's user key with the login password, for the session or
// request that brought it to keep in its FolderRefs (MAILCRYPT §14.4). With
// create, a user with no key gets one, and the caller holds the owner's
// thread lock; without it such a user answers ErrNoUserKey. Outside password
// mode, and under keys: global for a user with no key, it answers nil.
func (l *Layer) UnlockUser(ref FolderRef, password []byte, create bool) (age.Identity, error) {
	if !l.PasswordMode() {
		return nil, nil
	}
	if l.o.RingReadOnly {
		// Under keys: global no user key is made: a user without one never
		// had folder keys to read.
		id, err := l.o.Ring.Unlock(ref, password, false)
		if errors.Is(err, ErrNoUserKey) {
			return nil, nil
		}
		return id, err
	}
	return l.o.Ring.Unlock(ref, password, create)
}

// ChangeUserPassword changes, clears or protects ref's user key by its own
// protection, whatever user_key says (Ring.ChangePassword); the caller holds
// the owner's thread lock.
func (l *Layer) ChangeUserPassword(ref FolderRef, old, new []byte) error {
	if l.o.Ring == nil {
		return ErrNoPasswordKey
	}
	return l.o.Ring.ChangePassword(ref, old, new)
}

// GenerateUserKey makes a new user key for ref's user (Ring.GenerateUserKey);
// rw names the key files to re-wrap and their locks, nil without
// --rewrap-folders (the caller then holds the owner's thread lock).
func (l *Layer) GenerateUserKey(ref FolderRef, password []byte, rw *mailbox.KeyRewrap) (folders, copies int, err error) {
	if !l.FolderKeys() || l.keyless {
		return 0, 0, mailbox.ErrNoKeyStore
	}
	g, err := l.o.Ring.GenerateUserKey(ref, password, rw)
	return g.Folders, g.Copies, err
}

// RewrapFolders re-wraps rw's key files to ref's active user key
// (Ring.RewrapFolders).
func (l *Layer) RewrapFolders(ref FolderRef, password []byte, rw *mailbox.KeyRewrap) (folders, copies int, err error) {
	if !l.FolderKeys() || l.keyless {
		return 0, 0, mailbox.ErrNoKeyStore
	}
	g, err := l.o.Ring.RewrapFolders(ref, password, rw)
	return g.Folders, g.Copies, err
}

// ForUser is the view for what belongs to the account and to no folder: JMAP
// uploads. Under folder keys it seals to the user's key, which must exist
// (EnsureUserKey under the owner's lock), and opens with it and the global
// identities; under global keys it is the layer itself.
func (l *Layer) ForUser(ref FolderRef) (*Layer, error) {
	if !l.FolderKeys() || l.keyless {
		return l, nil
	}
	rcpt, err := l.o.Ring.loadUser(ref)
	if err != nil {
		return nil, err
	}
	o := l.o
	o.Recipients = nil
	v := &Layer{driver: l.driver, base: l.Base()}
	if rcpt == nil {
		v.noKey = true
	} else {
		o.Recipients = []age.Recipient{rcpt}
		id, err := l.o.Ring.userIdentity(ref)
		if err != nil {
			return nil, err
		}
		o.Identities = append([]age.Identity{id}, l.o.Identities...)
	}
	v.o = o
	return v, nil
}

// For is the layer's view of one folder (§14.1). Under global keys it is the
// layer itself. Under folder keys it seals to the folder's active key, opens
// with every key of the folder and the global identities (mail sealed before
// the move to folder keys), and refuses a seal while the folder has no key.
func (l *Layer) For(ref FolderRef) (*Layer, error) {
	if l.readRing() == nil {
		return l, nil
	}
	f, err := l.o.Ring.folder(ref.Dir)
	if err != nil {
		return nil, err
	}
	if l.o.RingReadOnly && (f == nil || len(f.Keys) == 0) {
		return l, nil
	}
	o := l.o
	v := &Layer{driver: l.driver, base: l.Base(), user: ref.User, folder: ref.Folder, dir: ref.Dir}
	// Under keys: global the view seals to the global recipients; the
	// folder's keys only read.
	if !l.o.RingReadOnly {
		o.Recipients = nil
		if k := f.ActiveKey(); k != nil {
			ring, dir, key := l.o.Ring, ref.Dir, *k
			o.sealPubs = []string{key.Public}
			o.sealTo = func() ([]age.Recipient, error) {
				r, err := ring.recipientOf(dir, key)
				if err != nil {
					return nil, err
				}
				return []age.Recipient{r}, nil
			}
		} else {
			v.noKey = true
		}
	}
	ids, oldKeys, err := l.o.Ring.folderIdentities(ref, f)
	if oldKeys {
		// Mail sealed to those keys answers as locked; the rest opens.
		v.locked, v.lockErr = true, ErrUserKeyLocked
	}
	if errors.Is(err, ErrUserKeyLocked) || errors.Is(err, ErrNoShareCopy) {
		// Writes go on: sealing needs the folder's public key alone.
		v.locked, v.lockErr, ids, err = true, err, nil, nil
		v.keyLocked = true
	}
	if err != nil {
		return nil, err
	}
	ids, refKeys := splitReference(ids)
	if len(refKeys) > 0 {
		// The folder's reference keys open its reference-format mail. Such a
		// view streams it: the cache answers by the body alone, and would
		// hand one session's plaintext to a view without the key.
		o.ReferenceKeys = append(append([]*ecdh.PrivateKey(nil), refKeys...), l.o.ReferenceKeys...)
		o.Cache = nil
	}
	if len(ids) > 0 {
		// Each open of a body unwraps its file key, which the folder's keys do
		// only through a cache (docs-internal#398).
		folderIDs := ids
		if store := l.o.Ring.fileKeysFor(ref); store != nil {
			folderIDs = []age.Identity{&keyCache{ids: ids, store: store, scope: folderScope(f)}}
		}
		o.Identities = append(append([]age.Identity(nil), folderIDs...), l.o.Identities...)
		// Probe tells the active folder key from the others by these.
		o.ids = append(append([]age.Identity(nil), ids...), l.o.ids...)
	}
	v.o = o
	return v, nil
}

// lockedOr is why a locked view cannot open (ErrUserKeyLocked or
// ErrNoShareCopy), err otherwise.
func (l *Layer) lockedOr(err error) error {
	if l != nil && l.locked {
		if l.lockErr != nil {
			return l.lockErr
		}
		return ErrUserKeyLocked
	}
	return err
}

func (l *Layer) driverName() string {
	if l == nil || l.driver == "" {
		return "none"
	}
	return l.driver
}

func (l *Layer) opts() Options {
	if l == nil {
		return Options{}
	}
	return l.o
}

// Writes reports whether new bodies are encrypted.
func (l *Layer) Writes() bool { return len(l.opts().Recipients) > 0 || len(l.opts().sealPubs) > 0 }

// Guard refuses a body that starts with either signature and returns a
// reader of the whole body; a driver that rewrites line ends calls it on the
// raw input, before the rewrite could hide a signature.
func Guard(src io.Reader) (io.Reader, error) {
	br := bufio.NewReaderSize(src, 4096)
	head, err := br.Peek(PrefixLen)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return nil, err
	}
	if Classify(head) != Plain {
		return nil, ErrPlanted
	}
	return br, nil
}

// Seal copies src into dst, encrypted when the layer writes, and refuses a
// body that starts with either signature in both modes.
func (l *Layer) Seal(dst io.Writer, src io.Reader) error {
	if l != nil && l.keyless {
		return l.countFailure("seal", ErrKeyless)
	}
	if l != nil && l.noKey {
		return l.countFailure("seal", ErrNoFolderKey)
	}
	start := time.Now()
	br, err := Guard(src)
	if err != nil {
		return l.countFailure("seal", err)
	}
	if !l.Writes() {
		_, err := io.Copy(dst, br)
		return err
	}
	if err := l.Encrypt(dst, br); err != nil {
		return l.countFailure("seal", err)
	}
	metricSealed.WithLabelValues(l.driverName()).Inc()
	observe("seal", Age, start)
	return nil
}

// Encrypt copies src into dst, encrypted when the layer writes, with no
// signature check: for blobs, which may be any bytes, never for message
// bodies (Seal).
func (l *Layer) Encrypt(dst io.Writer, src io.Reader) error {
	if l != nil && l.keyless {
		return ErrKeyless
	}
	if l != nil && l.noKey {
		return ErrNoFolderKey
	}
	if !l.Writes() {
		_, err := io.Copy(dst, src)
		return err
	}
	rcpts, err := l.recipients()
	if err != nil {
		return err
	}
	w, err := agestream.NewWriter(dst, rcpts...)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, src); err != nil {
		return err
	}
	return w.Close()
}

// Body is a stored body: random access over its bytes and its length.
type Body interface {
	io.ReaderAt
	Size() int64
}

// Opened is a plaintext body: a stream, random access, its size and Close.
// It satisfies mailbox.RangeReader.
type Opened interface {
	io.ReadCloser
	io.ReaderAt
	Size() int64
}

// Open returns the plaintext of body; closer is closed with the result.
func (l *Layer) Open(body Body, closer io.Closer) (Opened, error) {
	start := time.Now()
	head := make([]byte, PrefixLen)
	n, err := body.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, closeWith(closer, err)
	}
	kind := Classify(head[:n])
	metricOpened.WithLabelValues(l.driverName(), kindName(kind)).Inc()
	var o Opened
	switch kind {
	case Age:
		// age refuses an empty identity list with an untyped error, which
		// would count as a body that does not verify.
		if len(l.opts().Identities) == 0 {
			return nil, closeWith(closer, l.countFailure("open", l.lockedOr(ErrNoKey)))
		}
		ra, size, err := agestream.NewReaderAt(body, body.Size(), l.opts().Identities...)
		if err != nil {
			kerr := keyErr(err)
			if errors.Is(kerr, ErrNoKey) {
				kerr = l.lockedOr(kerr)
			}
			return nil, closeWith(closer, l.countFailure("open", kerr))
		}
		o = newOpened(ra, size, closer)
	case Reference:
		if o, err = l.openReference(body, closer); err != nil {
			if errors.Is(err, ErrNoKey) {
				// A reference key of the folder this view could not open
				// leaves its mail locked, not keyless (§14.13).
				err = l.lockedOr(err)
			}
			return nil, l.countFailure("open", err)
		}
	default:
		return newOpened(body, body.Size(), closer), nil
	}
	observe("open", kind, start)
	return &countingOpened{Opened: o, l: l}, nil
}

// PlainSize is the plaintext length of body: from the header and the length
// for age, with no key; by decrypting for the reference format; the length
// itself for plaintext.
func (l *Layer) PlainSize(body Body) (int64, error) {
	head := make([]byte, PrefixLen)
	n, err := body.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	switch Classify(head[:n]) {
	case Age:
		return agestream.PlainSize(body, body.Size())
	case Reference:
		// Counted to the end: a corrupt body is an error, not the bytes that
		// decrypted before it.
		o, err := l.Open(body, nil)
		if err != nil {
			return 0, err
		}
		defer o.Close()
		return io.Copy(io.Discard, o)
	}
	return body.Size(), nil
}

func (l *Layer) openReference(body Body, closer io.Closer) (Opened, error) {
	if c := l.opts().Cache; c != nil {
		o, err := c.open(body, l.opts().ReferenceKeys)
		if err == nil {
			return withCloser(o, closer), nil
		}
		if !errors.Is(err, errBypass) {
			return nil, closeWith(closer, keyErr(err))
		}
	}
	rs, err := newRefStream(body, l.opts().ReferenceKeys, closer)
	if err != nil {
		return nil, closeWith(closer, keyErr(err))
	}
	return rs, nil
}

func keyErr(err error) error {
	var noMatch *age.NoIdentityMatchError
	if errors.As(err, &noMatch) || errors.Is(err, refstream.ErrNoKey) {
		return fmt.Errorf("%w: %w", ErrNoKey, err)
	}
	return err
}

func closeWith(c io.Closer, err error) error {
	if c != nil {
		_ = c.Close()
	}
	return err
}

// opened streams a ReaderAt from offset 0 and keeps random access.
type opened struct {
	*io.SectionReader
	closer io.Closer
}

func newOpened(ra io.ReaderAt, size int64, closer io.Closer) *opened {
	return &opened{SectionReader: io.NewSectionReader(ra, 0, size), closer: closer}
}

func (o *opened) Close() error {
	if o.closer == nil {
		return nil
	}
	return o.closer.Close()
}

type closing struct {
	Opened
	extra io.Closer
}

func withCloser(o Opened, c io.Closer) Opened { return &closing{Opened: o, extra: c} }

func (c *closing) Close() error {
	err := c.Opened.Close()
	if c.extra != nil {
		if e := c.extra.Close(); err == nil {
			err = e
		}
	}
	return err
}

// fileBody is a whole file as a Body.
type fileBody struct {
	*os.File
	size int64
}

func (f fileBody) Size() int64 { return f.size }

// OpenFile opens path and returns its plaintext; the file closes with it.
func (l *Layer) OpenFile(path string) (Opened, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return l.Open(fileBody{File: f, size: st.Size()}, f)
}

// PlainFileSize is the plaintext length of the file at path, size bytes on
// disk (PlainSize).
func (l *Layer) PlainFileSize(path string, size int64) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return l.PlainSize(fileBody{File: f, size: size})
}

// WithoutCache is the same layer reading the reference format as a stream: a
// bulk pass through every message must not fill the sessions' cache.
func (l *Layer) WithoutCache() *Layer {
	o := l.opts()
	o.Cache = nil
	keyless := l != nil && l.keyless
	driver := ""
	if l != nil {
		driver = l.driver
	}
	return &Layer{o: o, driver: driver, keyless: keyless}
}
