package dboxv2

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	agekey "filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/agestream"
	"github.com/yarilomail/yarilo/v2/internal/storage/folderstamp"
	"github.com/yarilomail/yarilo/v2/internal/storage/idxrebuild"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/crlf"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mboxenc"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxmetrics"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Directory layout constants pinned by the wire spec; changing them breaks the
// on-disk format the rest of the storage layer depends on.
const (
	sdboxRoot         = "sdbox"
	mailboxesDir      = "mailboxes"
	dboxMailsDir      = "dbox-Mails"
	controlDir        = "control"
	uidvalidityFile   = "yarilo-uidvalidity"
	legacyUIDValidity = "dovecot-uidvalidity"
	temporaryPrefix   = ".temp."
	sdboxMailPrefix   = "u."
	uidvalidityFormat = "%08x" // 8 hex digits, lowercase
)

// Backend is the sdbox MailboxBackend factory; per-user state lives in
// userMailbox.
type Backend struct {
	hostname string
	pid      int
	tmpSeq   atomic.Uint64 // per-process counter for unique .temp.* names
	locker   locks.Locker
	writeSem chan struct{} // nil = unlimited
	listUTF8 bool
	// fsync says what reaches the disk before a delivery is answered (#1847).
	fsync mailbox.FsyncMode
	// crypt seals bodies on save and opens them on fetch (MAILCRYPT).
	crypt *mailcrypt.Layer
}

// WithCrypt sets the layer that encrypts bodies at rest.
func WithCrypt(l *mailcrypt.Layer) Option {
	return func(b *Backend) { b.crypt = l.ForDriver(driverName) }
}

// Option configures a Backend at construction time.
type Option func(*Backend)

// WithFsync sets what a delivery makes durable before it is acknowledged.
func WithFsync(m mailbox.FsyncMode) Option {
	return func(b *Backend) { b.fsync = m }
}

// WithLocker wires a yarilo-locks client into the backend: every
// folder-mutating call (Save, Rename, Delete, Remove, AssignUID, Copy) takes
// the cross-process X lock on locks.MailboxKey(user, folder). A nil Locker
// keeps only the in-process sync.Mutex - never safe in production.
func WithLocker(l locks.Locker) Option {
	return func(b *Backend) { b.locker = l }
}

// WithMaxConcurrentWrites caps the number of concurrent Save() calls.
// Use 16-32 for spinning disks, 128-256 for SSDs. 0 means unlimited.
func WithMaxConcurrentWrites(n int) Option {
	return func(b *Backend) {
		if n > 0 {
			b.writeSem = make(chan struct{}, n)
		}
	}
}

// WithListUTF8 sets the on-disk folder name encoding: true (default) UTF-8,
// false modified-UTF-7 (RFC 3501 §5.1.3) for legacy installations.
func WithListUTF8(v bool) Option { return func(b *Backend) { b.listUTF8 = v } }

// New constructs an sdbox Backend.
func New(opts ...Option) *Backend {
	host, _ := os.Hostname()
	if host == "" {
		host = "localhost"
	}
	b := &Backend{hostname: host, pid: os.Getpid(), listUTF8: true, fsync: mailbox.FsyncOptimized}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// OpenUser returns a per-session handle bound to u.
func (b *Backend) OpenUser(u *mailbox.UserInfo) mailbox.UserMailbox {
	// No mail_path from userdb: default to <home>/sdbox. The resolved mailPath
	// is the sdbox root as-is; sdboxRoot() never re-appends a subdir.
	mailPath := u.MailPath
	if mailPath == "" {
		mailPath = filepath.Join(u.Home, sdboxRoot)
	}
	return &userMailbox{
		b:          b,
		home:       mailPath,
		separator:  mailbox.SepOrDefault(u.Separator),
		escapeChar: u.StorageEscapeChar,
		username:   u.Username,
		lockUser:   u.LockUser(),
		aclPlace:   aclPlaceOf(u, "sdbox"),
		owner:      locks.Owner(u.Username, u.LockID()),
		listUTF8:   b.listUTF8,
	}
}

// userMailbox is a per-session sdbox storage handle.
type userMailbox struct {
	// userKey is the user key this handle's session or request opened under
	// user_key: password (UnlockUser); nil otherwise. Never shared with
	// another handle (MAILCRYPT §14.4).
	userKey atomic.Pointer[agekey.Identity]
	// fileKeys are the file keys this session unwrapped through folder keys
	// under user_key: password; they go with userKey (docs-internal#398).
	fileKeys atomic.Pointer[mailcrypt.FileKeys]
	// shares: who reads this store, when it is another user's (MAILCRYPT §14.7).
	shares mailcrypt.SessionShares
	// aclPlace is where this store's ACL files live, for a first key's readers.
	aclPlace   mailcrypt.ACLPlace
	b          *Backend
	home       string
	separator  string // IMAP hierarchy separator; converted to "/" on disk (fs nesting)
	escapeChar string // storage-name escape char; "" disables escaping
	username   string
	lockUser   string // lock keys: the user, or a shared store's name
	owner      string
	listUTF8   bool
	mu         sync.Mutex
}

// HealCorruptFolder is the reactive self-heal: under the mailbox lock it
// expunges index records whose u.* file has vanished (targeted ExpungeMessage -
// QRESYNC tombstone + quota decrement, no ResetFolder, no UID assignment, so it
// cannot race a delivery), then clears the FSCKD marker in the SAME lock scope
// so a marker set by another process between scan and clear is not lost.
// Returns the expunged UIDs (the heal count) so the caller can invalidate their
// FTS documents. Called by the IMAP session when a folder carries the persisted
// FSCKD marker.
func (u *userMailbox) HealCorruptFolder(box mailbox.Box, idx mailbox.UserIndex, folder *mailbox.Folder) ([]mailbox.ExpungedCopy, error) {
	var expunged []mailbox.ExpungedCopy
	err := u.withMailboxLock(folder.Name, func() error {
		var e error
		expunged, e = idxrebuild.ExpungeMissing(box, idx, folder)
		if e != nil {
			return e
		}
		if cm, ok := idx.(mailbox.CorruptionMarker); ok {
			return cm.ClearFolderCorrupt(folder.ID)
		}
		return nil
	})
	return expunged, err
}

// withMailboxLock runs fn under the per-process Mutex, then the cross-process X
// lock on locks.MailboxKey(user, folder). The HoldsResource short-circuit
// handles the POP3 QUIT re-entrancy pattern.
func (u *userMailbox) withMailboxLock(folder string, fn func() error) error {
	return u.withMailboxLockSite(folder, "sdbox-folder", fn)
}

// withMailboxLockSite is the same with the reason recorded: an acquisition
// from an expunge and one from a rebuild cost the same and mean opposites.
func (u *userMailbox) withMailboxLockSite(folder, site string, fn func() error) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.b.locker == nil {
		return fn()
	}
	key := locks.MailboxKey(u.lockUser, folder)
	if held, err := locks.Reentrant(u.b.locker, key, site, false); err != nil {
		return err
	} else if held != locks.HoldNone {
		return fn()
	}
	// Renewed for as long as fn runs (#2835).
	return locks.Hold(locks.WithSite(context.Background(), site), u.b.locker, key, u.owner,
		locktimes.Get().MailTTL, locktimes.Get().MailWait, "sdbox/lock "+folder, func(context.Context) error { return fn() })
}

