// Package mdbox is the multi-message dbox storage driver over mdboxmap. A
// message's "filename" is its map_uid as decimal, and COPY bumps a refcount
// without reading a body. On-disk layout: INTERNALS.md §8 in docs-internal.
package mdbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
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

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/agestream"
	"github.com/yarilomail/yarilo/v2/internal/storage/folderstamp"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/crlf"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mboxenc"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox/mdboxmap"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxmetrics"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Directory layout constants.
const (
	mdboxRoot    = "mdbox"
	storageDir   = "storage"
	mailboxesDir = "mailboxes"
	dboxMailsDir = "dbox-Mails"
)

// dbox single-message wire constants, re-stated locally to avoid importing
// dboxv2's unexported helpers.
const (
	dboxVersion = 2
	// messageHeaderSize is what we WRITE, announced as M1e. Not a reader
	// constant: a reader takes the size from M (#1522).
	messageHeaderSize = 30

	// messageHeaderSizeLegacy is what builds before #1522 wrote: 32 bytes,
	// announced as M20. Read, never written.
	messageHeaderSizeLegacy = 32
	magicPreByte0           = 0x01
	magicPreByte1           = 0x02
	magicPost               = "\n\x01\x03\n"
)

// errCorruptRecord marks bytes that are structurally unreadable. Fetch maps it,
// and truncation, to ErrCorruptStorage -- a transient EIO must not.
var errCorruptRecord = errors.New("mdbox: corrupt record")

// WithCrypt sets the layer that encrypts bodies at rest.
func WithCrypt(l *mailcrypt.Layer) Option {
	return func(b *Backend) { b.crypt = l.ForDriver(driverName) }
}

// Backend is the mdbox MailboxBackend factory. Per-user state lives in
// UserMailbox; the Backend holds only the shared locks.Locker and config.
type Backend struct {
	locker   locks.Locker
	writeSem chan struct{} // nil = unlimited
	// fsync says what reaches the disk before a delivery is answered (#1847).
	fsync    mailbox.FsyncMode
	listUTF8 bool
	// crypt seals bodies on save and opens them on fetch (MAILCRYPT).
	crypt *mailcrypt.Layer

	// rotateSize is the per-m.<N> size cap before Save rolls to a fresh file_id
	// (mdbox_rotate_size). 0 selects defaultRotateSize (10 MiB default).
	rotateSize uint32

	// mapFormat is the on-disk map index format this deployment writes
	// (mdbox_map_format). Empty selects the package default.
	mapFormat mdboxmap.Format
	// rotateInterval rolls the append file once it is older than this, regardless
	// of size (mdbox_rotate_interval). 0 disables age-based rotation (the default).
	rotateInterval time.Duration
	// preallocate fallocate()s a new m.<N> to rotateSize up front (mdbox_preallocate_space).
	preallocate bool

	// logRotate* is the map log's rotation triple, forwarded to every map this
	// backend opens. logRotateSet distinguishes "not configured" from a
	// configured 0, which disables rotation.
	logRotateSet     bool
	logRotateMinSize int64
	logRotateMaxSize int64
	logRotateMinAge  time.Duration

	// now returns the current time; nil means time.Now. Injected by tests to
	// exercise age-based rotation deterministically without sleeping.
	now func() time.Time
}

// clock returns the backend's time source (time.Now unless a test injected one).
func (b *Backend) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// Option configures a Backend at construction time.
type Option func(*Backend)

// WithFsync sets what a delivery makes durable before it is acknowledged.
func WithFsync(m mailbox.FsyncMode) Option {
	return func(b *Backend) { b.fsync = m }
}

// WithLocker wires a yarilo-locks client into the backend. Lock order wherever
// both are held: MailboxKey(user, folder) then MdboxMapKey(user) (#1884).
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

// WithListUTF8 sets the on-disk folder name encoding. true (default): UTF-8;
// false: modified-UTF-7 (RFC 3501 §5.1.3) for legacy installations.
func WithListUTF8(v bool) Option { return func(b *Backend) { b.listUTF8 = v } }

// WithRotateSize sets the per-m.<N> size cap (mdbox_rotate_size) before Save rolls
// to a fresh file_id. 0 selects the default (10 MiB).
func WithRotateSize(n uint32) Option { return func(b *Backend) { b.rotateSize = n } }

// WithLogRotation sets the map log's rotation triple
// (storage.mail_index_log_rotate_*), the same policy and the same values the
// folder file index rotates by. Unset leaves the map package's defaults.
func WithLogRotation(minSize, maxSize int64, minAge time.Duration) Option {
	return func(b *Backend) {
		b.logRotateSet = true
		b.logRotateMinSize = minSize
		b.logRotateMaxSize = maxSize
		b.logRotateMinAge = minAge
	}
}

// WithMapFormat selects the map index format. An unknown value is reported at
// open rather than fallen back from: it names how every message is located.
func WithMapFormat(s string) Option {
	return func(b *Backend) {
		if s != "" {
			b.mapFormat = mdboxmap.Format(s)
		}
	}
}

// WithRotateInterval rolls the append file once it is older than d
// (mdbox_rotate_interval), independent of size. 0 disables age-based rotation.
func WithRotateInterval(d time.Duration) Option {
	return func(b *Backend) { b.rotateInterval = d }
}

// WithPreallocate enables fallocate() of a new m.<N> to the rotate size up front
// (mdbox_preallocate_space). Default false. A no-op on non-Linux builds.
func WithPreallocate(v bool) Option { return func(b *Backend) { b.preallocate = v } }