// ---- Init / Create / Delete / Rename --------------------------

// Init materialises the per-user tree (control/, mailboxes/INBOX/dbox-Mails/)
// and seeds yarilo-uidvalidity if absent.
func (u *userMailbox) Init() error {
	if err := os.MkdirAll(u.controlPath(), 0o700); err != nil {
		return fmt.Errorf("sdbox/init: control: %w", err)
	}
	if err := u.ensureFolder(u.folderPath("INBOX")); err != nil {
		return fmt.Errorf("sdbox/init: INBOX: %w", err)
	}
	if err := u.ensureUIDValidity(); err != nil {
		return err
	}
	return nil
}

// uidValidityBeforeLink is a test's seam between the temp write and the link.
var uidValidityBeforeLink = func(string) {}

// ensureUIDValidity creates control/yarilo-uidvalidity with the current unix
// timestamp on first run. A legacy uidvalidity file (legacyUIDValidity) is
// renamed in place rather than reseeded -- the stamp must never decrease
// across migration.
func (u *userMailbox) ensureUIDValidity() error {
	path := u.uidValidityPath()
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("sdbox/uidvalidity: stat: %w", err)
	}
	legacy := filepath.Join(u.controlPath(), legacyUIDValidity)
	if _, err := os.Stat(legacy); err == nil {
		// The lock must still be ours before the write shows (#2835).
		if err := locks.Check(); err != nil {
			return err
		}
		if rerr := os.Rename(legacy, path); rerr != nil {
			// A second first Init renamed it a moment before.
			if _, serr := os.Stat(path); errors.Is(rerr, os.ErrNotExist) && serr == nil {
				return nil
			}
			return fmt.Errorf("sdbox/uidvalidity: legacy rename: %w", rerr)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("sdbox/uidvalidity: legacy stat: %w", err)
	}
	// Each writer its own temp file, and a link that never replaces: two first
	// Inits at once keep the first value, which one of them may have handed out.
	f, err := os.CreateTemp(u.controlPath(), uidvalidityFile+".tmp-*")
	if err != nil {
		return fmt.Errorf("sdbox/uidvalidity: write tmp: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) //nolint:errcheck
	body := fmt.Sprintf(uidvalidityFormat, uint32(time.Now().Unix()))
	_, werr := f.WriteString(body)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("sdbox/uidvalidity: write tmp: %w", werr)
	}
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		return err
	}
	uidValidityBeforeLink(tmp)
	if err := os.Link(tmp, path); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("sdbox/uidvalidity: link: %w", err)
	}
	return nil
}

// UIDValidity returns the per-user uidvalidity stamp, lazy-initialising the
// control file as needed. Used to seed a folder's index at create time.
func (u *userMailbox) UIDValidity() (uint32, error) {
	if err := u.ensureUIDValidity(); err != nil {
		return 0, err
	}
	body, err := os.ReadFile(u.uidValidityPath())
	if err != nil {
		return 0, fmt.Errorf("sdbox/uidvalidity: read: %w", err)
	}
	var v uint32
	if _, err := fmt.Sscanf(strings.TrimSpace(string(body)), "%x", &v); err != nil {
		return 0, fmt.Errorf("sdbox/uidvalidity: parse %q: %w", body, err)
	}
	return v, nil
}

func (u *userMailbox) createOnDisk(folder string) error {
	return u.withMailboxLock(folder, func() error {
		// The lock must still be ours before the write shows (#2835).
		if err := locks.Check(); err != nil {
			return err
		}
		if err := os.MkdirAll(u.folderPath(folder), 0o700); err != nil {
			return fmt.Errorf("sdbox/create: %w", err)
		}
		return nil
	})
}

// foldersRoot is the directory every folder lives under. folderDir("") resolves
// to it, which is what made an empty name remove all of the user's folders
// before names were validated above the drivers (#1069).
func (u *userMailbox) foldersRoot() string { return u.folderDir("") }

func (u *userMailbox) deleteOnDisk(folder string) error {
	return u.withMailboxLock(folder, func() error { return u.deleteOnDiskHeld(folder) })
}

// deleteOnDiskHeld is deleteOnDisk for a caller holding the folder.
func (u *userMailbox) deleteOnDiskHeld(folder string) error {
	dir := u.folderDir(folder)
	// Last check before the removal, on the resolved path rather than the
	// name. Whatever was validated above, this must land on a folder and
	// not on the directory that holds them all.
	if err := mailbox.GuardDestructivePath(u.foldersRoot(), dir); err != nil {
		return err
	}
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		return err
	}
	// A child folder's directory sits inside this one: it stays (#2929).
	if err := mailbox.RemoveDboxFolder(u.foldersRoot(), dir, func(n string) bool { return n == dboxMailsDir }); err != nil {
		return fmt.Errorf("sdbox/delete: %w", err)
	}
	return nil
}

// DeleteSection runs fn under the folder's hold, the one its writers take
// before the index, with remove deleting it on disk (#2838).
func (u *userMailbox) DeleteSection(folder string, fn func(remove func() error) error) error {
	return u.withMailboxLock(folder, func() error {
		return fn(func() error { return u.bumpFolders(u.deleteOnDiskHeld(folder)) })
	})
}

func (u *userMailbox) renameOnDisk(oldName, newName string) error {
	return u.withTwoMailboxLocks(oldName, newName, func() error {
		from, to := u.folderDir(oldName), u.folderDir(newName)
		if err := mailbox.GuardDestructivePaths(u.foldersRoot(), from, to); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return fmt.Errorf("sdbox/rename: mkdir: %w", err)
		}
		// The lock must still be ours before the write shows (#2835).
		if err := locks.Check(); err != nil {
			return err
		}
		if err := os.Rename(from, to); err != nil {
			return fmt.Errorf("sdbox/rename %s → %s: %w", oldName, newName, err)
		}
		return nil
	})
}