// New constructs a Backend.
func New(opts ...Option) *Backend {
	b := &Backend{
		fsync: mailbox.FsyncOptimized, listUTF8: true}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// rotateSizeOrDefault returns the configured rotate size, or 10 MiB when unset.
func (b *Backend) rotateSizeOrDefault() uint32 {
	if b.rotateSize == 0 {
		return 10 * 1024 * 1024
	}
	return b.rotateSize
}

// OpenUser returns a per-session handle bound to u.
func (b *Backend) OpenUser(u *mailbox.UserInfo) mailbox.UserMailbox {
	// When no mail_path arrives from userdb, default to <home>/mdbox. The
	// resolved mailPath is the mdbox root as-is; mdboxRoot() never re-appends a
	// subdir.
	mailPath := u.MailPath
	if mailPath == "" {
		mailPath = filepath.Join(u.Home, mdboxRoot)
	}
	return &userMailbox{
		b:           b,
		info:        u,
		home:        mailPath,
		indexRoot:   u.IndexDir,
		separator:   mailbox.SepOrDefault(u.Separator),
		escapeChar:  u.StorageEscapeChar,
		username:    u.Username,
		lockUser:    u.LockUser(),
		aclPlace:    aclPlaceOf(u, "mdbox"),
		owner:       locks.Owner(u.Username, u.LockID()),
		altBasePath: u.AltDir, // the resolver's mail_alt_path, already expanded
		listUTF8:    b.listUTF8,
	}
}

type userMailbox struct {
	// userKey is the user key this handle's session or request opened under
	// user_key: password (UnlockUser); nil otherwise. Never shared with
	// another handle (MAILCRYPT §14.4).
	userKey atomic.Pointer[age.Identity]
	// fileKeys are the file keys this session unwrapped through folder keys
	// under user_key: password; they go with userKey (docs-internal#398).
	fileKeys atomic.Pointer[mailcrypt.FileKeys]
	// shares: who reads this store, when it is another user's (MAILCRYPT §14.7).
	shares mailcrypt.SessionShares
	// aclPlace is where this store's ACL files live, for a first key's readers.
	aclPlace    mailcrypt.ACLPlace
	b           *Backend
	home        string
	indexRoot   string // INDEX= target; "" means co-locate map index with payload
	separator   string // IMAP hierarchy separator; converted to "/" on disk (fs nesting)
	escapeChar  string // storage-name escape char; "" disables escaping
	username    string
	lockUser    string // lock keys: the user, or a shared store's name
	owner       string
	altBasePath string // expanded alt root + "/mdbox"; "" = disabled
	listUTF8    bool

	// info is the user this handle was opened for.
	info *mailbox.UserInfo

	mu      sync.Mutex
	mapping *mdboxmap.Map // lazily opened on first use
}

// ---- path helpers ------------------------------------------

func (u *userMailbox) mdboxRoot() string   { return u.home }
func (u *userMailbox) storagePath() string { return filepath.Join(u.mdboxRoot(), storageDir) }

// mapStoragePath is where the map index (yarilo.map.index) lives: it follows
// INDEX= (index_root/storage) while the m.* payload stays in mail_path/storage.
// When INDEX= is unset it collapses onto storagePath().
func (u *userMailbox) mapStoragePath() string {
	if u.indexRoot != "" {
		return filepath.Join(u.indexRoot, storageDir)
	}
	return u.storagePath()
}
func (u *userMailbox) folderRoot() string {
	return filepath.Join(u.mdboxRoot(), mailboxesDir)
}
func (u *userMailbox) folderDiskName(folder string) string {
	// Escape first, encode second, mirrored on the way back (#1078). No NFC
	// here: it happens once at name entry (#1113).
	folder = mailbox.EscapeLogicalName(folder, u.separator, "/", u.escapeChar)
	if !u.listUTF8 {
		folder = mboxenc.ToModUTF7(folder)
	}
	return folder
}

func (u *userMailbox) folderPath(folder string) string {
	return filepath.Join(u.mdboxRoot(), mailbox.FolderSubpath("mdbox", folder, u.folderDiskName(folder), u.separator))
}

// folderDir is the mailbox directory itself (mailboxes/<name>), folderPath
// without the trailing dbox-Mails leaf. Delete/Rename operate on this so the
// whole folder tree moves, not just its dbox-Mails marker.
func (u *userMailbox) folderDir(folder string) string {
	return filepath.Dir(u.folderPath(folder))
}
func (u *userMailbox) mfilePath(fileID uint32) string {
	return filepath.Join(u.storagePath(), fmt.Sprintf("m.%d", fileID))
}

// AltEnabled reports whether alt storage is configured for this user.
func (u *userMailbox) AltEnabled() bool { return u.altBasePath != "" }

// altStoragePath returns the alt-storage directory for m.<N> files: mirrors
// storagePath() but rooted at altBasePath.
func (u *userMailbox) altStoragePath() string {
	return filepath.Join(u.altBasePath, storageDir)
}

// mfileAltPath returns the alt-storage path for m.<fileID>.
func (u *userMailbox) mfileAltPath(fileID uint32) string {
	return filepath.Join(u.altStoragePath(), fmt.Sprintf("m.%d", fileID))
}

// openMap ensures the per-user mdboxmap is open, cached on the userMailbox for
// the session lifetime.
func (u *userMailbox) openMap() (*mdboxmap.Map, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.mapping != nil {
		return u.mapping, nil
	}
	if err := os.MkdirAll(u.mapStoragePath(), 0o700); err != nil {
		return nil, fmt.Errorf("mdbox/openmap: mkdir: %w", err)
	}
	mapOpts := []mdboxmap.Option{
		mdboxmap.WithLocker(u.b.locker), mdboxmap.WithOwner(u.owner),
		mdboxmap.WithRotateSize(u.b.rotateSize), mdboxmap.WithFormat(u.b.mapFormat),
	}
	if u.b.logRotateSet {
		mapOpts = append(mapOpts, mdboxmap.WithLogRotation(
			u.b.logRotateMinSize, u.b.logRotateMaxSize, u.b.logRotateMinAge))
	}
	m, err := mdboxmap.Open(u.mapStoragePath(), u.lockUser, mapOpts...)
	if err != nil {
		return nil, err
	}
	u.mapping = m
	return m, nil
}

// withMailboxLock takes the folder-level X lock for per-folder ops
// (Create/Delete/Rename). Save/Fetch/Remove instead go through the map lock
// taken inside mdboxmap.
func (u *userMailbox) withMailboxLock(folder string, fn func() error) error {
	return u.withMailboxLockSite(folder, "mdbox-folder", fn)
}

// withMailboxLockSite is the same with the reason recorded: an acquisition
// from an expunge and one from a rebuild cost the same and mean opposites.
func (u *userMailbox) withMailboxLockSite(folder, site string, fn func() error) error {
	if u.b.locker == nil {
		return fn()
	}
	// One order for the pair, held by the code rather than by a comment: the
	// map is taken under a folder, never a folder under the map (#1884).
	if err := u.refuseFolderUnderMap(folder, site); err != nil {
		return err
	}
	key := locks.MailboxKey(u.lockUser, folder)
	if held, err := locks.Reentrant(u.b.locker, key, site, false); err != nil {
		return err
	} else if held != locks.HoldNone {
		return fn()
	}
	// Renewed for as long as fn runs (#2835).
	return locks.Hold(locks.WithSite(context.Background(), site), u.b.locker, key, u.owner,
		locktimes.Get().MailTTL, locktimes.Get().MailWait, "mdbox/lock "+folder, func(context.Context) error { return fn() })
}

// withTwoMailboxLocks takes both per-folder X locks in lexicographic order so
// a concurrent A→B / B→A pair cannot deadlock.
func (u *userMailbox) withTwoMailboxLocks(folderA, folderB string, fn func() error) error {
	if u.b.locker == nil {
		return fn()
	}
	a, b := folderA, folderB
	if a > b {
		a, b = b, a
	}
	ctx := locks.WithSite(context.Background(), "mdbox-folder")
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
		mode, herr := locks.Reentrant(u.b.locker, key, "mdbox-folder", false)
		if herr != nil {
			return herr
		}
		if mode != locks.HoldNone {
			continue
		}
		h, err := locks.Take(ctx, u.b.locker, key, u.owner, locktimes.Get().MailTTL, locktimes.Get().MailWait)
		if err != nil {
			return fmt.Errorf("mdbox/lock %s: %w", f, err)
		}
		held = append(held, h)
	}
	ferr := fn()
	if lost := release(); lost != nil && ferr == nil {
		return fmt.Errorf("mdbox/lock: lost during the write: %w", lost)
	}
	return ferr
}