// withTwoMailboxLocks takes both per-folder X locks in lexicographic order.
// Matches the maildir / mdbox convention so renames cannot deadlock.
func (u *userMailbox) withTwoMailboxLocks(folderA, folderB string, fn func() error) error {
	if u.b.locker == nil {
		return fn()
	}
	a, b := folderA, folderB
	if a > b {
		a, b = b, a
	}
	ctx := locks.WithSite(context.Background(), "sdbox-folder")
	// Both renewed for as long as fn runs, released in reverse (#2835).
	var held []*locks.Held
	release := func() error {
		var lost error
		for k := len(held) - 1; k >= 0; k-- {
			if err := held[k].Release(); err != nil && lost == nil {
				lost = err
			}
		}
		held = nil
		return lost
	}
	defer release() //nolint:errcheck // an early return has written nothing
	folders := []string{a}
	if a != b {
		folders = append(folders, b)
	}
	for _, f := range folders {
		key := locks.MailboxKey(u.lockUser, f)
		mode, herr := locks.Reentrant(u.b.locker, key, "sdbox-folder", false)
		if herr != nil {
			return herr
		}
		if mode != locks.HoldNone {
			continue
		}
		h, err := locks.Take(ctx, u.b.locker, key, u.owner, locktimes.Get().MailTTL, locktimes.Get().MailWait)
		if err != nil {
			return fmt.Errorf("sdbox/lock %s: %w", f, err)
		}
		held = append(held, h)
	}
	ferr := fn()
	if lost := release(); lost != nil && ferr == nil {
		return fmt.Errorf("sdbox/lock: lost during the write: %w", lost)
	}
	return ferr
}

// ---- Save (atomic publish) ----------------------------------

// driverName labels this driver in the timings shared with the others: it
// sits between the two, one lock per write and one file per message, which is
// what makes it the useful middle point in the comparison.
const driverName = "sdbox"

// Save streams r into a fresh .temp.* file then atomically renames it under the
// mailbox lock. The two-phase write is crash-safe: a partial body never appears
// under its final name. Returns the final basename for the caller to record via
// UserIndex.AppendMessage. flags are ignored - sdbox delegates flag storage to
// the index. A zero guid is generated here; a non-zero one is stored verbatim so
// EMAILID survives COPY/MOVE. The effective GUID is returned.
func (u *userMailbox) Save(folder string, r io.Reader, uid uint32, size int64, flags, keywords []string, guid [16]byte) (string, uint32, [16]byte, error) {
	return u.SaveReceived(folder, r, uid, size, flags, keywords, guid, time.Time{})
}

// SaveReceived writes the INTERNALDATE into R, the field a rebuild reads; zero
// is the save time (#2175).
func (u *userMailbox) SaveReceived(folder string, r io.Reader, _ uint32, _ int64, _, _ []string, guid [16]byte, received time.Time) (string, uint32, [16]byte, error) {
	whole := time.Now()
	defer func() { mailboxmetrics.ObserveSave(driverName, time.Since(whole)) }()

	var noGUID [16]byte
	if u.b.writeSem != nil {
		// Waiting for a slot is somebody else's write, not this one's work.
		// Timed on every driver, or the comparison tilts: one of them would
		// subtract the queue from its own cost and the others would not.
		sem := time.Now()
		u.b.writeSem <- struct{}{}
		mailboxmetrics.ObserveSavePart(driverName, "sem", time.Since(sem))
		defer func() { <-u.b.writeSem }()
	}
	if err := u.ensureFolder(u.folderPath(folder)); err != nil {
		return "", 0, noGUID, fmt.Errorf("sdbox/save: mkdir: %w", mailboxmetrics.ClassifyWrite(driverName, folder, err))
	}

	sealedIn := mailcrypt.SealedOf(r) // before Guard wraps the reader
	r, err := mailcrypt.Guard(r)
	if err != nil {
		return "", 0, noGUID, fmt.Errorf("sdbox/save: %w", err)
	}
	body, err := readBodyCRLF(r)
	if err != nil {
		return "", 0, noGUID, fmt.Errorf("sdbox/save: read body: %w", err)
	}
	physSize := uint32(len(body))
	virtSize := physSize
	view, err := u.crypt(u.CryptFolderDir(folder))
	if err != nil {
		return "", 0, noGUID, fmt.Errorf("sdbox/save: folder key: %w", err)
	}
	var stored bytes.Buffer
	// A body sealed for this folder already (a re-wrapped header, §14.5) is
	// kept as it is when its plaintext is the CRLF form stored here; one with
	// bare LFs is sealed again from the normalized body.
	sealErr := error(nil)
	if sb := sealedIn; sb != nil && sb.LFNoCR == 0 && sb.Size == int64(len(body)) {
		sealErr = view.WriteSealed(&stored, sb)
	} else {
		sealErr = view.Seal(&stored, bytes.NewReader(body))
	}
	if err := sealErr; err != nil {
		return "", 0, noGUID, fmt.Errorf("sdbox/save: %w", err)
	}
	sealed := view.Writes()
	body = stored.Bytes()

	if guid == noGUID {
		guid = randomGUID()
	}
	now := uint32(time.Now().Unix())
	recv := now
	if !received.IsZero() {
		recv = uint32(received.Unix())
	}

	var buf bytes.Buffer
	buf.Write(encodeFileHeaderLine(now))
	buf.Write(encodeMessageHeader(messageHeader{Size: uint64(len(body))}))
	buf.Write(body)
	// R, V, G: the order the reference writes, so a store of ours differs from
	// one of theirs in no byte a reader has to skip past. Z only when sealed:
	// the header then counts ciphertext and Z keeps the plaintext's size.
	meta := []metadataEntry{
		{Key: metaKeyReceived, Value: fmt.Sprintf("%x", recv)},
		{Key: metaKeyVirtualSize, Value: fmt.Sprintf("%x", virtSize)},
		{Key: metaKeyGUID, Value: guidHex(guid)},
	}
	if sealed {
		meta = append(meta, metadataEntry{Key: metaKeyPhysicalSize, Value: fmt.Sprintf("%x", physSize)})
	}
	buf.Write(encodeMetadataBlock(meta))

	// The file keeps its temp name until a uid exists: the name is u.<uid>, and
	// only the caller's allocating cycle knows the number (#1704).
	tempName := u.makeTempName()
	err = func() error {
		dir := u.folderPath(folder)
		tempPath := filepath.Join(dir, tempName)

		f, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("sdbox/save: create %s: %w", tempPath, mailboxmetrics.ClassifyWrite(driverName, folder, err))
		}
		tWrite := time.Now()
		wn, err := f.Write(buf.Bytes())
		mailboxmetrics.ObserveIO(driverName, mailboxmetrics.OpMessageWrite, time.Since(tWrite), int64(wn))
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tempPath)
			return fmt.Errorf("sdbox/save: write: %w", mailboxmetrics.ClassifyWrite(driverName, folder, err))
		}
		// Before the answer, not after: a node that loses power in between
		// answered for bytes it does not have (#1847).
		if u.b.fsync.SyncsBody() {
			if serr := fsyncFile(f); serr != nil {
				_ = f.Close()
				_ = os.Remove(tempPath)
				return fmt.Errorf("sdbox/save: sync body: %w", mailboxmetrics.ClassifyWrite(driverName, folder, serr))
			}
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(tempPath)
			return fmt.Errorf("sdbox/save: close: %w", mailboxmetrics.ClassifyWrite(driverName, folder, err))
		}
		return nil
	}()
	if err != nil {
		return "", 0, noGUID, err
	}
	return tempName, virtSize, guid, nil
}

// StampReceived sets the named file's mtime too, for readers that take the date
// from the file; this driver's own rebuild reads R.
func (u *userMailbox) StampReceived(folder, name string, when time.Time) error {
	return os.Chtimes(filepath.Join(u.folderPath(folder), name), when, when)
}

// AssignUID gives a saved message the only name the reference knows for it,
// u.<uid>. One rename, inside the caller's cycle (#1704).
func (u *userMailbox) AssignUID(folder, tempName string, uid uint32) (string, error) {
	if uid == 0 {
		return "", fmt.Errorf("sdbox/assign: uid 0 names no message")
	}
	final := fmt.Sprintf("%s%d", sdboxMailPrefix, uid)
	dir := u.folderPath(folder)
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		return "", err
	}
	if err := os.Rename(filepath.Join(dir, tempName), filepath.Join(dir, final)); err != nil {
		return "", fmt.Errorf("sdbox/assign: rename %s -> %s: %w", tempName, final, err)
	}
	return final, nil
}

// DiscardSaved unlinks a temp Save left, or the u.<uid> a failed cycle renamed
// it to; that one only when its GUID is m's, as the uid may be handed out again.
func (u *userMailbox) DiscardSaved(folder, saved string, m *mailbox.MessageMeta) error {
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(u.folderPath(folder), saved))
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if named, ok := u.namedByCycle(folder, m); ok {
		return os.Remove(named)
	}
	return nil
}

// RestoreMoved renames the body back under orig, from its moved name or the
// u.<uid> the destination's cycle gave it.
func (u *userMailbox) RestoreMoved(srcFolder, orig, dstFolder, moved string, m *mailbox.MessageMeta) error {
	return u.withTwoMailboxLocks(srcFolder, dstFolder, func() error {
		from := filepath.Join(u.folderPath(dstFolder), moved)
		if _, err := os.Lstat(from); errors.Is(err, os.ErrNotExist) {
			if named, ok := u.namedByCycle(dstFolder, m); ok {
				from = named
			}
		}
		// The lock must still be ours before the write shows (#2835).
		if err := locks.Check(); err != nil {
			return err
		}
		if err := os.Rename(from, filepath.Join(u.folderPath(srcFolder), orig)); err != nil {
			return fmt.Errorf("sdbox/restore: %w", err)
		}
		return nil
	})
}

// namedByCycle is u.<m.UID> when it holds m's GUID: the uid may be handed out
// again before a rollback runs.
func (u *userMailbox) namedByCycle(folder string, m *mailbox.MessageMeta) (string, bool) {
	if m == nil || m.UID == 0 {
		return "", false
	}
	named := filepath.Join(u.folderPath(folder), sdboxMailPrefix+strconv.FormatUint(uint64(m.UID), 10))
	guid, _, _, err := readMetadata(named)
	return named, err == nil && guid == m.GUID
}

var (
	_ mailbox.SaveDiscarder = (*userMailbox)(nil)
	_ mailbox.MoveRestorer  = (*userMailbox)(nil)
)

// Move relocates a message between folders by renaming the file; the GUID lives
// in the metadata block so it survives untouched (RFC 8474: MOVE keeps EMAILID).
// A zero guid is resolved from the source file's metadata.
func (u *userMailbox) Move(srcFolder, dstFolder, filename string, guid [16]byte) (string, [16]byte, error) {
	var noGUID [16]byte
	if err := u.ensureFolder(u.folderPath(dstFolder)); err != nil {
		return "", noGUID, fmt.Errorf("sdbox/move: mkdir dst: %w", err)
	}
	newName := filename
	err := u.withTwoMailboxLocks(srcFolder, dstFolder, func() error {
		srcPath := filepath.Join(u.folderPath(srcFolder), filename)
		if guid == noGUID {
			if g, _, _, merr := readMetadata(srcPath); merr == nil {
				guid = g
			}
		}
		dstPath := filepath.Join(u.folderPath(dstFolder), newName)
		if _, err := os.Lstat(dstPath); err == nil {
			// Taken: park it under a temp name until the destination's uid
			// exists, since only that gives the file its name (#1704).
			newName = u.makeTempName()
			dstPath = filepath.Join(u.folderPath(dstFolder), newName)
		}
		// The lock must still be ours before the write shows (#2835).
		if err := locks.Check(); err != nil {
			return err
		}
		if err := os.Rename(srcPath, dstPath); err != nil {
			return fmt.Errorf("sdbox/move: rename %s → %s: %w", srcPath, dstPath, err)
		}
		return nil
	})
	if err != nil {
		return "", noGUID, err
	}
	return newName, guid, nil
}

// ---- Fetch / Remove / Copy ----------------------------------

// Fetch returns the message body between message_header end and
// metadata_magic_post; the file header and metadata are skipped. Caller MUST
// Close.
func (u *userMailbox) Fetch(folder, filename string, _ bool) (io.ReadCloser, error) {
	return u.fetchPath(filepath.Join(u.folderPath(folder), filename))
}