// ---- UserMailbox interface ---------------------------------

func (u *userMailbox) Init() error {
	if err := os.MkdirAll(u.storagePath(), 0o700); err != nil {
		return fmt.Errorf("mdbox/init: storage: %w", err)
	}
	if err := u.ensureFolder(u.folderPath("INBOX")); err != nil {
		return fmt.Errorf("mdbox/init: INBOX: %w", err)
	}
	if _, err := u.openMap(); err != nil {
		return err
	}
	return nil
}

func (u *userMailbox) createOnDisk(folder string) error {
	return u.withMailboxLock(folder, func() error {
		// The lock must still be ours before the write shows (#2835).
		if err := locks.Check(); err != nil {
			return err
		}
		if err := os.MkdirAll(u.folderPath(folder), 0o700); err != nil {
			return fmt.Errorf("mdbox/create: %w", err)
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
		return fmt.Errorf("mdbox/delete: %w", err)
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
	a, b := oldName, newName
	if a > b {
		a, b = b, a
	}
	return u.withMailboxLock(a, func() error {
		return u.withMailboxLock(b, func() error {
			from, to := u.folderDir(oldName), u.folderDir(newName)
			if err := mailbox.GuardDestructivePaths(u.foldersRoot(), from, to); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
				return fmt.Errorf("mdbox/rename: mkdir: %w", err)
			}
			// The lock must still be ours before the write shows (#2835).
			if err := locks.Check(); err != nil {
				return err
			}
			if err := os.Rename(from, to); err != nil {
				return fmt.Errorf("mdbox/rename %s → %s: %w", oldName, newName, err)
			}
			return nil
		})
	})
}

func (u *userMailbox) FolderExists(folder string) (bool, error) {
	_, err := os.Stat(u.folderPath(folder))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (u *userMailbox) walkFolders() ([]mailbox.FolderEntry, error) {
	decode := func(name string) (string, bool) {
		logical := name
		if !u.listUTF8 {
			decoded, err := mboxenc.FromModUTF7(name)
			if err != nil {
				return "", false
			}
			logical = decoded
		}
		// Outermost on the way back: the escape sits above modUTF7 (#1078).
		// No NFC here -- re-normalising is the second owner #1113 removed.
		logical = mailbox.UnescapeStorageName(logical, u.escapeChar)
		return logical, true
	}
	// Selectable means it owns an (empty) dbox-Mails marker; a dir holding only
	// children is a \NoSelect container.
	root := u.folderRoot()
	isMarker := func(name string) bool { return name == dboxMailsDir }
	selectable := func(diskRel string) bool {
		_, err := os.Stat(filepath.Join(root, diskRel, dboxMailsDir))
		return err == nil
	}
	entries, err := mailbox.WalkDboxTree(root, u.separator, decode, isMarker, selectable)
	if err != nil {
		return nil, fmt.Errorf("mdbox/listfolders: %w", err)
	}
	return entries, nil
}

// driverName labels this driver in the metrics shared with the others: the
// question a save timing answers is comparative.
const driverName = "mdbox"

// Save appends the record to m.<N> under one map lock hold (#2234) and returns
// the map_uid as the filename; the folder lock and the per-folder uid are unused.
func (u *userMailbox) Save(folder string, r io.Reader, uid uint32, size int64, flags, keywords []string, guid [16]byte) (string, uint32, [16]byte, error) {
	return u.SaveReceived(folder, r, uid, size, flags, keywords, guid, time.Time{})
}

// SaveReceived writes the INTERNALDATE into the trailer's R, which the storage
// rebuild reads; zero is the save time (#2175).
func (u *userMailbox) SaveReceived(folder string, r io.Reader, _ uint32, _ int64, _, _ []string, guid [16]byte, received time.Time) (string, uint32, [16]byte, error) {
	var noGUID [16]byte
	whole := time.Now()
	defer func() { mailboxmetrics.ObserveSave(driverName, time.Since(whole)) }()

	if u.b.writeSem != nil {
		// Waiting for a slot is somebody else's write, not this one's work,
		// and left unmeasured it would look like storage being slow.
		sem := time.Now()
		u.b.writeSem <- struct{}{}
		mailboxmetrics.ObserveSavePart(driverName, "sem", time.Since(sem))
		defer func() { <-u.b.writeSem }()
	}
	tRead := time.Now()
	sealedIn := mailcrypt.SealedOf(r) // before Guard wraps the reader
	r, err := mailcrypt.Guard(r)
	if err != nil {
		return "", 0, noGUID, fmt.Errorf("mdbox/save: %w", err)
	}
	body, err := readBodyCRLF(r)
	mailboxmetrics.ObserveSavePart(driverName, "read", time.Since(tRead))
	if err != nil {
		return "", 0, noGUID, fmt.Errorf("mdbox/save: read body: %w", err)
	}
	plainLen := uint32(len(body))
	view, err := u.crypt(folder)
	if err != nil {
		return "", 0, noGUID, fmt.Errorf("mdbox/save: folder key: %w", err)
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
		return "", 0, noGUID, fmt.Errorf("mdbox/save: %w", err)
	}
	body = stored.Bytes()
	tPrepare := time.Now()
	if err := u.ensureFolder(u.folderPath(folder)); err != nil {
		return "", 0, noGUID, fmt.Errorf("mdbox/save: mkdir folder: %w", mailboxmetrics.ClassifyWrite(driverName, folder, err))
	}
	if err := os.MkdirAll(u.storagePath(), 0o700); err != nil {
		return "", 0, noGUID, fmt.Errorf("mdbox/save: mkdir storage: %w", mailboxmetrics.ClassifyWrite(driverName, folder, err))
	}
	m, err := u.openMap()
	if err != nil {
		return "", 0, noGUID, err
	}

	// Zero guid means generate; a supplied guid is stored verbatim (RFC 8474 EMAILID stability).
	if guid == noGUID {
		guid = randomGUID()
	}
	// The header size belongs to the file this lands in, which rotation below
	// decides; the two sizes differ by two bytes, so the larger serves the
	// arithmetic.
	recLen := uint32(dboxRecordLen(body, guid, folder, messageHeaderSizeLegacy))
	mailboxmetrics.ObserveSavePart(driverName, "prepare", time.Since(tPrepare))

	var mapUID uint32
	tLock := time.Now()
	err = m.Place(func(p *mdboxmap.Placement) error {
		mailboxmetrics.ObserveSavePart(driverName, "lock", time.Since(tLock))
		var perr error
		mapUID, perr = u.place(p, folder, body, guid, received, recLen)
		return perr
	})
	if err != nil {
		return "", 0, noGUID, err
	}
	return strconv.FormatUint(uint64(mapUID), 10), plainLen, guid, nil
}

// place writes the record at the end of the chosen m.<N> and registers it, all
// under the caller's map lock hold.
func (u *userMailbox) place(p *mdboxmap.Placement, folder string, body []byte, guid [16]byte, received time.Time, recLen uint32) (uint32, error) {
	return u.placeSized(p, folder, body, guid, received, recLen, recSizes{})
}

// placeSized is place keeping the sizes a re-placed record carries over.
func (u *userMailbox) placeSized(p *mdboxmap.Placement, folder string, body []byte, guid [16]byte, received time.Time, recLen uint32, keep recSizes) (uint32, error) {
	fileID := p.HighestFileID()
	if fileID == 0 {
		fileID = 1
	}
	curSize, _ := u.fileSize(u.mfilePath(fileID))
	// Roll to a fresh file_id past the size cap or the rotate interval, the age
	// taken from a persisted stamp rather than btime.
	nowT := u.b.clock()
	rotate := uint32(curSize)+recLen > u.b.rotateSizeOrDefault()
	if !rotate && u.b.rotateInterval > 0 {
		if ct, ok := p.CreateTime(fileID); ok && nowT.Sub(time.Unix(ct, 0)) > u.b.rotateInterval {
			rotate = true
		}
	}
	if rotate {
		// Rotation is periodic, not per-message, so it is reported apart: an
		// average that hides it reads as every save being slower than it is.
		tRotate := time.Now()
		var err error
		fileID, err = p.AllocFileID()
		mailboxmetrics.ObserveSavePart(driverName, "rotate", time.Since(tRotate))
		if err != nil {
			return 0, fmt.Errorf("mdbox/save: alloc file id: %w", err)
		}
	}

	tOpen := time.Now()
	// O_RDWR, not O_WRONLY: an append has to read the file's header line to
	// learn the header size it must write at (#1525).
	f, err := os.OpenFile(u.mfilePath(fileID), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, fmt.Errorf("mdbox/save: open m.%d: %w", fileID, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return 0, fmt.Errorf("mdbox/save: stat handle: %w", err)
	}
	offset := uint32(st.Size())
	// A file this save created is a directory entry a crash can lose, and the
	// map would then name a file that is not there (#1847).
	createdFile := offset == 0
	mailboxmetrics.ObserveSavePart(driverName, "open", time.Since(tOpen))

	// The file decides the header size, not this binary: a 30-byte header in
	// a file whose line says M20 is a record no reader can find (#1525).
	hdrSize := messageHeaderSize
	if offset > 0 {
		hdrSize, err = fileHeaderSizeOf(f)
		if err != nil {
			f.Close() //nolint:errcheck
			return 0, fmt.Errorf("mdbox/save: m.%d: %w", fileID, err)
		}
	}
	msgRecord := buildDboxMessageRecordSized(body, guid, folder, hdrSize, received, keep)
	// The dbox file-header line is a file-level header: emit it only for the first
	// record in a new physical file (offset 0). Appended records start directly at
	// their message header, matching the dbox v2 layout.
	record := msgRecord
	if offset == 0 {
		record = append(buildDboxFileHeader(), msgRecord...)
		// Anchor the age clock for this file and, if configured, reserve its space
		// up front. Both are best-effort; a failure must not fail the Save.
		if rerr := p.RecordFileCreated(fileID, nowT.Unix()); rerr != nil {
			slog.Warn("mdbox: record file create-time failed", "user", u.username, "file_id", fileID, "err", rerr)
		}
		if u.b.preallocate {
			if perr := preallocateFile(f, int64(u.b.rotateSizeOrDefault())); perr != nil {
				slog.Warn("mdbox: preallocate failed", "user", u.username, "file_id", fileID, "err", perr)
			}
		}
	}
	recLen = uint32(len(record))
	if err := p.Held(); err != nil {
		f.Close() //nolint:errcheck
		return 0, fmt.Errorf("mdbox/save: m.%d: %w", fileID, err)
	}
	tWrite := time.Now()
	// At the offset the map will record, not O_APPEND's end: the two agree only
	// because the map lock owns the end (#2234).
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		return 0, err
	}
	wn, werr := f.WriteAt(record, int64(offset))
	mailboxmetrics.ObserveSavePart(driverName, "write", time.Since(tWrite))
	mailboxmetrics.ObserveIO(driverName, mailboxmetrics.OpMessageWrite, time.Since(tWrite), int64(wn))
	if werr != nil {
		f.Close()
		return 0, fmt.Errorf("mdbox/save: write record: %w", mailboxmetrics.ClassifyWrite(driverName, folder, werr))
	}
	// Before the map names it, and so before the delivery is answered: the map
	// entry would otherwise point at bytes a crash never wrote (#1847).
	if u.b.fsync.SyncsBody() {
		if serr := fsyncFile(f); serr != nil {
			f.Close() //nolint:errcheck
			return 0, fmt.Errorf("mdbox/save: sync m.%d: %w", fileID, mailboxmetrics.ClassifyWrite(driverName, folder, serr))
		}
	}
	if createdFile && u.b.fsync.SyncsDir() {
		if serr := fsyncDir(u.storagePath()); serr != nil {
			f.Close() //nolint:errcheck
			return 0, fmt.Errorf("mdbox/save: sync storage dir: %w", serr)
		}
	}
	// Close is its own part: on a networked filesystem this is where the
	// write is actually paid for, and folding it into the write above would
	// name the wrong step.
	tClose := time.Now()
	cerr := f.Close()
	mailboxmetrics.ObserveSavePart(driverName, "close", time.Since(tClose))
	if cerr != nil {
		return 0, fmt.Errorf("mdbox/save: close m.%d: %w", fileID, cerr)
	}

	tMap := time.Now()
	if afterMapAppend != nil {
		afterMapAppend()
	}
	mapUID, err := p.AppendRecord(fileID, offset, recLen, guid)
	mailboxmetrics.ObserveSavePart(driverName, "map", time.Since(tMap))
	if err != nil {
		return 0, fmt.Errorf("mdbox/save: map append: %w", err)
	}
	return mapUID, nil
}

// Fetch returns a reader positioned at the body of map_uid filename. altTier
// opens the alt path directly, sparing a wasted primary open.
func (u *userMailbox) Fetch(folder, filename string, altTier bool) (io.ReadCloser, error) {
	mapUID, err := parseFilename(filename)
	if err != nil {
		return nil, fmt.Errorf("mdbox/fetch: %w", err)
	}
	m, err := u.openMap()
	if err != nil {
		return nil, err
	}
	// Three parts so the totals reconcile against maildir, where lookup and
	// open are one open by name and record does not exist (#1205). The body
	// streams to the caller and is not timed (#1517).
	lookupStart := time.Now()
	entry, ok, err := m.Lookup(mapUID)
	mdboxmap.ObserveReadPart("lookup", time.Since(lookupStart))
	if err != nil {
		return nil, fmt.Errorf("mdbox/fetch: lookup: %w", err)
	}
	if !ok {
		// The folder index names a map_uid the map no longer carries: usually
		// divergence, sometimes a stale fetch racing purge.
		return nil, fmt.Errorf("mdbox/fetch: map_uid %d not found: %w", mapUID, mailbox.ErrCorruptStorage)
	}

	// The records of every folder share the m.N files; the folder names the
	// key that opens this one.
	view, err := u.crypt(folder)
	if err != nil {
		return nil, fmt.Errorf("mdbox/fetch: folder key: %w", err)
	}
	rc, err := u.openEntry(view, entry, altTier)
	if !errors.Is(err, os.ErrNotExist) {
		return rc, err
	}
	// A purge elsewhere may have moved the record on: reload once. As the
	// reference does, the caller tells expunged from lost by its folder index.
	metricReadRefreshed.Inc()
	fresh, ok, rerr := m.LookupReloaded(mapUID)
	if rerr != nil {
		return nil, fmt.Errorf("mdbox/fetch: reload: %w", rerr)
	}
	if !ok {
		return nil, fmt.Errorf("mdbox/fetch: map_uid %d: %w", mapUID, mailbox.ErrExpunged)
	}
	if fresh.FileID == entry.FileID {
		return nil, fmt.Errorf("%w: %w", err, mailbox.ErrCorruptStorage)
	}
	rc, err = u.openEntry(view, fresh, altTier)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %w", err, mailbox.ErrCorruptStorage)
	}
	return rc, err
}

// openEntry opens the record a map entry names; a missing file comes back as
// os.ErrNotExist for Fetch to decide on.
func (u *userMailbox) openEntry(view *mailcrypt.Layer, entry mdboxmap.MapEntry, altTier bool) (io.ReadCloser, error) {
	primary := u.mfilePath(entry.FileID)
	alt := u.mfileAltPath(entry.FileID)

	// Fast path: the index flag names the tier, so open alt directly. The hint is
	// best-effort: a stale flag or a corrupt alt copy falls through to primary
	// rather than surfacing as corruption.
	if altTier && u.AltEnabled() {
		openStart := time.Now()
		f, ferr := os.Open(alt)
		mdboxmap.ObserveReadPart("open", time.Since(openStart))
		if ferr == nil {
			recordStart := time.Now()
			rc, berr := openRecordBody(view, f, entry.Offset, entry.GUID)
			mdboxmap.ObserveReadPart("record", time.Since(recordStart))
			if berr == nil {
				return rc, nil
			}
			_ = f.Close()
		}
	}

	openStart := time.Now()
	f, ferr := os.Open(primary)
	if ferr != nil {
		// Safety fallback: flag may lag reality if altmove ran before the
		// index was updated. Try alt before giving up.
		if errors.Is(ferr, os.ErrNotExist) && u.AltEnabled() {
			f, ferr = os.Open(alt)
		}
		if ferr != nil {
			mdboxmap.ObserveReadPart("open", time.Since(openStart))
			return nil, fmt.Errorf("mdbox/fetch: open m.%d: %w", entry.FileID, ferr)
		}
	}
	mdboxmap.ObserveReadPart("open", time.Since(openStart))
	recordStart := time.Now()
	rc, err := openRecordBody(view, f, entry.Offset, entry.GUID)
	mdboxmap.ObserveReadPart("record", time.Since(recordStart))
	if err != nil {
		_ = f.Close()
		return nil, corruptFetchErr(entry.FileID, err)
	}
	return rc, nil
}

// openRecordBody returns a reader over exactly the body, read only as far as the
// consumer goes (#1517). Truncation is checked here against the file size, so it
// is reported from Fetch rather than as an EOF nobody classifies.
func openRecordBody(l *mailcrypt.Layer, f *os.File, offset uint32, guid [16]byte) (io.ReadCloser, error) {
	bodyOff, size, err := readRecordHeader(f, offset)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat: %w", err)
	}
	if bodyOff+int64(size) > st.Size() {
		return nil, fmt.Errorf("read body: %w", io.ErrUnexpectedEOF)
	}
	// A map entry pointing at another message's bytes would serve that message
	// as this one (#2234); a zero on either side has nothing to compare.
	if guid != ([16]byte{}) {
		end := bodyOff + int64(size)
		if _, tr, terr := scanTrailer(io.NewSectionReader(f, end, st.Size()-end), 4096); terr == nil &&
			tr.guid != ([16]byte{}) && tr.guid != guid {
			return nil, fmt.Errorf("%w: trailer GUID %x, map GUID %x", errCorruptRecord, tr.guid, guid)
		}
	}
	sec := io.NewSectionReader(f, bodyOff, int64(size))
	head := make([]byte, mailcrypt.PrefixLen)
	n, _ := sec.ReadAt(head, 0)
	switch mailcrypt.Classify(head[:n]) {
	case mailcrypt.Age:
		// Our own body, CRLF already, read in place by chunk.
		return l.Open(sec, f)
	case mailcrypt.Reference:
		o, err := l.Open(sec, nil)
		if err != nil {
			return nil, err
		}
		return &sectionCloser{Reader: crlf.New(o), f: f, inner: o}, nil
	}
	return &sectionCloser{
		Reader: crlf.New(sec),
		f:      f,
	}, nil
}

// sectionCloser closes the file the section was cut from. The body goes out
// through crlf.New: a record written by another implementation can be bare LF,
// and deciding per record would be the second read #1517 removed (#1527).
type sectionCloser struct {
	io.Reader
	f *os.File
	// inner is a decrypted body that holds a file of its own (the cache).
	inner io.Closer
}

func (s *sectionCloser) Close() error {
	if s.inner != nil {
		_ = s.inner.Close()
	}
	return s.f.Close()
}

// readRecordHeader skips a file header line if present, parses the message
// header at the size the file announces, and returns the body's start and length.
func readRecordHeader(f *os.File, offset uint32) (bodyOff int64, size uint64, err error) {
	if _, err = f.Seek(int64(offset), io.SeekStart); err != nil {
		return 0, 0, fmt.Errorf("seek: %w", err)
	}
	window := make([]byte, 64)
	n, err := f.Read(window)
	if err != nil {
		return 0, 0, fmt.Errorf("read record start: %w", err)
	}
	skip, ok := peekFileHeaderLen(window[:n])
	if !ok {
		return 0, 0, fmt.Errorf("%w: malformed record @%d", errCorruptRecord, offset)
	}
	hdrSize, err := recordHeaderSize(f, window[:n], skip)
	if err != nil {
		return 0, 0, err
	}
	hdrOff := int64(offset) + int64(skip)
	if _, err = f.Seek(hdrOff, io.SeekStart); err != nil {
		return 0, 0, fmt.Errorf("seek to message header: %w", err)
	}
	mh := make([]byte, hdrSize)
	if _, err = io.ReadFull(f, mh); err != nil {
		return 0, 0, fmt.Errorf("read message header: %w", err)
	}
	if err := checkMessageHeader(mh); err != nil {
		// The file announced one header size and the record was written at
		// the other (#1523..#1525). The record is undamaged and the trailing LF
		// says which size is right; purge would not bring these back.
		recovered, rerr := readMessageHeaderAtOtherSize(f, hdrOff, hdrSize)
		if rerr != nil {
			return 0, 0, err
		}
		logOtherHeaderSize(f.Name(), offset, hdrSize, len(recovered))
		mh, hdrSize = recovered, len(recovered)
	}
	size, err = strconv.ParseUint(strings.TrimSpace(string(mh[13:29])), 16, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: parse size: %v", errCorruptRecord, err)
	}
	return hdrOff + int64(hdrSize), size, nil
}

// readMessageHeaderAtOtherSize re-reads the header at the size the file did
// not announce, and returns it only when it passes the same check. Two sizes
// exist, so there is exactly one alternative and no searching.
func readMessageHeaderAtOtherSize(f *os.File, hdrOff int64, announced int) ([]byte, error) {
	other := messageHeaderSize
	if announced == messageHeaderSize {
		other = messageHeaderSizeLegacy
	}
	mh := make([]byte, other)
	if _, err := f.ReadAt(mh, hdrOff); err != nil {
		return nil, err
	}
	if err := checkMessageHeader(mh); err != nil {
		return nil, err
	}
	return mh, nil
}

// checkMessageHeader: the two magic bytes and LF last. The LF is what catches a
// header read at the wrong size -- the byte after a header is rarely a newline.
func checkMessageHeader(mh []byte) error {
	if len(mh) < 30 || mh[0] != magicPreByte0 || mh[1] != magicPreByte1 {
		return fmt.Errorf("%w: bad message magic", errCorruptRecord)
	}
	if mh[len(mh)-1] != '\n' {
		return fmt.Errorf("%w: message header does not end in LF", errCorruptRecord)
	}
	return nil
}

// corruptFetchErr classifies a read failure: truncation or a bad record is
// corruption; EIO and EACCES are transient and must not trigger a rebuild.
func corruptFetchErr(fileID uint32, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, errCorruptRecord) {
		return fmt.Errorf("mdbox/fetch: read m.%d: %w: %w", fileID, err, mailbox.ErrCorruptStorage)
	}
	return fmt.Errorf("mdbox/fetch: read m.%d: %w", fileID, err)
}