func (u *userMailbox) fetchPath(path string) (io.ReadCloser, error) {
	// path is <folder dir>/dbox-Mails/<file>: the view of that folder.
	view, err := u.crypt(filepath.Dir(filepath.Dir(path)))
	if err != nil {
		return nil, fmt.Errorf("sdbox/fetch %s: folder key: %w", path, err)
	}
	f, sec, err := openBody(path)
	if err != nil {
		return nil, err
	}
	// Our own sealed body is CRLF already and is read in place, by chunk.
	if bodyKind(sec) == mailcrypt.Age {
		o, err := view.Open(sec, f)
		if err != nil {
			return nil, fmt.Errorf("sdbox/fetch %s: %w", path, err)
		}
		return o, nil
	}
	bodyBytes := make([]byte, sec.Size())
	if _, err := io.ReadFull(sec, bodyBytes); err != nil {
		_ = f.Close()
		return nil, corruptRead("read body", path, err)
	}
	_ = f.Close()
	o, err := view.Open(bytes.NewReader(bodyBytes), nil)
	if err != nil {
		return nil, fmt.Errorf("sdbox/fetch %s: %w", path, err)
	}
	// Through crlf.New: a record this server wrote is already CRLF and comes
	// out unchanged, while one written by another implementation can be stored
	// with bare LF and must not reach the wire that way (#1527).
	return crlfCloser{Reader: crlf.New(o), Closer: o}, nil
}

// crlfCloser closes what the CRLF filter reads from: a reference body opened
// through the cache holds a file.
type crlfCloser struct {
	io.Reader
	io.Closer
}

// openBody opens a message file and returns the section holding its body.
func openBody(path string) (*os.File, *io.SectionReader, error) {
	f, err := os.Open(path)
	if err != nil {
		// A vanished file is corruption (the index still references it); any
		// other open error (EIO, EACCES) is transient and must not rebuild.
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("sdbox/fetch: open %s: %w: %w", path, err, mailbox.ErrCorruptStorage)
		}
		return nil, nil, fmt.Errorf("sdbox/fetch: open %s: %w", path, err)
	}
	br := bufio.NewReader(f)
	fileHdr, err := br.ReadBytes('\n')
	if err != nil {
		_ = f.Close()
		return nil, nil, corruptRead("read file header", path, err)
	}
	// The header's size comes from M, not from what this binary writes.
	hdrSize, err := parseFileHeaderSize(fileHdr)
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("sdbox/fetch %s: %w: %w", path, err, mailbox.ErrCorruptStorage)
	}
	hdrBuf := make([]byte, hdrSize)
	if _, err := io.ReadFull(br, hdrBuf); err != nil {
		_ = f.Close()
		return nil, nil, corruptRead("read message header", path, err)
	}
	mh, err := decodeMessageHeader(hdrBuf)
	if err != nil {
		// Malformed header (bad magic/version) is structural corruption.
		_ = f.Close()
		return nil, nil, fmt.Errorf("sdbox/fetch %s: %w: %w", path, err, mailbox.ErrCorruptStorage)
	}
	return f, io.NewSectionReader(f, int64(len(fileHdr)+hdrSize), int64(mh.Size)), nil
}

func bodyKind(sec *io.SectionReader) mailcrypt.Kind {
	head := make([]byte, mailcrypt.PrefixLen)
	n, _ := sec.ReadAt(head, 0)
	return mailcrypt.Classify(head[:n])
}

// plainBodySize is a record's plaintext length for a listing: Z when the
// record carries it, the age header's answer, the reference body counted, or
// for a plaintext record the file's length as before.
func (u *userMailbox) plainBodySize(path string, fileSize int64) uint32 {
	if z, ok := readPhysicalSize(path); ok {
		return z
	}
	f, sec, err := openBody(path)
	if err != nil {
		return uint32(fileSize)
	}
	kind := bodyKind(sec)
	if kind == mailcrypt.Plain {
		_ = f.Close()
		return uint32(fileSize)
	}
	// Sealed: its plaintext size or 0, unknown, never the ciphertext's.
	if kind == mailcrypt.Age {
		n, err := agestream.PlainSize(sec, sec.Size())
		_ = f.Close()
		if err != nil {
			return u.sizeUnknown(path, err)
		}
		return uint32(n)
	}
	_ = f.Close()
	rc, err := u.fetchPath(path)
	if err != nil {
		return u.sizeUnknown(path, err)
	}
	defer rc.Close() //nolint:errcheck
	n, err := io.Copy(io.Discard, rc)
	if err != nil {
		return u.sizeUnknown(path, err)
	}
	return uint32(n)
}

// sizeUnknown counts and logs a sealed record whose size cannot be told, and
// lists it as 0: unknown, never the ciphertext's length.
func (u *userMailbox) sizeUnknown(path string, err error) uint32 {
	u.b.crypt.FailedSize(err)
	slog.Error("sdbox: plaintext size unknown, listed as 0", "path", path, "err", err)
	return 0
}

// readPhysicalSize is the Z field of a record's metadata, when present.
func readPhysicalSize(path string) (uint32, bool) {
	f, sec, err := openBody(path)
	if err != nil {
		return 0, false
	}
	defer f.Close() //nolint:errcheck
	entries, err := decodeMetadataBlock(io.NewSectionReader(f, sec.Size()+bodyOffset(sec), 1<<16))
	if err != nil {
		return 0, false
	}
	for _, e := range entries {
		if e.Key == metaKeyPhysicalSize {
			if v, derr := strconv.ParseUint(strings.TrimSpace(e.Value), 16, 32); derr == nil {
				return uint32(v), true
			}
		}
	}
	return 0, false
}

func bodyOffset(sec *io.SectionReader) int64 {
	_, off, _ := sec.Outer()
	return off
}

// corruptRead classifies a read error: a truncated file (EOF / unexpected EOF)
// is corruption; anything else is a transient I/O error that must not trigger a
// rebuild.
func corruptRead(op, path string, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("sdbox/fetch: %s %s: %w: %w", op, path, err, mailbox.ErrCorruptStorage)
	}
	return fmt.Errorf("sdbox/fetch: %s %s: %w", op, path, err)
}

// Remove unlinks the message file. Idempotent: a missing file is not an error.
func (u *userMailbox) Remove(folder, filename string) error {
	return u.withMailboxLock(folder, func() error { return u.removeLocked(folder, filename) })
}

// HoldFolder runs fn under this folder's hold (mailbox.FolderHolder).
func (u *userMailbox) HoldFolder(folder, site string, fn func() error) error {
	return u.withMailboxLockSite(folder, site, fn)
}

// RemoveHeld unlinks inside a hold the caller already has: Remove takes the
// same one, and it is not reentrant.
func (u *userMailbox) RemoveHeld(folder, filename string) error {
	return u.removeLocked(folder, filename)
}

func (u *userMailbox) removeLocked(folder, filename string) error {
	path := filepath.Join(u.folderPath(folder), filename)
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("sdbox/remove: %w", err)
	}
	return nil
}

// Copy hardlinks srcFilename into dstFolder under the destination's u.<dstUID>
// name - O(1) IMAP COPY: the inode is shared, only the directory entry changes.
// dstUID must have been allocated via UserIndex.AllocateUID on dstFolder.
//
// Optional API used by IMAP COPY when the backend type-asserts for Copyable;
// otherwise COPY falls back to read+Save.
func (u *userMailbox) Copy(srcFolder, srcFilename, dstFolder string, dstUID uint32) (string, error) {
	if dstUID == 0 {
		return "", fmt.Errorf("sdbox/copy: dstUID 0 invalid")
	}
	if err := u.ensureFolder(u.folderPath(dstFolder)); err != nil {
		return "", fmt.Errorf("sdbox/copy: mkdir dst: %w", err)
	}
	finalName := fmt.Sprintf("%s%d", sdboxMailPrefix, dstUID)
	srcPath := filepath.Join(u.folderPath(srcFolder), srcFilename)
	dstPath := filepath.Join(u.folderPath(dstFolder), finalName)
	err := u.withTwoMailboxLocks(srcFolder, dstFolder, func() error {
		// The lock must still be ours before the write shows (#2835).
		if err := locks.Check(); err != nil {
			return err
		}
		if err := os.Link(srcPath, dstPath); err != nil {
			return fmt.Errorf("sdbox/copy: link %s → %s: %w", srcPath, dstPath, err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return finalName, nil
}

// ---- List / FolderExists / ListFolders ---------------------

func (u *userMailbox) List(folder string) ([]*mailbox.MessageMeta, error) {
	entries, err := os.ReadDir(u.folderPath(folder))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sdbox/list: %w", err)
	}
	out := make([]*mailbox.MessageMeta, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), sdboxMailPrefix) {
			continue
		}
		// Decimal suffix → UID in the name (old scheme). Hex GUID suffix →
		// UID=0; the file index is authoritative.
		uid64, _ := strconv.ParseUint(strings.TrimPrefix(e.Name(), sdboxMailPrefix), 10, 32)
		info, err := e.Info()
		if err != nil {
			continue
		}
		meta := &mailbox.MessageMeta{
			UID:          uint32(uid64),
			Size:         u.plainBodySize(filepath.Join(u.folderPath(folder), e.Name()), info.Size()),
			InternalDate: info.ModTime(),
		}
		// GUID and R come from the metadata block; mtime is only the fallback.
		if guid, _, when, err := readMetadata(filepath.Join(u.folderPath(folder), e.Name())); err == nil {
			meta.GUID = guid
			if !when.IsZero() {
				meta.InternalDate = when
			}
		}
		out = append(out, meta)
	}
	return out, nil
}

func (u *userMailbox) FolderExists(folder string) (bool, error) {
	_, err := os.Stat(u.folderPath(folder))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// ListFolders recursively walks mailboxes/ and surfaces every folder, nested
// included. A directory is selectable when it owns a dbox-Mails subdirectory;
// one holding only child folders is a \NoSelect container. The dbox-Mails leaf
// is a message store, so the walk neither descends into nor emits it.
func (u *userMailbox) walkFolders() ([]mailbox.FolderEntry, error) {
	root := u.mailboxesRoot()
	decode := func(name string) (string, bool) {
		logical := name
		if !u.listUTF8 {
			decoded, err := mboxenc.FromModUTF7(name)
			if err != nil {
				return "", false
			}
			logical = decoded
		}
		// Outermost on the way back: the escape sits at the logical-name
		// boundary, above modUTF7, so it is applied last here and first on the
		// way in (#1078). No NFC here: the disk name is already in the form the
		// boundary chose, and re-normalising it is the second owner this change
		// removed (#1113).
		logical = mailbox.UnescapeStorageName(logical, u.escapeChar)
		return logical, true
	}
	isMarker := func(name string) bool { return name == dboxMailsDir }
	selectable := func(diskRel string) bool {
		_, err := os.Stat(filepath.Join(root, diskRel, dboxMailsDir))
		return err == nil
	}
	entries, err := mailbox.WalkDboxTree(root, u.separator, decode, isMarker, selectable)
	if err != nil {
		return nil, fmt.Errorf("sdbox/listfolders: %w", err)
	}
	return entries, nil
}

// ---- Scan (rebuild contract) --------------------------------

// Scan returns one ScanRecord per u.<UID> file. The UID is parsed from the
// filename; GUID and InternalDate come from the on-disk metadata block. Used by
// the admin rebuild flow when the fileindex was lost - state recovers from
// filenames alone because the UID is in the name.
func (u *userMailbox) Scan(folder string) ([]mailbox.ScanRecord, error) {
	dir := u.folderPath(folder)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sdbox/scan: %w", err)
	}
	out := make([]mailbox.ScanRecord, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), sdboxMailPrefix) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		rec := mailbox.ScanRecord{
			Filename:     e.Name(),
			Size:         u.plainBodySize(filepath.Join(dir, e.Name()), info.Size()),
			InternalDate: info.ModTime(),
		}
		// Best-effort metadata pull. Errors are non-fatal: the filename is
		// still surfaced so the index preserves the UID even for a corrupt body.
		if guid, vsize, when, err := readMetadata(filepath.Join(dir, e.Name())); err == nil {
			rec.GUID = guid
			if vsize > 0 {
				rec.VSize = vsize
			}
			if !when.IsZero() {
				rec.InternalDate = when
			}
		}
		out = append(out, rec)
	}
	return out, nil
}

// Close is a no-op: sdbox holds no long-lived resources (Fetch's fds are closed
// by the caller).
func (u *userMailbox) Close() error { return nil }

// ---- helpers -------------------------------------------------

func (u *userMailbox) sdboxRoot() string   { return u.home }
func (u *userMailbox) controlPath() string { return filepath.Join(u.sdboxRoot(), controlDir) }
func (u *userMailbox) uidValidityPath() string {
	return filepath.Join(u.controlPath(), uidvalidityFile)
}
func (u *userMailbox) mailboxesRoot() string {
	return filepath.Join(u.sdboxRoot(), mailboxesDir)
}
func (u *userMailbox) folderDiskName(folder string) string {
	// Escape first, encode second; the reverse path mirrors it (#1078). NFC is
	// applied once at the name-entry boundary (mailbox.NormalizeName), not
	// here, so folder arrives in its final form and there is no ordering of NFC
	// against escaping left to get wrong (#1113).
	folder = mailbox.EscapeLogicalName(folder, u.separator, "/", u.escapeChar)
	if !u.listUTF8 {
		folder = mboxenc.ToModUTF7(folder)
	}
	return folder
}