// Remove decrements the map record's refcount. Bytes stay on disk; purge
// reclaims them later. Idempotent: a Remove of an already-zero-ref record is a
// no-op (UpdateRefcounts clamps at zero).
// RemoveManyHeld drops the refcount of every named body in one pass, so an
// expunge locks the user's map once instead of once per message (#1884).
func (u *userMailbox) RemoveManyHeld(_ string, filenames []string) error {
	if len(filenames) == 0 {
		return nil
	}
	uids := make([]uint32, 0, len(filenames))
	for _, name := range filenames {
		mapUID, err := parseFilename(name)
		if err != nil {
			return fmt.Errorf("mdbox/remove: %w", err)
		}
		uids = append(uids, mapUID)
	}
	m, err := u.openMap()
	if err != nil {
		return err
	}
	return m.UpdateRefcounts(uids, -1)
}

func (u *userMailbox) Remove(_, filename string) error {
	mapUID, err := parseFilename(filename)
	if err != nil {
		return fmt.Errorf("mdbox/remove: %w", err)
	}
	m, err := u.openMap()
	if err != nil {
		return err
	}
	return m.UpdateRefcounts([]uint32{mapUID}, -1)
}

// RestoreMoved takes back the reference Move dropped on orig and drops the one
// the re-save took; the bytes of orig stay until a purge.
func (u *userMailbox) RestoreMoved(_, orig, _, moved string, _ *mailbox.MessageMeta) error {
	origUID, err := parseFilename(orig)
	if err != nil {
		return fmt.Errorf("mdbox/restore: %w", err)
	}
	movedUID, err := parseFilename(moved)
	if err != nil {
		return fmt.Errorf("mdbox/restore: %w", err)
	}
	m, err := u.openMap()
	if err != nil {
		return err
	}
	if err := m.UpdateRefcounts([]uint32{origUID}, +1); err != nil {
		return fmt.Errorf("mdbox/restore: source refcount: %w", err)
	}
	return m.UpdateRefcounts([]uint32{movedUID}, -1)
}