func (u *userMailbox) folderPath(folder string) string {
	return filepath.Join(u.sdboxRoot(), mailbox.FolderSubpath("sdbox", folder, u.folderDiskName(folder), u.separator))
}

// folderDir is the mailbox directory (mailboxes/<name>) - folderPath without
// the trailing dbox-Mails leaf. Delete/Rename operate on this so the whole
// folder tree moves, not just its payload.
func (u *userMailbox) folderDir(folder string) string {
	return filepath.Dir(u.folderPath(folder))
}

// makeTempName returns the pre-publish name
// ".temp.<sec>.P<pid>Q<seq>M<usec>.<host>".
func (u *userMailbox) makeTempName() string {
	now := time.Now()
	return fmt.Sprintf("%s%d.P%dQ%dM%d.%s",
		temporaryPrefix, now.Unix(), u.b.pid, u.b.tmpSeq.Add(1), now.Nanosecond()/1000, u.b.hostname)
}

// readBodyCRLF reads r fully and CRLF-terminates every line. Input already in
// CRLF is preserved as-is.
func readBodyCRLF(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	// Fast path: already CRLF.
	if !needsCRLFNormalisation(raw) {
		return raw, nil
	}
	out := make([]byte, 0, len(raw)+len(raw)/16)
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '\n' && (i == 0 || raw[i-1] != '\r') {
			out = append(out, '\r', '\n')
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func needsCRLFNormalisation(b []byte) bool {
	for i, c := range b {
		if c == '\n' && (i == 0 || b[i-1] != '\r') {
			return true
		}
	}
	return false
}

// readMetadata walks past the file-header line + message header + body and
// returns the GUID, virtual size and received timestamp from the trailer.
// Errors propagate verbatim; callers fall back to filesystem-derived state.
func readMetadata(path string) ([16]byte, uint32, time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return [16]byte{}, 0, time.Time{}, err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	fileHdr, err := br.ReadBytes('\n')
	if err != nil {
		return [16]byte{}, 0, time.Time{}, err
	}
	hdrSize, err := parseFileHeaderSize(fileHdr)
	if err != nil {
		return [16]byte{}, 0, time.Time{}, err
	}
	hdrBuf := make([]byte, hdrSize)
	if _, err := io.ReadFull(br, hdrBuf); err != nil {
		return [16]byte{}, 0, time.Time{}, err
	}
	mh, err := decodeMessageHeader(hdrBuf)
	if err != nil {
		return [16]byte{}, 0, time.Time{}, err
	}
	if _, err := br.Discard(int(mh.Size)); err != nil {
		return [16]byte{}, 0, time.Time{}, err
	}
	entries, err := decodeMetadataBlock(br)
	if err != nil {
		return [16]byte{}, 0, time.Time{}, err
	}
	var guid [16]byte
	var vsize uint32
	var when time.Time
	for _, e := range entries {
		switch e.Key {
		case metaKeyGUID:
			if raw, derr := hexDecode(e.Value); derr == nil && len(raw) == 16 {
				copy(guid[:], raw)
			}
		case metaKeyVirtualSize:
			if v, derr := strconv.ParseUint(strings.TrimSpace(e.Value), 16, 32); derr == nil {
				vsize = uint32(v)
			}
		case metaKeyReceived:
			if v, derr := strconv.ParseInt(strings.TrimSpace(e.Value), 16, 64); derr == nil {
				when = time.Unix(v, 0).UTC()
			}
		}
	}
	return guid, vsize, when, nil
}

// hexDecode returns ErrUnexpectedEOF for an empty string, so metadata parse
// paths can treat an empty value as "field absent".
func hexDecode(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, io.ErrUnexpectedEOF
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(s)/2; i++ {
		var v byte
		_, err := fmt.Sscanf(s[i*2:i*2+2], "%02x", &v)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func randomGUID() [16]byte {
	var g [16]byte
	_, _ = rand.Read(g[:])
	return g
}

// Username implements mailbox.SelfNaming: a diagnostic line names the account.
func (u *userMailbox) Username() string { return u.username }

// LockUser is the name this store's lock keys are built from.
func (u *userMailbox) LockUser() string { return u.lockUser }

// DriverName is the label this driver's messages are counted under.
func (u *userMailbox) DriverName() string { return driverName }

// syncFile is the durability call. A test seam: a row counts it, because
// nothing else in the package observes whether it happened (#1847).
var syncFile = (*os.File).Sync

// FsyncMode is what a delivery makes durable here, so the wiring of the
// configured mode has a reader (#1969).
func (b *Backend) FsyncMode() mailbox.FsyncMode { return b.fsync }

// ListFolders walks the store's folders.
func (u *userMailbox) ListFolders() ([]mailbox.FolderEntry, error) { return u.walkFolders() }

// KeptFolders is ListFolders for the delivery's quota check, kept while the
// account's stamp holds where the process keeps lists (#2773).
func (u *userMailbox) KeptFolders() ([]mailbox.FolderEntry, error) {
	return folderstamp.List(u.home, u.walkFolders)
}

// Create, Delete and Rename change the folder list: each marks it changed for
// every kept copy once it has succeeded, whoever called it (#2773).
func (u *userMailbox) Create(folder string) error { return u.bumpFolders(u.createOnDisk(folder)) }

func (u *userMailbox) Delete(folder string) error { return u.bumpFolders(u.deleteOnDisk(folder)) }

func (u *userMailbox) Rename(oldName, newName string) error {
	return u.bumpFolders(u.renameOnDisk(oldName, newName))
}

func (u *userMailbox) bumpFolders(err error) error {
	if err == nil {
		if berr := folderstamp.Bump(u.home); berr != nil {
			slog.Warn("sdbox: folder list stamp not written; kept lists may miss the change", "dir", u.home, "err", berr)
		}
	}
	return err
}

// ensureFolder makes a folder's directory where a write finds it missing. A
// folder made so changes the list as a Create does, so it is stamped too; one
// already there costs the stat MkdirAll would make anyway.
func (u *userMailbox) ensureFolder(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	_ = u.bumpFolders(nil)
	return nil
}

// StoreRoot is where the account's store keeps its own files: the folder list
// stamp (#2773) and the count summary (#2812).
func (u *userMailbox) StoreRoot() string { return u.home }

// CryptFolderDir is where a folder's keys live under keys: folder: the
// folder's directory, mailboxes/<name>, beside its dbox-Mails (MAILCRYPT §14.2).
func (u *userMailbox) CryptFolderDir(folder string) string { return u.folderDir(folder) }

// CryptRef names where folder's keys live, for a key command of the backend
// API (MAILCRYPT §14.8).
func (u *userMailbox) CryptRef(folder string) mailcrypt.FolderRef { return u.cryptRef(folder) }

// cryptRef names where folder's keys live, for the crypt layer.
func (u *userMailbox) cryptRef(folder string) mailcrypt.FolderRef {
	ref := mailcrypt.FolderRef{User: u.username, Root: u.StoreRoot(), Dir: u.CryptFolderDir(folder)}
	if k := u.userKey.Load(); k != nil {
		ref.Key = *k
		ref.FileKeys = u.fileKeys.Load()
	}
	if mailbox.IsSharedByAll(u.lockUser) {
		// A public namespace's keys belong to the store, not to whoever
		// opened it (MAILCRYPT §14.7).
		ref.User, ref.Public = u.lockUser, true
	}
	ref.Folder, ref.ACL = folder, u.aclPlace
	u.shares.Apply(&ref)
	return ref
}

// SetCryptAccessor marks this handle as another user's store, opened by a:
// its folders' keys then open only through a's copies (MAILCRYPT §14.7).
func (u *userMailbox) SetCryptAccessor(a *mailcrypt.Accessor) { u.shares.SetAccessor(a) }

// SetCryptOwnKey gives this handle on the session user's own store the key
// the session holds elsewhere, under user_key: password.
func (u *userMailbox) SetCryptOwnKey(f func() agekey.Identity) { u.shares.SetOwnKey(f) }

// CryptUserKey is the user key this handle holds, under user_key:
// password; nil otherwise.
func (u *userMailbox) CryptUserKey() agekey.Identity {
	if k := u.userKey.Load(); k != nil {
		return *k
	}
	return nil
}

// SharesDecideAccess reports whether key copies decide who reads another
// user's folder: folder keys under user_key: password (MAILCRYPT §14.7).
func (u *userMailbox) SharesDecideAccess() bool { return u.b.crypt.Sharing() }

// SyncKeyShares makes folder's key copies match grantees; the caller holds
// the owner's thread lock (MAILCRYPT §14.7).
func (u *userMailbox) SyncKeyShares(folder string, grantees []mailcrypt.Grantee, require map[string]bool) error {
	return u.b.crypt.SyncShares(u.cryptRef(folder), grantees, require)
}

// NeedsFolderKey reports, without a lock, that folder has no key yet under
// keys: folder (MAILCRYPT §14.3).
func (u *userMailbox) NeedsFolderKey(folder string) bool {
	return u.b.crypt.NeedsFolderKey(u.cryptRef(folder))
}

// EnsureFolderKey makes folder's key; the caller holds the owner's thread lock.
func (u *userMailbox) EnsureFolderKey(folder string) error {
	return u.b.crypt.EnsureFolderKey(u.cryptRef(folder))
}

// EnsureUserKey makes the user's key; the caller holds the owner's thread lock.
func (u *userMailbox) EnsureUserKey() error {
	return u.b.crypt.EnsureUserKey(u.cryptRef("INBOX"))
}

// PasswordMode reports whether user keys open only with the login password:
// no index is built then, and a search reads the mail (MAILCRYPT §14.4).
func (u *userMailbox) PasswordMode() bool { return u.b.crypt.PasswordMode() }

// GenerateUserKey makes a new user key, re-wrapping rw's key files to it
// (nil: none; the caller then holds the owner's thread lock).
func (u *userMailbox) GenerateUserKey(password []byte, rw *mailbox.KeyRewrap) (int, int, error) {
	return u.b.crypt.GenerateUserKey(u.cryptRef("INBOX"), password, rw)
}

// RewrapFolders re-wraps rw's key files to the active user key.
func (u *userMailbox) RewrapFolders(password []byte, rw *mailbox.KeyRewrap) (int, int, error) {
	return u.b.crypt.RewrapFolders(u.cryptRef("INBOX"), password, rw)
}

// ChangeUserPassword re-wraps the user's key from the old login password to
// the new one (user_key: password); the caller holds the owner's thread lock.
func (u *userMailbox) ChangeUserPassword(old, new []byte) error {
	return u.b.crypt.ChangeUserPassword(u.cryptRef("INBOX"), old, new)
}

// UnlockUser opens the user's key with the login password and keeps it on
// this handle, which is one session's or one request's, until release
// (user_key: password; MAILCRYPT §14.4). With create a user with no key gets
// one, and the caller holds the owner's thread lock.
func (u *userMailbox) UnlockUser(password []byte, create bool) (release func(), err error) {
	id, err := u.b.crypt.UnlockUser(u.cryptRef("INBOX"), password, create)
	if err != nil || id == nil {
		return func() {}, err
	}
	u.fileKeys.Store(u.b.crypt.SessionFileKeys(u.cryptRef("INBOX"), password))
	u.userKey.Store(&id)
	return func() { u.userKey.Store(nil); u.fileKeys.Store(nil) }, nil
}

// crypt is the crypt layer's view of the folder whose keys are in dir.
func (u *userMailbox) crypt(dir string) (*mailcrypt.Layer, error) {
	// The session's key and reader, as every other ref of this handle: under
	// user_key: password a view without the key could not open the mail.
	ref := u.cryptRef("")
	ref.Dir = dir
	return u.b.crypt.For(ref)
}

// CryptKeyLocked reports whether no key of folder opens on this handle
// (mailcrypt.Layer.KeyLocked), for a reader that decides before it opens.
func (u *userMailbox) CryptKeyLocked(folder string) (bool, error) {
	v, err := u.crypt(u.CryptFolderDir(folder))
	if err != nil {
		return false, err
	}
	return v.KeyLocked(), nil
}

// aclPlaceOf is where ui's store keeps its ACL files.
func aclPlaceOf(ui *mailbox.UserInfo, driver string) mailcrypt.ACLPlace {
	if ui.Driver != "" {
		driver = ui.Driver
	}
	return mailcrypt.ACLPlace{Home: ui.Home, MailPath: ui.MailPath, Driver: driver, Separator: ui.Separator, EscapeChar: ui.StorageEscapeChar}
}

var _ mailbox.FileChangeTimer = (*userMailbox)(nil)

// FileChangeTime is the change time of the message's file.
func (u *userMailbox) FileChangeTime(folder, filename string) (time.Time, error) {
	return mailbox.FileChangeTime(filepath.Join(u.folderPath(folder), filename))
}

// HierarchySeparator is the separator of the folder names this store is given
// (mailbox.HierarchySeparated): RENAME finds a folder's children by it.
func (u *userMailbox) HierarchySeparator() string { return u.separator }