var _ mailbox.MoveRestorer = (*userMailbox)(nil)

// Copy implements the optional Copyable interface for O(1) IMAP COPY. Returns
// the source filename unchanged: the destination folder stores the same map_uid
// under a fresh per-folder UID, and only the refcount changes on disk.
func (u *userMailbox) Copy(_, srcFilename, _ string, _ uint32) (string, error) {
	mapUID, err := parseFilename(srcFilename)
	if err != nil {
		return "", fmt.Errorf("mdbox/copy: %w", err)
	}
	m, err := u.openMap()
	if err != nil {
		return "", err
	}
	if err := m.UpdateRefcounts([]uint32{mapUID}, +1); err != nil {
		return "", fmt.Errorf("mdbox/copy: refcount inc: %w", err)
	}
	return srcFilename, nil
}

// receivedOf is the R a stored record carries, for a re-save that must keep it;
// zero when it cannot be read, and the re-save stamps the time of the move.
func (u *userMailbox) receivedOf(mapUID uint32) time.Time {
	m, err := u.openMap()
	if err != nil {
		return time.Time{}
	}
	entry, ok, err := m.Lookup(mapUID)
	if err != nil || !ok {
		return time.Time{}
	}
	for _, p := range []string{u.mfilePath(entry.FileID), u.mfileAltPath(entry.FileID)} {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		_, tr, rerr := readRecordBodyAndTrailer(f, entry.Offset)
		_ = f.Close()
		if rerr == nil {
			return tr.internalDate
		}
	}
	return time.Time{}
}

// Move re-saves with the same GUID (RFC 8474: EMAILID must survive) and
// unreferences the source, both folder locks taken in sorted order.
func (u *userMailbox) Move(srcFolder, dstFolder, filename string, guid [16]byte) (string, [16]byte, error) {
	var noGUID [16]byte
	mapUID, err := parseFilename(filename)
	if err != nil {
		return "", noGUID, fmt.Errorf("mdbox/move: %w", err)
	}
	var newName string
	outGUID := guid
	err = u.withTwoMailboxLocks(srcFolder, dstFolder, func() error {
		if outGUID == noGUID {
			// No caller-supplied id: the map record holds the effective GUID.
			m, merr := u.openMap()
			if merr != nil {
				return merr
			}
			entry, ok, lerr := m.Lookup(mapUID)
			if lerr != nil {
				return fmt.Errorf("mdbox/move: lookup: %w", lerr)
			}
			if !ok {
				return fmt.Errorf("mdbox/move: map_uid %d not found: %w", mapUID, mailbox.ErrCorruptStorage)
			}
			outGUID = entry.GUID
		}
		rc, ferr := u.Fetch(srcFolder, filename, false)
		if ferr != nil {
			return fmt.Errorf("mdbox/move: fetch: %w", ferr)
		}
		body, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			return fmt.Errorf("mdbox/move: read: %w", rerr)
		}
		name, _, saved, serr := u.SaveReceived(dstFolder, bytes.NewReader(body), 0, int64(len(body)), nil, nil, outGUID, u.receivedOf(mapUID))
		if serr != nil {
			return fmt.Errorf("mdbox/move: save: %w", serr)
		}
		if derr := u.Remove(srcFolder, filename); derr != nil {
			return fmt.Errorf("mdbox/move: remove source: %w", derr)
		}
		newName, outGUID = name, saved
		return nil
	})
	if err != nil {
		return "", noGUID, err
	}
	return newName, outGUID, nil
}

// List is intentionally empty: mdbox does not iterate its own directory to
// enumerate messages. The external fileindex is the per-folder source of truth
// (UID -> filename -> map_uid).
func (u *userMailbox) List(_ string) ([]*mailbox.MessageMeta, error) { return nil, nil }

// Scan yields one ScanRecord per stored message across the whole store; folder
// is ignored, since only the folder index knows which folder owns a map_uid.
func (u *userMailbox) Scan(_ string) ([]mailbox.ScanRecord, error) {
	return u.scanStorage()
}

// FolderAgnosticScan reports that mdbox Scan is storage-wide, so the per-folder
// rebuild path must reject it (see mailbox.FolderAgnosticStorage); the
// storage-wide rebuild is RebuildStorage.
func (u *userMailbox) FolderAgnosticScan() bool { return true }

// CompactMap folds the map log into its base: the map is the other structure
// replayed at open, and folding only the folder indexes leaves it.
func (u *userMailbox) CompactMap() error {
	m, err := u.openMap()
	if err != nil {
		return err
	}
	return m.Compact()
}

// MapJournalSizes reports the on-disk size of the map's base index and append
// log, so a caller that folds the map can show what its call moved.
func (u *userMailbox) MapJournalSizes() (int64, int64, error) {
	m, err := u.openMap()
	if err != nil {
		return 0, 0, err
	}
	base, log := m.JournalSizes()
	return base, log, nil
}

// Close releases the cached map handle.
func (u *userMailbox) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.mapping != nil {
		_ = u.mapping.Close()
		u.mapping = nil
	}
	return nil
}

// ---- single-message dbox record (re-implemented here to avoid
// reaching into dboxv2's unexported helpers) ------

// metaOrigMailbox is the trailer key naming the folder a message was saved into,
// so a rebuild restores an orphan instead of guessing. An unknown key is skipped
// by any reader, so adding it changed no offset.
const metaOrigMailbox = 'B'

// buildDboxFileHeader returns the file header line, written once per m.<N>. M
// announces the message header size and every reader takes it from there.
func buildDboxFileHeader() []byte {
	return []byte(fmt.Sprintf("%d M%x C%x\n", dboxVersion, messageHeaderSize, uint32(time.Now().Unix())))
}

// buildDboxMessageRecord packs body into one dbox v2 record without the file
// header line, received now. Compaction passes the source trailer's fields
// through buildDboxMessageRecordSized, or they do not survive the move.
// origMailbox is framed as a line, safe as a folder name holds no newline.
func buildDboxMessageRecord(body []byte, guid [16]byte, origMailbox string, hdrSize int) []byte {
	return buildDboxMessageRecordSized(body, guid, origMailbox, hdrSize, time.Time{}, recSizes{})
}

// recSizes are a record's V and Z as its old trailer gave them; zero derives
// them from the body.
type recSizes struct{ v, z uint32 }

// buildDboxMessageRecordSized keeps the sizes a rewrite carries over: the body
// alone cannot tell a reference-format plaintext size, nor V of a bare-LF one.
func buildDboxMessageRecordSized(body []byte, guid [16]byte, origMailbox string, hdrSize int, received time.Time, keep recSizes) []byte {
	size := uint64(len(body))
	// V is the plaintext's size: a sealed body says it in its own header, so a
	// purge or an alt move that rewrites the record keeps it without a key.
	plain, sealed := size, false
	if mailcrypt.Classify(body) == mailcrypt.Age {
		if n, err := agestream.PlainSize(bytes.NewReader(body), int64(len(body))); err == nil {
			plain, sealed = uint64(n), true
		}
	}
	vsize := uint32(plain)
	if keep.v != 0 {
		vsize = keep.v
	}
	z := uint32(0)
	if sealed {
		z = uint32(plain)
	}
	if keep.z != 0 {
		z = keep.z
	}
	now := uint32(time.Now().Unix())
	if !received.IsZero() {
		now = uint32(received.Unix())
	}

	var buf bytes.Buffer
	buf.Write(buildMessageHeader(size, hdrSize))
	buf.Write(body)
	// Metadata trailer.
	buf.WriteString(magicPost)
	fmt.Fprintf(&buf, "G%s\n", hex.EncodeToString(guid[:]))
	fmt.Fprintf(&buf, "R%x\n", now)
	fmt.Fprintf(&buf, "V%x\n", vsize)
	if z != 0 {
		fmt.Fprintf(&buf, "Z%x\n", z)
	}
	// Original mailbox, skipped by readers that do not know the key. Empty
	// omits it, which no Save path produces.
	if origMailbox != "" {
		fmt.Fprintf(&buf, "%c%s\n", metaOrigMailbox, origMailbox)
	}
	buf.WriteByte('\n')
	return buf.Bytes()
}

// buildDboxRecord builds a file header line and one message record: the layout
// of a single-message file, and of the legacy per-record layout the reader
// still accepts.
func buildDboxRecord(body []byte, guid [16]byte, origMailbox string) []byte {
	return append(buildDboxFileHeader(), buildDboxMessageRecord(body, guid, origMailbox, messageHeaderSize)...)
}

// dboxRecordLen is what the record will occupy, for the rotation arithmetic
// that runs before the target file is known.
func dboxRecordLen(body []byte, guid [16]byte, origMailbox string, hdrSize int) int {
	return len(buildDboxMessageRecord(body, guid, origMailbox, hdrSize))
}

// fileHeaderSizeOf reads M from an open file's first line.
func fileHeaderSizeOf(f *os.File) (int, error) {
	first := make([]byte, 64)
	n, err := f.ReadAt(first, 0)
	if err != nil && n == 0 {
		return 0, fmt.Errorf("read file header: %w", err)
	}
	lf := bytes.IndexByte(first[:n], '\n')
	if lf < 0 {
		return 0, fmt.Errorf("%w: file carries no header line", errCorruptRecord)
	}
	size, ok := parseFileHeaderSize(first[:lf+1])
	if !ok {
		return 0, fmt.Errorf("%w: file carries no usable M", errCorruptRecord)
	}
	return size, nil
}

// parseFileHeaderSize reads the M field of a file header line. The file
// announces its own size and is read with it; only the two sizes that exist are
// accepted, since guessing misplaces every body by the difference (#1522).
func parseFileHeaderSize(line []byte) (int, bool) {
	for _, field := range bytes.Fields(line) {
		if len(field) < 2 || field[0] != 'M' {
			continue
		}
		n, err := strconv.ParseUint(string(field[1:]), 16, 16)
		if err != nil {
			return 0, false
		}
		if n != messageHeaderSize && n != messageHeaderSizeLegacy {
			return 0, false
		}
		return int(n), true
	}
	return 0, false
}

// recordHeaderSize reads the header size from the line introducing the record,
// else from the file's first line: an appended record carries none of its own.
func recordHeaderSize(f *os.File, window []byte, skip int) (int, error) {
	if skip > 0 {
		if size, ok := parseFileHeaderSize(window[:skip]); ok {
			return size, nil
		}
		return 0, fmt.Errorf("%w: file header announces no usable M", errCorruptRecord)
	}
	first := make([]byte, 64)
	n, err := f.ReadAt(first, 0)
	if err != nil && n == 0 {
		return 0, fmt.Errorf("read file header: %w", err)
	}
	if lf := bytes.IndexByte(first[:n], '\n'); lf >= 0 {
		if size, ok := parseFileHeaderSize(first[:lf+1]); ok {
			return size, nil
		}
	}
	return 0, fmt.Errorf("%w: file carries no usable M", errCorruptRecord)
}

// peekFileHeaderLen reports how many leading bytes of the window are a file
// header line, told apart by the first byte: a message header starts with 0x01,
// a file header with an ASCII digit. ok is false on neither -- corrupt.
func peekFileHeaderLen(window []byte) (skip int, ok bool) {
	if len(window) == 0 {
		return 0, false
	}
	if window[0] == magicPreByte0 {
		return 0, true
	}
	if lf := bytes.IndexByte(window, '\n'); lf >= 0 {
		return lf + 1, true
	}
	return 0, false
}

// readRecordBody returns the whole body of the record at offset. Kept for
// callers that genuinely need every byte; Fetch does not, and streams instead.
func readRecordBody(f *os.File, offset uint32) ([]byte, error) {
	bodyOff, size, err := readRecordHeader(f, offset)
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(bodyOff, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek to body: %w", err)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(f, body); err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	return body, nil
}

// readRecordBodyAndTrailer reads body and trailer in one pass, for compaction:
// the destination record must carry the source's GUID and orig-mailbox, or
// identity and the orphan's way home break across a move.
func readRecordBodyAndTrailer(f *os.File, offset uint32) (body []byte, tr parsedTrailer, err error) {
	bodyOff, size, err := readRecordHeader(f, offset)
	if err != nil {
		return nil, tr, err
	}
	if _, err = f.Seek(bodyOff, io.SeekStart); err != nil {
		return nil, tr, fmt.Errorf("seek to body: %w", err)
	}
	body = make([]byte, size)
	if _, err = io.ReadFull(f, body); err != nil {
		return nil, tr, fmt.Errorf("read body: %w", err)
	}
	// The file position is now at the trailer; parse it. A parse error on a
	// compaction read means the destination copy loses its GUID and orig-mailbox
	// (a future orphan could never be restored), so log it rather than swallow it.
	_, parsed, terr := scanTrailer(f, 4096)
	if terr != nil {
		slog.Warn("mdbox: trailer parse failed during compaction; GUID/orig-mailbox lost for this copy",
			"file", f.Name(), "offset", offset, "err", terr)
	}
	return body, parsed, nil
}

// readBodyCRLF reads r fully and ensures every line ends with CRLF (dbox v2
// stream-conversion behaviour).
func readBodyCRLF(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if !needsCRLF(raw) {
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

func needsCRLF(b []byte) bool {
	for i, c := range b {
		if c == '\n' && (i == 0 || b[i-1] != '\r') {
			return true
		}
	}
	return false
}

func parseFilename(s string) (uint32, error) {
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid mdbox filename %q: %w", s, err)
	}
	return uint32(v), nil
}

func randomGUID() [16]byte {
	var g [16]byte
	_, _ = rand.Read(g[:])
	return g
}

// logOtherHeaderSize reports a record read at the size the file does not
// announce: one line per record, so a file full of them reads as such.
func logOtherHeaderSize(file string, offset uint32, announced, actual int) {
	slog.Warn("mdbox: record written at a header size the file does not announce; read at the other size",
		"file", file, "offset", offset, "announced", announced, "actual", actual)
}

// Username implements mailbox.SelfNaming: a diagnostic line names the account.
func (u *userMailbox) Username() string { return u.username }

// LockUser is the name this store's lock keys are built from.
func (u *userMailbox) LockUser() string { return u.lockUser }

// refuseFolderUnderMap refuses a folder taken by a goroutine already holding
// the map; another session of the same user waits instead.
func (u *userMailbox) refuseFolderUnderMap(folder, site string) error {
	mapKey := locks.MdboxMapKey(u.lockUser)
	if _, held := u.b.locker.HoldsResource(mapKey); !held {
		return nil
	}
	folderKey := locks.MailboxKey(u.lockUser, folder)
	metricLockOrderRefused.WithLabelValues(site).Inc()
	slog.Error("mdbox: refusing a folder lock under the map lock",
		"site", site, "outer", mapKey, "inner", folderKey, "issue", "#1884")
	return fmt.Errorf("mdbox/lock: %s wants %s while holding %s: %w", site, folderKey, mapKey, ErrLockOrder)
}

// ErrLockOrder is returned when the pair would be taken map-first, the order
// that meets the expunge path head on.
var ErrLockOrder = errors.New("mdbox: lock order is folder then map")

// HoldFolder runs fn under this folder's hold (mailbox.FolderHolder).
func (u *userMailbox) HoldFolder(folder, site string, fn func() error) error {
	return u.withMailboxLockSite(folder, site, fn)
}

// RemoveHeld is Remove: it changes a refcount in the map and takes no folder
// hold of its own.
func (u *userMailbox) RemoveHeld(folder, filename string) error {
	return u.Remove(folder, filename)
}

// afterMapAppend marks where the map takes the record, for the row that
// asserts the sync came first.
var afterMapAppend func()

// syncFile and syncDir are the durability calls. Test seams: a row counts the
// call, and the order it came in.
var (
	syncFile = (*os.File).Sync
	syncDir  = func(dir string) error {
		d, err := os.Open(dir)
		if err != nil {
			return err
		}
		serr := d.Sync()
		cerr := d.Close()
		if serr != nil {
			return serr
		}
		return cerr
	}
)

// DriverName is the label this driver's messages are counted under.
func (u *userMailbox) DriverName() string { return driverName }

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
			slog.Warn("mdbox: folder list stamp not written; kept lists may miss the change", "dir", u.home, "err", berr)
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
// folder's directory, mailboxes/<name>; its records sit in the shared m.N
// files, sealed to this folder's key (MAILCRYPT §14.2).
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
func (u *userMailbox) SetCryptOwnKey(f func() age.Identity) { u.shares.SetOwnKey(f) }

// CryptUserKey is the user key this handle holds, under user_key:
// password; nil otherwise.
func (u *userMailbox) CryptUserKey() age.Identity {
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

// crypt is the crypt layer's view of folder.
func (u *userMailbox) crypt(folder string) (*mailcrypt.Layer, error) {
	return u.b.crypt.For(u.cryptRef(folder))
}

// CryptKeyLocked reports whether no key of folder opens on this handle
// (mailcrypt.Layer.KeyLocked), for a reader that decides before it opens.
func (u *userMailbox) CryptKeyLocked(folder string) (bool, error) {
	v, err := u.crypt(folder)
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

// HierarchySeparator is the separator of the folder names this store is given
// (mailbox.HierarchySeparated): RENAME finds a folder's children by it.
func (u *userMailbox) HierarchySeparator() string { return u.separator }
