// Package maildir implements MailboxBackend for Maildir format.
// Filename: {secs}.M{usecs}P{pid}_{seq}.{hostname}:2,{flags}
// uidlist: yarilo-uidlist v3
package maildir

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/storage/folderstamp"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/crlf"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mboxenc"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxmetrics"
	"github.com/yarilomail/yarilo/v2/pkg/filelock"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Backend is the Maildir MailboxBackend factory. Holds only
// process-wide state (hostname, pid); per-user state lives in userMailbox.
type Backend struct {
	hostname string
	pid      int
	// lockMethod is how a write to a shared file excludes another writer.
	lockMethod filelock.Method
	// fsync says what reaches the disk before a delivery is answered (#1847).
	fsync    mailbox.FsyncMode
	writeSem chan struct{} // nil = unlimited
	listUTF8 bool          // true = UTF-8 on disk (default); false = modified-UTF-7
	// proactiveScan is maildir_sync_on_select: whether opening a folder
	// reconciles the index against cur/ and new/. Default on.
	proactiveScan bool
	// crypt seals bodies on save and opens them on fetch (MAILCRYPT).
	crypt *mailcrypt.Layer
}

// Option configures a Backend at construction time.
type Option func(*Backend)

// WithProactiveScan carries maildir_sync_on_select: turned off, the folder is
// served from the index alone.
func WithProactiveScan(on bool) Option {
	return func(b *Backend) { b.proactiveScan = on }
}

// WithLockMethod chooses the transport for the locks this driver takes on
// shared files: flock by default (#1840).
func WithLockMethod(m filelock.Method) Option {
	return func(b *Backend) { b.lockMethod = m }
}

// WithCrypt sets the layer that encrypts bodies at rest; without it bodies
// are stored as given and planted ciphertext is still refused.
func WithCrypt(l *mailcrypt.Layer) Option {
	return func(b *Backend) { b.crypt = l.ForDriver(driverName) }
}

// WithFsync sets what a delivery makes durable before it is acknowledged.
func WithFsync(m mailbox.FsyncMode) Option {
	return func(b *Backend) { b.fsync = m }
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

// before storage and comparison. Default true.

// New creates a Maildir backend.
func New(opts ...Option) *Backend {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "localhost"
	}
	b := &Backend{
		hostname:      hostname,
		pid:           os.Getpid(),
		lockMethod:    filelock.MethodFlock,
		fsync:         mailbox.FsyncOptimized,
		listUTF8:      true,
		proactiveScan: true,
	}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// OpenUser returns a per-session handle bound to u. Path resolution uses u.Home;
// usernames are never converted to paths.
func (b *Backend) OpenUser(u *mailbox.UserInfo) mailbox.UserMailbox {
	// No mail_path from userdb: default to <home>/Maildir, making INBOX the
	// maildir root rather than a home/INBOX subdirectory.
	mailPath := u.MailPath
	if mailPath == "" {
		mailPath = filepath.Join(u.Home, "Maildir")
	}
	explicit := true
	inboxPath := mailPath
	if u.InboxPath != "" {
		inboxPath = u.InboxPath
	}
	return &userMailbox{
		b:                b,
		home:             u.Home,
		mailPath:         mailPath,
		inboxPath:        inboxPath,
		explicitMailPath: explicit,
		controlDir:       u.ControlDir,
		separator:        mailbox.SepOrDefault(u.Separator),
		escapeChar:       u.StorageEscapeChar,
		username:         u.Username,
		lockUser:         u.LockUser(),
		aclPlace:         aclPlaceOf(u, "maildir"),
		owner:            locks.Owner(u.Username, u.LockID()),
		listUTF8:         b.listUTF8,
	}
}

// folderCache is one folder's mtime-validated view of its uidlist and directory.
// Its own mutex: the scan reaches it holding no mailbox lock since #1626.
type folderCache struct {
	mu sync.Mutex
	// listAgreed is the list as it was when the index's UID space was last
	// found to agree with it; listAppended is it after this process's own row
	// grew it by that row alone, for the index to record (#2643).
	listAgreed, listAppended mailbox.MaildirStamp
	uidMap                   map[string]uint32
	// byUID is the same mapping read the other way, which is how a record asks:
	// it has the uid and wants the name (#1700).
	byUID map[uint32]string
	// shared counts the bases of each uid more than one base names: a row a
	// later one did not replace, which byUID answers with one of them (#2941).
	shared   map[uint32]int
	guidMap  map[string][16]byte // explicit GUID overrides; empty for name-derived GUIDs
	uidStamp listStamp
	entries  []os.DirEntry
	dirMtime time.Time
	// scanned holds what a stat gave for a filename. Only that: a change
	// renames the file, so these cannot move under a name (#1800).
	scanned map[string]scanFacts
	// checked says a walk has just compared this folder with the disk, so a
	// lookup answers from the maps without stating them again (#1875).
	checked bool
	// uidLent says uidMap has been handed to a reader, who may range over it
	// unlocked: a change copies it first.
	uidLent bool
	// listFD stays open on the list uidMap was read from: while it is, no
	// other file can take its inode, so the same inode is the same file (#2183).
	listFD *os.File
	fdIno  uint64
	fdDev  uint64
	// usedSeq orders the folders by last read, for heldListsPerUser.
	usedSeq uint64
}

// scanFacts is what one walk had to read the file for. The rest is derived
// every walk: a keyword file or a list override changes no filename.
type scanFacts struct {
	size  uint32
	vsize uint32
	date  time.Time
}

// scanFactsFor returns what an earlier walk read for this name.
func (c *folderCache) scanFactsFor(name string) (scanFacts, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.scanned[name]
	return f, ok
}

// keepScanned replaces the read set with what this walk saw, so a name that is
// gone stops being remembered.
func (c *folderCache) keepScanned(facts map[string]scanFacts) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scanned = facts
}

// snapshotUIDs returns the cached map when the uidlist has not moved. The map
// escapes the lock, so nothing may write into it afterwards.
func (c *folderCache) snapshotUIDs(stamp listStamp) (map[string]uint32, bool) {
	m, _, ok := c.snapshotUIDsAs(stamp, true)
	return m, ok
}

// snapshotUIDsAs is snapshotUIDs for a caller that may only ask whether the
// map stands for stamp: lend false returns no map, only its row count taken
// under the lock, since a map not lent is changed in place by the next row.
func (c *folderCache) snapshotUIDsAs(stamp listStamp, lend bool) (map[string]uint32, int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uidMap != nil && stamp.same(c.uidStamp) {
		return c.handOutLocked(lend), len(c.uidMap), true
	}
	return nil, 0, false
}

// handOutLocked is the map a read returns: the cache's own, marked lent, or
// none for a caller that asks under the lock afterwards (#2941).
func (c *folderCache) handOutLocked(lend bool) map[string]uint32 {
	if !lend {
		return nil
	}
	c.uidLent = true
	return c.uidMap
}

// baseOfLoaded names a uid from the map as it stands, for a caller that has
// just loaded it and needs no second opinion from the filesystem.
func (c *folderCache) baseOfLoaded(uid uint32) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	base, ok := c.byUID[uid]
	return base, ok
}

// lookupLocked answers base's uid and whether another base names it too, from
// the map as it stands, lending nothing: a delivery's questions are about a
// few names, and a lent map is copied whole by the next row (#2941).
func (c *folderCache) lookupLocked(base string) (uid uint32, known, shared bool) {
	uid, known = c.uidMap[base]
	if known {
		_, shared = c.shared[uid]
	}
	return uid, known, shared
}

// ownerLocked names a base other than base that the map gives uid, if any.
func (c *folderCache) ownerLocked(uid uint32, base string) (string, bool) {
	owner, ok := c.byUID[uid]
	if !ok {
		return "", false
	}
	if owner != base {
		return owner, true
	}
	if _, shared := c.shared[uid]; !shared {
		return "", false
	}
	// Two bases name uid and byUID kept this one: the other is found by a
	// walk, which only a list already wrong in this way pays for.
	for b, u := range c.uidMap {
		if u == uid && b != base {
			return b, true
		}
	}
	return "", false
}

// copyLentLocked gives the cache a map of its own before a change, when the
// one it holds was lent to a reader who may range over it unlocked (#2184).
func (c *folderCache) copyLentLocked(extra int) {
	if !c.uidLent {
		return
	}
	m := make(map[string]uint32, len(c.uidMap)+extra)
	for k, v := range c.uidMap {
		m[k] = v
	}
	c.uidMap, c.uidLent = m, false
	listMapCopies.Add(1)
}

// listMapCopies counts the copies a change made of a lent map: what lending
// costs, as a number a test asserts.
var listMapCopies atomic.Int64

// ListMapCopies is how many lent list maps a change has copied since the
// process started. Test seam.
func ListMapCopies() int64 { return listMapCopies.Load() }

// putLocked sets base's uid, keeping byUID and shared in step with uidMap.
func (c *folderCache) putLocked(base string, uid uint32) {
	old, had := c.uidMap[base]
	if had && old == uid {
		return
	}
	c.uidMap[base] = uid
	if had {
		c.leaveLocked(old, base)
	}
	if c.byUID == nil {
		c.byUID = map[uint32]string{}
	}
	if owner, taken := c.byUID[uid]; taken && owner != base {
		if c.shared == nil {
			c.shared = map[uint32]int{}
		}
		if c.shared[uid] == 0 {
			c.shared[uid] = 1
		}
		c.shared[uid]++
	}
	c.byUID[uid] = base
}

// leaveLocked takes base off uid, which it no longer holds.
func (c *folderCache) leaveLocked(uid uint32, base string) {
	n := c.shared[uid]
	if n == 0 {
		if c.byUID[uid] == base {
			delete(c.byUID, uid)
		}
		return
	}
	if n > 2 {
		c.shared[uid] = n - 1
	} else {
		delete(c.shared, uid)
	}
	if c.byUID[uid] == base {
		// Another base still holds uid: byUID names it, found by a walk that
		// only a list already naming one uid twice pays for.
		for b, v := range c.uidMap {
			if v == uid {
				c.byUID[uid] = b
				break
			}
		}
	}
}

// snapshotChecked answers from the map alone, inside the window a walk earned.
func (c *folderCache) snapshotChecked(lend bool) (map[string]uint32, int, listStamp, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checked && c.uidMap != nil {
		return c.handOutLocked(lend), len(c.uidMap), c.uidStamp, true
	}
	return nil, 0, listStamp{}, false
}

// readTail parses the rows appended since the map was read, through the
// descriptor it was read with: a path opened again may name another file by
// then (#1875, #2183).
func (c *folderCache) readTail(stamp listStamp, lend bool) (map[string]uint32, int, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uidMap == nil || !c.holdsLocked(stamp) || stamp.size <= c.uidStamp.size {
		return nil, 0, false, nil
	}
	// The descriptor's own size, not the path's: they differ when the path no
	// longer names this file.
	if fi, err := c.listFD.Stat(); err != nil || fi.Size() != stamp.size {
		return nil, 0, false, nil
	}
	at := c.uidStamp.size
	if !appendedAt(c.listFD, at) {
		return nil, 0, false, nil
	}
	// The tail alone is parsed, then merged: the map is copied only when it
	// was lent, not on every row another process appends (#2941).
	tail, tailGUIDs, err := parseUIDRowsOrdered(io.NewSectionReader(c.listFD, at, stamp.size-at))
	if err != nil {
		return nil, 0, false, err
	}
	c.copyLentLocked(len(tail))
	for _, r := range tail {
		c.putLocked(r.base, r.uid)
	}
	for k, v := range tailGUIDs {
		if c.guidMap == nil {
			c.guidMap = make(map[string][16]byte, len(tailGUIDs))
		}
		c.guidMap[k] = v
	}
	c.uidStamp = stamp
	return c.handOutLocked(lend), len(c.uidMap), true, nil
}

// holdsLocked says the stamp names the file the held descriptor is open on.
func (c *folderCache) holdsLocked(stamp listStamp) bool {
	return c.listFD != nil && stamp.ino != 0 && stamp.ino == c.fdIno && stamp.dev == c.fdDev
}

// holdFDLocked makes f the descriptor the map stands for; the one held before
// is closed.
func (c *folderCache) holdFDLocked(f *os.File, stamp listStamp) {
	if c.listFD != nil && c.listFD != f {
		_ = c.listFD.Close()
	}
	c.listFD, c.fdIno, c.fdDev = f, stamp.ino, stamp.dev
}

// heldListsPerUser bounds the list descriptors one user keeps open. The
// reference holds one per open mailbox; our maps outlive the open (#1875), and
// a LIST-STATUS over hundreds of folders must not hold hundreds (#2183).
const heldListsPerUser = 32

// touch marks the folder's map as just read.
func (u *userMailbox) touch(c *folderCache) {
	n := u.listUseSeq.Add(1)
	c.mu.Lock()
	c.usedSeq = n
	c.mu.Unlock()
}

// boundHeldLists drops the least recently read maps, descriptor and all, past
// heldListsPerUser: a map without its descriptor would trust the inode again.
func (u *userMailbox) boundHeldLists() {
	u.cacheMu.Lock()
	defer u.cacheMu.Unlock()
	type held struct {
		c   *folderCache
		seq uint64
	}
	var open []held
	for _, c := range u.cache {
		c.mu.Lock()
		if c.listFD != nil {
			open = append(open, held{c, c.usedSeq})
		}
		c.mu.Unlock()
	}
	if len(open) <= heldListsPerUser {
		return
	}
	sort.Slice(open, func(i, j int) bool { return open[i].seq < open[j].seq })
	for _, h := range open[:len(open)-heldListsPerUser] {
		h.c.invalidateUIDs("evicted")
	}
}

func (c *folderCache) dropFDLocked() {
	if c.listFD != nil {
		_ = c.listFD.Close()
	}
	c.listFD, c.fdIno, c.fdDev = nil, 0, 0
}

// addUID adds one row, but only to a map that is still the list it was loaded
// from: a stale map gains a row and keeps claiming to be whole (#1739).
func (c *folderCache) addUID(base string, uid uint32, guid [16]byte, hasGUID bool, stamp listStamp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uidMap == nil {
		c.uidStamp = listStamp{}
		return
	}
	// A reader may be ranging over the map it was handed: the row goes into
	// a copy, never under its feet (#2184).
	c.copyLentLocked(1)
	c.putLocked(base, uid)
	if hasGUID {
		if c.guidMap == nil {
			c.guidMap = map[string][16]byte{}
		}
		c.guidMap[base] = guid
	}
	c.uidStamp = stamp
}

// storeUIDs keeps m as the list f is open on; the cache owns f from here.
func (c *folderCache) storeUIDs(m map[string]uint32, guids map[string][16]byte, stamp listStamp, f *os.File) {
	c.storeUIDsAs(m, guids, stamp, f, true)
}

// storeUIDsAs is storeUIDs for a caller that keeps m (lend) or drops it.
func (c *folderCache) storeUIDsAs(m map[string]uint32, guids map[string][16]byte, stamp listStamp, f *os.File, lend bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.holdFDLocked(f, stamp)
	c.setUIDsLocked(m, guids, stamp)
	c.uidLent = lend
}

func (c *folderCache) setUIDsLocked(m map[string]uint32, guids map[string][16]byte, stamp listStamp) {
	// The caller hands m on to its own caller.
	c.uidMap, c.guidMap, c.uidStamp, c.uidLent = m, guids, stamp, true
	c.byUID = make(map[uint32]string, len(m))
	c.shared = nil
	for base, uid := range m {
		if _, taken := c.byUID[uid]; taken {
			if c.shared == nil {
				c.shared = map[uint32]int{}
			}
			if c.shared[uid] == 0 {
				c.shared[uid] = 1
			}
			c.shared[uid]++
		}
		c.byUID[uid] = base
	}
}

// listCanTakeRow says the cache is sure the list does not name this file yet.
// Unsure is answered no: a second row for one name is a message with two uids.
func (u *userMailbox) listCanTakeRow(folder, base string) bool {
	st := u.listStampNow(folder)
	if st == (listStamp{}) {
		return false
	}
	c := u.folderCacheFor(folder)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uidMap == nil || !st.same(c.uidStamp) {
		return false
	}
	_, known := c.uidMap[base]
	return !known
}

// cachedUIDOwner names a base other than base that the cached list gives uid;
// taken is false when it names none, or the cache cannot say, and the rewrite
// path checks the file instead.
func (u *userMailbox) cachedUIDOwner(folder string, uid uint32, base string) (string, bool) {
	st := u.listStampNow(folder)
	if st == (listStamp{}) {
		return "", false
	}
	c := u.folderCacheFor(folder)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uidMap == nil || !st.same(c.uidStamp) {
		return "", false
	}
	// From uid -> base, not a walk of the map: one answer per delivery's row
	// was a pass over the folder (#2941).
	return c.ownerLocked(uid, base)
}

// AlignUIDSpace brings the index to the list's UID space before a delivery hands
// out a uid, as the reference syncs the folder before every save. A list the
// index already recorded is not read and nothing is held.
func (u *userMailbox) AlignUIDSpace(idx mailbox.UserIndex, folderID uint64, folder string) (uint32, error) {
	if current, done, err := u.alignedByStamp(idx, folderID, folder); done || err != nil {
		return current, err
	}
	release, err := u.holdList(folder, lockSiteAlignUIDSpace)
	if err != nil {
		return 0, fmt.Errorf("maildir: align uid space: %w", err)
	}
	defer release()
	var current uint32
	err = u.withMailboxLockSite(folder, lockSiteAlignUIDSpace, func() error {
		var aerr error
		current, aerr = u.AlignUIDSpaceHeld(idx, folderID, folder)
		return aerr
	})
	return current, err
}

// AlignUIDSpaceHeld is AlignUIDSpace inside a save section the caller holds.
func (u *userMailbox) AlignUIDSpaceHeld(idx mailbox.UserIndex, folderID uint64, folder string) (uint32, error) {
	current, seed, err := u.alignIndexUIDSpace(idx, folderID, folder)
	if err != nil || seed == 0 {
		return current, err
	}
	return current, u.seedUIDValidityHeld(folder, seed)
}

// alignedByStamp answers the index's UIDVALIDITY when the index recorded the
// list as it is now: the list is not read (#2643).
func (u *userMailbox) alignedByStamp(idx mailbox.UserIndex, folderID uint64, folder string) (uint32, bool, error) {
	a, ok := idx.(mailbox.UIDSpaceAligner)
	if !ok {
		return 0, true, nil
	}
	now, listed := u.uidListStamp(folder)
	st, can := idx.(mailbox.MaildirStamped)
	if !can || !listed || now.UIDListSize == 0 {
		return 0, false, nil
	}
	if was, known := st.MaildirStamp(folderID); !known || !was.SameList(now) {
		return 0, false, nil
	}
	metricListStampAligned.Inc()
	current, _, err := a.AlignUIDSpace(folderID, 0, 0)
	if err != nil {
		return 0, true, fmt.Errorf("maildir: align uid space: %w", err)
	}
	u.agreeList(folder, now)
	return current, true, nil
}

// alignIndexUIDSpace gives the index the list's UID space and answers the index's
// after. A list without one gets the index's: the seed, for the next list write.
// The caller holds the list and the mailbox: the rows the index lacks go in, in
// uid order, before its next uid moves to the list's, as the reference's sync
// does, so a row below the index's next uid without a record is an expunge.
func (u *userMailbox) alignIndexUIDSpace(idx mailbox.UserIndex, folderID uint64, folder string) (current, seed uint32, err error) {
	a, ok := idx.(mailbox.UIDSpaceAligner)
	if !ok {
		return 0, 0, nil
	}
	if current, done, err := u.alignedByStamp(idx, folderID, folder); done || err != nil {
		return current, 0, err
	}
	now, listed := u.uidListStamp(folder)
	uidValidity, nextUID, have := u.UIDSpace(folder)
	current, reset, err := a.AlignUIDSpace(folderID, uidValidity, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("maildir: align uid space: %w", err)
	}
	if reset {
		// Another generation: rows remembered from this one name nothing now.
		u.folderCacheFor(folder).invalidateUIDs("uid-space-reset")
	}
	if err := u.importListRowsHeld(idx, folderID, folder, nextUID); err != nil {
		return 0, 0, err
	}
	if _, _, err := a.AlignUIDSpace(folderID, 0, nextUID); err != nil {
		return 0, 0, fmt.Errorf("maildir: align uid space: %w", err)
	}
	if have {
		if listed {
			u.agreeList(folder, now)
		}
		return current, 0, nil
	}
	return current, current, nil
}

// agreeList remembers the list state the index's UID space agrees with.
func (u *userMailbox) agreeList(folder string, s mailbox.MaildirStamp) {
	c := u.folderCacheFor(folder)
	c.mu.Lock()
	c.listAgreed, c.listAppended = s, mailbox.MaildirStamp{}
	c.mu.Unlock()
}

// appendedFrom records the list after this process's row, when before was
// the state the index agrees with and the row is all that changed.
func (u *userMailbox) appendedFrom(folder string, before, after mailbox.MaildirStamp, row int) {
	c := u.folderCacheFor(folder)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.listAgreed.UIDListSize == 0 || before != c.listAgreed {
		c.listAppended = mailbox.MaildirStamp{}
		return
	}
	if after.UIDListSize != before.UIDListSize+uint32(row) {
		// Another writer's bytes as well: the old stamp stays, and the next
		// save reads the list.
		slog.Warn("maildir: the uid list's size changed unexpectedly after the row was appended",
			"user", u.username, "folder", folder, "before", before.UIDListSize, "after", after.UIDListSize, "row", row)
		c.listAppended = mailbox.MaildirStamp{}
		return
	}
	c.listAgreed, c.listAppended = after, after
}

// AppendedListStamp hands the index the list's stamp after this process's
// row, once, when that row is all that changed (#2643).
func (u *userMailbox) AppendedListStamp(folder string) (mailbox.MaildirStamp, bool) {
	c := u.folderCacheFor(folder)
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.listAppended
	c.listAppended = mailbox.MaildirStamp{}
	return s, s.UIDListSize != 0
}

// seedUIDValidityHeld writes the index's UIDVALIDITY into a list that has
// none; the caller holds the list.
func (u *userMailbox) seedUIDValidityHeld(folder string, v uint32) error {
	if err := u.withUIDListHeld(folder, func(l *uidList) error {
		if l.uidValidity == 0 {
			l.uidValidity = v
		}
		return nil
	}); err != nil {
		return fmt.Errorf("maildir: seed uidvalidity: %w", err)
	}
	return nil
}

// adoptRow adds one written row to the cache under the list's new stamp:
// re-reading the whole list to learn one name is what made a save O(n) (#1840).
func (u *userMailbox) adoptRow(folder, base string, uid uint32, guid [16]byte, hasGUID bool) {
	fi, err := statPath(u.uidListPath(folder))
	if err != nil {
		u.folderCacheFor(folder).invalidateUIDs("own-write")
		return
	}
	u.folderCacheFor(folder).addUID(base, uid, guid, hasGUID, stampOf(fi))
}

// adoptWritten makes the cache the content just written: a map merged into an
// older one loses another session's rows while the stamp says nothing is (#1739).
func (u *userMailbox) adoptWritten(folder string, l *uidList) {
	f, err := openPath(u.uidListPath(folder))
	if err != nil {
		u.folderCacheFor(folder).invalidateUIDs("own-write")
		return
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		u.folderCacheFor(folder).invalidateUIDs("own-write")
		return
	}
	m := make(map[string]uint32, len(l.records))
	guids := make(map[string][16]byte)
	for _, rec := range l.records {
		m[rec.base] = rec.uid
		if rec.hasGUID {
			guids[rec.base] = rec.guid
		}
	}
	c := u.folderCacheFor(folder)
	c.storeUIDs(m, guids, stampOf(fi), f)
	u.touch(c)
	u.boundHeldLists()
}

func (c *folderCache) guidOf(base string) ([16]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.guidMap == nil {
		return [16]byte{}, false
	}
	g, ok := c.guidMap[base]
	return g, ok
}

// dirEntries returns the cached directory listing when the directory has not
// moved, and otherwise records the one the caller read.
func (c *folderCache) dirEntries(mtime time.Time) ([]os.DirEntry, bool) {
	entries, ok, _ := c.dirEntriesWhy(mtime)
	return entries, ok
}

// dirEntriesWhy is dirEntries with the reason a miss happened, which is the
// number that says whether a listing survives between two commands (#1875).
func (c *folderCache) dirEntriesWhy(mtime time.Time) ([]os.DirEntry, bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return nil, false, "no-listing"
	}
	if !mtime.Equal(c.dirMtime) {
		return nil, false, "stale-mtime"
	}
	return c.entries, true, ""
}

// dirSettleWindow is the resolution mtime is kept at.
const dirSettleWindow = time.Second

// settled reports whether a directory's mtime stands for its contents (#1797).
func settled(mtime time.Time) bool { return mailbox.SyncClock().Sub(mtime) >= dirSettleWindow }

func (c *folderCache) storeDirEntries(entries []os.DirEntry, mtime time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries, c.dirMtime = entries, mtime
}

// invalidateDirEntries drops the cached listing and the mtime it was keyed by,
// for a caller that has just learnt it is stale.
func (c *folderCache) invalidateDirEntries(by string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checked {
		metricWindowClosed.WithLabelValues(by).Inc()
	}
	c.checked = false
	c.entries, c.dirMtime = nil, time.Time{}
}

// closeWindow ends the window and keeps the maps: the next read stats the list
// and parses only what was appended since.
func (c *folderCache) closeWindow(by string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checked {
		metricWindowClosed.WithLabelValues(by).Inc()
	}
	c.checked = false
}

// markChecked opens the window a walk earns: until something invalidates the
// folder, a list lookup trusts the map it loaded (as the reference does).
func (c *folderCache) markChecked() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checked = true
}

// invalidateUIDs drops the cached list after a rewrite, so the next read takes
// the file rather than the map it replaced.
func (c *folderCache) invalidateUIDs(by string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checked {
		metricWindowClosed.WithLabelValues(by).Inc()
	}
	c.checked = false
	c.uidMap, c.guidMap, c.byUID, c.shared = nil, nil, nil, nil
	c.dropFDLocked()
}

func (c *folderCache) invalidateDir(by string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checked {
		metricWindowClosed.WithLabelValues(by).Inc()
	}
	c.checked = false
	c.entries = nil
}

// renamedEntry is a cached entry under the name this process just gave it.
type renamedEntry struct {
	os.DirEntry
	name string
}

func (e renamedEntry) Name() string { return e.name }

// renameEntry puts our own rename into the listing and re-keys it: dropping it
// costs a full read of cur/ on the next FETCH (#1875).
func (c *folderCache) renameEntry(from, to string, mtime time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return
	}
	// A fresh slice: dirEntries hands the old one out without this mutex.
	kept := make([]os.DirEntry, 0, len(c.entries)+1)
	var seen bool
	for _, e := range c.entries {
		switch e.Name() {
		case from:
			kept = append(kept, renamedEntry{DirEntry: e, name: to})
			seen = true
		case to:
			// Already there: a rename that lands on a name the listing holds
			// is the same file, not a second one.
		default:
			kept = append(kept, e)
		}
	}
	if !seen {
		c.entries, c.dirMtime = nil, time.Time{}
		return
	}
	c.entries, c.dirMtime = kept, mtime
}

// ownEntry is a name this process wrote, standing in the listing without a
// read. Info stats on demand: a fetch wants the name, only the scan the size.
type ownEntry struct{ dir, name string }

func (e ownEntry) Name() string               { return e.name }
func (e ownEntry) IsDir() bool                { return false }
func (e ownEntry) Type() fs.FileMode          { return 0 }
func (e ownEntry) Info() (fs.FileInfo, error) { return lstatPath(filepath.Join(e.dir, e.name)) }

// addEntry puts a name this process published into the listing and re-keys it:
// closing the window over our own write cost a read of cur/ per save (#1875).
func (c *folderCache) addEntry(dir, name string, mtime time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return
	}
	for _, e := range c.entries {
		if e.Name() == name {
			c.dirMtime = mtime
			return
		}
	}
	// A fresh slice: dirEntries hands the old one out without this mutex.
	kept := make([]os.DirEntry, len(c.entries), len(c.entries)+1)
	copy(kept, c.entries)
	c.entries, c.dirMtime = append(kept, ownEntry{dir: dir, name: name}), mtime
}

// forgetEntry drops one name from the cached listing and re-keys it to mtime.
// Dropping the listing instead costs a full read per removal (#1809).
func (c *folderCache) forgetEntry(name string, mtime time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return
	}
	// A fresh slice: dirEntries hands the old one out, and a reader is walking
	// it without this mutex.
	kept := make([]os.DirEntry, 0, len(c.entries))
	for _, e := range c.entries {
		if e.Name() != name {
			kept = append(kept, e)
		}
	}
	c.entries, c.dirMtime = kept, mtime
}

// userMailbox is a per-session, per-user Maildir storage handle.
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
	aclPlace         mailcrypt.ACLPlace
	b                *Backend
	home             string
	mailPath         string // effective mail storage root; equals home when MailPath is unset
	inboxPath        string // effective INBOX path; equals mailPath when InboxPath is unset
	explicitMailPath bool   // true when MailPath was set by userdb (changes INBOX layout)
	controlDir       string // CONTROL= override root (empty = co-located with home)
	separator        string // IMAP hierarchy separator; converted to "." on disk (maildir++)
	escapeChar       string // storage-name escape char; "" disables escaping
	username         string
	lockUser         string     // lock keys: the user, or a shared store's name
	owner            string     // <process>/<pid>/<user> - passed to yarilo-locks for BUSY diagnostics
	listUTF8         bool       // mirrors Backend.listUTF8
	mu               sync.Mutex // orders this pod's sessions; other processes are excluded at the file
	listHolds        sync.Map   // folder -> goroutine holding its list, kept under test only
	cacheMu          sync.Mutex // guards cache; the scan reaches it holding no mailbox lock
	listUseSeq       atomic.Uint64
	// inSection is non-zero while a reconcile's apply phase holds the folder
	// lock; the filesystem calls made there are counted (#1626).
	inSection  atomic.Int32
	sectionFS  atomic.Int32            // stats made inside the section
	sectionDir atomic.Int32            // directory reads made inside the section
	cache      map[string]*folderCache // keyed by folder name; lazy-initialised
	// pending holds the explicit GUID a save or a move must record, until the
	// uid exists and the record can be written (#1703).
	pending map[string][16]byte
	// received holds a save's INTERNALDATE until AssignUID publishes it (#2175).
	received map[string]time.Time
}

// withMailboxLockSite serialises this pod's own sessions. A second process is
// excluded at the uidlist row and the journal group, not per command (#1840).
func (u *userMailbox) withMailboxLockSite(_, _ string, fn func() error) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return fn()
}

func (u *userMailbox) Init() error {
	if u.explicitMailPath {
		// Explicit mail_path: INBOX is the maildir root; cur/new/tmp go
		// directly under inboxPath.
		for _, sub := range []string{"cur", "new", "tmp"} {
			if err := os.MkdirAll(filepath.Join(u.inboxPath, sub), 0o700); err != nil {
				return fmt.Errorf("maildir/init: %w", err)
			}
		}
	} else {
		// Legacy layout: INBOX is a subdirectory of home.
		for _, sub := range []string{"INBOX/cur", "INBOX/new", "INBOX/tmp"} {
			if err := os.MkdirAll(filepath.Join(u.home, sub), 0o700); err != nil {
				return fmt.Errorf("maildir/init: %w", err)
			}
		}
	}
	return u.adoptFolderNames()
}

// adoptFolderNames brings the folder directories to this deployment's encoding;
// otherwise a folder lists as mojibake, selectable under no name (#1586, #1593).
func (u *userMailbox) adoptFolderNames() error {
	// Maildir++ keeps every folder as a dotted directory beside INBOX, in the
	// mail path.
	root := u.mailPath
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("maildir/adopt names: read %s: %w", root, err)
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), ".") || e.Name() == "." || e.Name() == ".." {
			continue
		}
		want, ok := u.adoptedDirName(e.Name())
		if !ok || want == e.Name() {
			continue
		}
		target := filepath.Join(root, want)
		if _, serr := statPath(target); serr == nil {
			// Two folders must never become one: that is a loss no later step
			// can undo, and a store in that shape needs a person.
			return fmt.Errorf("maildir/adopt names: %s would become %s, which exists", e.Name(), want)
		}
		if rerr := os.Rename(filepath.Join(root, e.Name()), target); rerr != nil {
			return fmt.Errorf("maildir/adopt names: rename %s: %w", e.Name(), rerr)
		}
		slog.Info("maildir: brought a folder name to this deployment's encoding",
			"user", u.username, "from", e.Name(), "to", want, "list_utf8", u.listUTF8)
	}
	return nil
}

// adoptedDirName returns the directory name this deployment would write for a
// maildir++ directory currently named name, and whether it could tell.
func (u *userMailbox) adoptedDirName(name string) (string, bool) {
	// Level by level, and safe rather than lucky: modified base64 is A-Z a-z 0-9
	// '+' ',', so a '.' never falls inside an encoded run.
	levels := strings.Split(strings.TrimPrefix(name, "."), ".")
	changed := false
	for i, level := range levels {
		if level == "" {
			continue
		}
		if isASCIIName(level) && !strings.Contains(level, "&") {
			// The encodings agree on ASCII except "&", the modified-UTF-7
			// escape: a level carrying one differs between them.
			continue
		}
		var want string
		if u.listUTF8 {
			decoded, derr := mboxenc.FromModUTF7(level)
			if derr != nil {
				// Not their encoding, so nothing to bring across. It may be
				// exactly what a user typed.
				return name, false
			}
			want = decoded
		} else {
			// Already theirs if it survives a decode and re-encode unchanged;
			// encoding it again would escape its ampersand and produce the
			// double encoding this exists to remove.
			if decoded, derr := mboxenc.FromModUTF7(level); derr == nil && mboxenc.ToModUTF7(decoded) == level {
				continue
			}
			want = mboxenc.ToModUTF7(level)
		}
		if want != level {
			levels[i] = want
			changed = true
		}
	}
	if !changed {
		return name, true
	}
	return "." + strings.Join(levels, "."), true
}

func isASCIIName(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// Create provisions the cur/new/tmp triplet for a folder under the X lock.
func (u *userMailbox) createOnDisk(folder string) error {
	if err := u.checkName(folder); err != nil {
		return err
	}
	return u.withMailboxLockSite(folder, lockSiteCreate, func() error {
		base := u.folderPath(folder)
		// A uid list an interrupted delete left is not this folder's (#3152).
		if _, err := statPath(base); errors.Is(err, os.ErrNotExist) && folder != "INBOX" {
			if err := u.trashControlDir(folder); err != nil {
				return fmt.Errorf("maildir/create: %w", err)
			}
		}
		for _, sub := range []string{"cur", "new", "tmp"} {
			if err := os.MkdirAll(filepath.Join(base, sub), 0o700); err != nil {
				return fmt.Errorf("maildir/create: %w", err)
			}
		}
		// No UIDVALIDITY of its own: the first alignment seeds the index's, so
		// the folder has one UID space, not two (#2083).
		return u.ensureUIDListLocked(folder, 0)
	})
}

// Delete removes the entire folder tree (cur/new/tmp + uidlist + markers)
// under the X lock.
func (u *userMailbox) deleteOnDisk(folder string) error {
	if err := u.checkName(folder); err != nil {
		return err
	}
	return u.withMailboxLockSite(folder, lockSiteDelete, func() error {
		return u.deleteOnDiskHeld(folder)
	})
}

// deleteOnDiskHeld is deleteOnDisk for a caller holding the folder.
func (u *userMailbox) deleteOnDiskHeld(folder string) error {
	path := u.folderPath(folder)
	// Last check before the removal, on the resolved path: on maildir++
	// INBOX is the mail root, so a folder and an account are one path
	// apart (#1069).
	if err := mailbox.GuardDestructivePath(u.mailPath, path, u.inboxPath); err != nil {
		return err
	}
	// Ours too would be kept as a silly-renamed file on NFS (#3152).
	u.folderCacheFor(folder).invalidateUIDs("deleted")
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		return err
	}
	defer mailbox.EmptyTrash(u.mailPath)
	if err := mailbox.MoveToTrash(u.mailPath, path); err != nil {
		return err
	}
	if err := u.trashControlDir(folder); err != nil {
		slog.Warn("maildir: control directory left after delete", "folder", folder, "err", err)
	}
	return nil
}

// trashControlDir deletes the folder's control directory where it is apart
// from the mail.
func (u *userMailbox) trashControlDir(folder string) error {
	ctl := u.controlFolderPath(folder)
	if u.controlDir == "" || ctl == u.folderPath(folder) {
		return nil
	}
	defer mailbox.EmptyTrash(u.controlDir)
	return mailbox.MoveToTrash(u.controlDir, ctl)
}

// DeleteSection runs fn under the holds a save takes on folder, the list
// and then the folder, with remove deleting it on disk (#2838).
func (u *userMailbox) DeleteSection(folder string, fn func(remove func() error) error) error {
	if err := u.checkName(folder); err != nil {
		return err
	}
	release, err := u.holdList(folder, lockSiteDelete)
	if err != nil {
		return err
	}
	defer release()
	return u.withMailboxLockSite(folder, lockSiteDelete, func() error {
		return fn(func() error { return u.bumpFolders(u.deleteOnDiskHeld(folder)) })
	})
}

// Rename renames a folder on disk, holding the X lock on both names in
// lexicographic order so concurrent Renames cannot deadlock.
func (u *userMailbox) renameOnDisk(oldName, newName string) error {
	if err := u.checkName(oldName); err != nil {
		return err
	}
	if err := u.checkName(newName); err != nil {
		return err
	}
	return u.withTwoMailboxLocks(oldName, newName, lockSiteRename, func() error {
		from, to := u.folderPath(oldName), u.folderPath(newName)
		// Either end landing on the root is the same fault: renaming the root
		// away is as destructive as removing it, and renaming onto it buries
		// the mailbox under a folder.
		if err := mailbox.GuardDestructivePath(u.mailPath, from, u.inboxPath); err != nil {
			return err
		}
		if err := mailbox.GuardDestructivePath(u.mailPath, to, u.inboxPath); err != nil {
			return err
		}
		return os.Rename(from, to)
	})
}

// withTwoMailboxLocks is the one-folder hold: both folders belong to one user,
// and within a pod one mutex orders every session's writes to them (#1840).
func (u *userMailbox) withTwoMailboxLocks(_, _, _ string, fn func() error) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return fn()
}

// driverName labels this driver in the shared timings. It is the baseline the
// packed drivers are compared against, and it reports the wait for a write slot
// like they do -- leaving that out would let them subtract a queue it carries.
const driverName = "maildir"

// Save streams r into tmp/ then renames into cur/. A maildir name carries no
// uid, so the mapping is appended to the uidlist sidecar for later resolution.
func (u *userMailbox) Save(folder string, r io.Reader, uid uint32, _ int64, flags, keywords []string, guid [16]byte) (string, uint32, [16]byte, error) {
	whole := time.Now()
	defer func() { mailboxmetrics.ObserveSave(driverName, time.Since(whole)) }()

	var noGUID [16]byte
	if err := u.checkName(folder); err != nil {
		return "", 0, noGUID, err
	}
	if u.b.writeSem != nil {
		// Waiting for a slot is somebody else's write, not this one's work.
		// Timed on every driver, or the comparison tilts: one of them would
		// subtract the queue from its own cost and the others would not.
		sem := time.Now()
		u.b.writeSem <- struct{}{}
		mailboxmetrics.ObserveSavePart(driverName, "sem", time.Since(sem))
		defer func() { <-u.b.writeSem }()
	}
	folderPath := u.folderPath(folder)
	secs, usecs := mintNameTime()
	basename := fmt.Sprintf("%d.M%dP%d.%s", secs, usecs, u.b.pid, u.b.hostname)

	tmpPath := filepath.Join(folderPath, "tmp", basename)
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, noGUID, fmt.Errorf("maildir: create tmp: %w", mailboxmetrics.ClassifyWrite(driverName, folder, err))
	}
	// Counted before sealing: S= and W= are the plaintext's sizes.
	sc := &sizeCounter{}
	view, err := u.crypt(folder)
	if err != nil {
		f.Close()
		os.Remove(tmpPath)
		return "", 0, noGUID, fmt.Errorf("maildir: folder key: %w", err)
	}
	var serr error
	// The writes are timed, not the reads of r that feed them.
	tw := &mailboxmetrics.TimedWriter{W: f}
	if sb := mailcrypt.SealedOf(r); sb != nil {
		// Sealed for this folder already (a re-wrapped header, §14.5): the
		// plaintext is counted for the sizes and the sealed bytes are kept.
		if _, serr = io.Copy(io.Discard, io.TeeReader(r, sc)); serr == nil {
			if int64(sc.phys) != sb.Size {
				serr = fmt.Errorf("maildir: sealed body of %d bytes for a plaintext of %d", sb.Size, sc.phys)
			} else {
				serr = view.WriteSealed(tw, sb)
			}
		}
	} else {
		serr = view.Seal(tw, io.TeeReader(r, sc))
	}
	tw.Observe(driverName, mailboxmetrics.OpMessageWrite)
	if err := serr; err != nil {
		f.Close()
		os.Remove(tmpPath)
		if errors.Is(err, mailcrypt.ErrPlanted) {
			return "", 0, noGUID, fmt.Errorf("maildir: %w", err)
		}
		return "", 0, noGUID, fmt.Errorf("maildir: write: %w", mailboxmetrics.ClassifyWrite(driverName, folder, err))
	}
	// Before the name, not after: the answer to the client follows this, and a
	// node that loses power in between answered for bytes it does not have.
	if u.b.fsync.SyncsBody() {
		if serr := fsyncFile(f); serr != nil {
			f.Close()          //nolint:errcheck
			os.Remove(tmpPath) //nolint:errcheck
			return "", 0, noGUID, fmt.Errorf("maildir: sync body: %w", mailboxmetrics.ClassifyWrite(driverName, folder, serr))
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(tmpPath)
		return "", 0, noGUID, err
	}

	// Keywords go into the name and the folder's keyword file, so the store
	// describes the message rather than only our index (#1601).
	letters, kerr := u.keywordLetters(folder, keywords)
	if kerr != nil {
		os.Remove(tmpPath) //nolint:errcheck
		return "", 0, noGUID, kerr
	}
	flagStr := encodeFlags(flags) + letters
	// ,S=<phys>,W=<virt> before :2,<flags> so List() reports both sizes
	// without reading the body.
	sized := fmt.Sprintf("%s,S=%d,W=%d", basename, sc.phys, sc.phys+sc.lfNoCR)
	// A message with no flags is delivered under a bare name, which puts it in
	// new/: a file there cannot carry flags (#1959, as the reference does).
	finalName := sized
	if flagStr != "" {
		finalName = sized + ":2," + flagStr
	}

	// Fresh base name, so the derived GUID is unique. A caller-supplied GUID
	// (migration) is pinned with an explicit uidlist override instead.
	effGUID := guidFromBase(finalName)
	override := guid != noGUID && guid != effGUID
	if override {
		effGUID = guid
	}

	if override {
		u.rememberGUID(folder, finalName, effGUID)
	}
	// The body stays in tmp/, which no scan reads; AssignUID moves it into cur/
	// under the hold that gives it its uid and its row (#1736).
	if err := os.Rename(tmpPath, filepath.Join(folderPath, "tmp", finalName)); err != nil {
		os.Remove(tmpPath) //nolint:errcheck
		return "", 0, noGUID, fmt.Errorf("maildir: name the temp: %w", err)
	}
	return finalName, sc.phys + sc.lfNoCR, effGUID, nil
}

// SaveReceived is Save with the INTERNALDATE kept until AssignUID, which dates
// the file in tmp/ just before publishing it (#2175).
func (u *userMailbox) SaveReceived(folder string, r io.Reader, uid uint32, size int64, flags, keywords []string, guid [16]byte, received time.Time) (string, uint32, [16]byte, error) {
	name, vsize, out, err := u.Save(folder, r, uid, size, flags, keywords, guid)
	if err == nil && !received.IsZero() {
		u.rememberReceived(folder, name, received)
	}
	return name, vsize, out, err
}

// Move keeps the base name, so the derived GUID and its EMAILID survive (RFC
// 8474). A collision falls back to a fresh name with an explicit GUID override.
func (u *userMailbox) Move(srcFolder, dstFolder, filename string, guid [16]byte) (string, [16]byte, error) {
	var noGUID [16]byte
	if srcFolder == dstFolder {
		return filename, guidFromBase(filename), nil
	}
	newName := filename
	outGUID := guid
	if outGUID == noGUID {
		outGUID = guidFromBase(filename)
	}
	// The source's alone: the file leaves it, and the destination's name is
	// fresh, which a swap never renames onto.
	release, err := u.sharedCrypt(srcFolder, lockSiteMove)
	if err != nil {
		return "", noGUID, fmt.Errorf("maildir: move: %w", err)
	}
	defer release()
	err = u.withTwoMailboxLocks(srcFolder, dstFolder, lockSiteMove, func() error {
		srcPath, found := u.locate(srcFolder, filename)
		if !found {
			srcPath = filepath.Join(u.folderPath(srcFolder), "cur", filename)
		}
		// Into the destination's tmp/, not its cur/: the file is published by
		// the naming step, under the hold that writes its row (#1736).
		dstDir := filepath.Join(u.folderPath(dstFolder), "tmp")
		curDir := filepath.Join(u.folderPath(dstFolder), "cur")
		dstPath := filepath.Join(dstDir, newName)
		override := outGUID != guidFromBase(newName)
		if _, err := lstatPath(filepath.Join(curDir, newName)); err == nil {
			// Base name taken: mint a fresh one and pin the GUID explicitly.
			oldBase := maildirBase(filename)
			trailer := filename[len(oldBase):] // ":2,<flags>"
			sizeInfo := ""                     // ",S=<phys>,W=<virt>"
			if i := strings.IndexByte(oldBase, ','); i >= 0 {
				sizeInfo = oldBase[i:]
			}
			secs, usecs := mintNameTime()
			newName = fmt.Sprintf("%d.M%dP%d.%s%s%s",
				secs, usecs, u.b.pid, u.b.hostname, sizeInfo, trailer)
			dstPath = filepath.Join(dstDir, newName)
			override = true
		}
		if err := os.Rename(srcPath, dstPath); err != nil {
			return fmt.Errorf("maildir: move rename: %w", err)
		}
		u.folderCacheFor(srcFolder).invalidateDir("own-write")
		u.folderCacheFor(dstFolder).invalidateDir("own-write")
		if override {
			u.rememberGUID(dstFolder, newName, outGUID)
		}
		return nil
	})
	if err != nil {
		return "", noGUID, err
	}
	return newName, outGUID, nil
}

// appendUIDListLocked records one uid against one name. Caller holds the save
// section: the list, then the mailbox (#2184). fresh says no list has seen the
// name, so the row goes at the end without the list read to prove it (#2640).
func (u *userMailbox) appendUIDListLocked(folder string, uid uint32, filename string, fresh, guidOverride bool, guid [16]byte) error {
	// The list maps a uid to a name, and a zero maps nothing (#1703).
	if uid == 0 {
		return fmt.Errorf("maildir/uidlist: refusing a record with no uid for %q", filename)
	}
	base := maildirBase(filename)
	rec := uidRecord{uid: uid, base: base, guid: guid, hasGUID: guidOverride}
	if !nameCarriesSizes(base) {
		// Measured from the file, never copied from another record: a number
		// carried over could be the zero that was never measured (#1701).
		sizePath, found := u.locate(folder, filename)
		if !found {
			sizePath = filepath.Join(u.folderPath(folder), "cur", filename)
		}
		psize, vsize, merr := measureSizes(u.cryptRead(folder), sizePath)
		if merr == nil {
			rec.psize, rec.vsize, rec.hasSizes = psize, vsize, true
		}
	}
	if owner, taken := u.cachedUIDOwner(folder, uid, base); taken {
		return fmt.Errorf("maildir/uidlist: uid %d already names %s: %w", uid, owner, mailbox.ErrUIDInUse)
	}
	// The ordinary case is a name the list has never seen: one line at the end
	// of the file, held for that write alone (#1840).
	cached := u.listCanTakeRow(folder, base)
	if fresh || cached {
		appended, aerr := u.appendUIDRowHeld(folder, rec)
		if aerr != nil {
			return aerr
		}
		if appended {
			if cached {
				u.adoptRow(folder, base, uid, guid, guidOverride)
			} else {
				// A cache that did not hold the list before the row cannot be
				// made current by adding it: another writer's rows are missing.
				u.folderCacheFor(folder).invalidateUIDs("own-write")
			}
			return nil
		}
	}
	var written *uidList
	beforeRows, beforeMod, beforeSize := 0, int64(0), int64(0)
	err := u.withUIDListHeld(folder, func(l *uidList) error {
		beforeRows = len(l.records)
		if listDebug() {
			beforeMod, beforeSize = u.listStat(folder)
		}
		for _, r := range l.records {
			if r.uid == uid && r.base != base {
				return fmt.Errorf("maildir/uidlist: uid %d already names %s: %w", uid, r.base, mailbox.ErrUIDInUse)
			}
		}
		replaced := false
		for i := range l.records {
			if l.records[i].base == base {
				l.records[i], replaced = rec, true
				break
			}
		}
		if !replaced {
			l.records = append(l.records, rec)
		}
		written = l
		return nil
	})
	if err != nil {
		return err
	}
	u.debugListWrite("assign", folder, []uint32{uid}, base, beforeRows, beforeMod, beforeSize)
	u.adoptWritten(folder, written)
	return nil
}

// reportTornUIDList says what a torn list costs: the records past the bad line
// are gone, and the next reconcile gives those files fresh uids from the header.
func (u *userMailbox) reportTornUIDList(folder, path string, l *uidList) {
	slog.Error("maildir: the uidlist ends in a line no rule explains; what follows it is lost",
		"user", u.username, "folder", folder, "file", path, "records_kept", len(l.records))
}

// sizeCounter records bytes written and the count of lone LFs (not preceded by
// CR, which would gain a CR under CRLF normalisation).
type sizeCounter struct {
	phys   uint32
	lfNoCR uint32
	prevCR bool
}

func (c *sizeCounter) Write(p []byte) (int, error) {
	for _, b := range p {
		c.phys++
		if b == '\n' && !c.prevCR {
			c.lfNoCR++
		}
		c.prevCR = b == '\r'
	}
	return len(p), nil
}

func (u *userMailbox) Fetch(folder, filename string, _ bool) (io.ReadCloser, error) {
	p, ok := u.locate(folder, filename)
	if !ok {
		p = filepath.Join(u.folderPath(folder), "cur", filename) // for the error's sake
	}
	f, err := openPath(p)
	if err != nil {
		return nil, fmt.Errorf("maildir: fetch %s: %w", filename, err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("maildir: fetch %s: %w", filename, err)
	}
	view, err := u.crypt(folder)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("maildir: fetch %s: folder key: %w", filename, err)
	}
	o, err := view.Open(fileBody{File: f, size: st.Size()}, f)
	if err != nil {
		return nil, fmt.Errorf("maildir: fetch %s: %w", filename, err)
	}
	// RFC822.SIZE is the virtual size, every bare LF counted as CRLF. A name
	// whose two sizes agree says the body is CRLF already: it is served as it
	// lies, with random access. Otherwise, or when the name carries no sizes,
	// the body is served through crlf.New and offsets count the stream that
	// goes on the wire (#2581).
	if size, vsize, ok := sizesFromName(filename); ok && size == vsize {
		return o, nil
	}
	return crlfBody{Reader: crlf.New(o), Closer: o}, nil
}

// crlfBody is a body served with CRLF line ends; it has no random access, as
// its offsets are not the file's.
type crlfBody struct {
	io.Reader
	io.Closer
}

// fileBody is an open message file as a mailcrypt.Body.
type fileBody struct {
	*os.File
	size int64
}

func (f fileBody) Size() int64 { return f.size }

// plainSize is the plaintext length of a file whose name carries no S=. One
// that cannot be told (no key) is 0, unknown, never the ciphertext's length:
// a later RecordSize asks again and fails loudly.
func (u *userMailbox) plainSize(path string, size int64) uint32 {
	n, err := u.b.crypt.PlainFileSize(path, size)
	if err != nil {
		u.b.crypt.FailedSize(err)
		slog.Error("maildir: plaintext size unknown, listed as 0", "path", path, "err", err)
		return 0
	}
	return uint32(n)
}

// Remove unlinks one message. A name that is not there is not "already gone":
// the listing is re-read and the file taken under the name it wears (#1797).
func (u *userMailbox) Remove(folder, filename string) error {
	release, err := u.sharedCrypt(folder, lockSiteRemove)
	if err != nil {
		return fmt.Errorf("maildir: remove %s: %w", filename, err)
	}
	defer release()
	return u.removeFile(folder, filename, false)
}

// removeFile unlinks and then updates the cached listing. held says the folder
// lock is ours: only then may the listing be re-keyed instead of dropped.
func (u *userMailbox) removeFile(folder, filename string, held bool) error {
	dir := filepath.Join(u.folderPath(folder), "cur")
	target := filepath.Join(dir, filename)
	// Removed from where it is, not from where it usually is: a delivery still
	// in new/ would otherwise survive its own expunge (#1959).
	if p, ok := u.locate(folder, filename); ok {
		target = p
		dir = filepath.Dir(p)
	}
	err := os.Remove(target)
	curDir := filepath.Join(u.folderPath(folder), "cur")
	switch {
	case err == nil:
		// The listing cache is cur/'s: a file taken out of new/ was never in
		// it, so re-keying it by new/'s mtime would drop it for nothing.
		if dir == curDir {
			u.afterRemoved(folder, dir, filename, held)
		}
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	// The removal's own lookup: named apart from a FETCH's, because a folder
	// where removals dominate is a different picture (#1875).
	u.folderCacheFor(folder).invalidateDirEntries("expunge")
	metricDirRead.WithLabelValues("remove").Inc()
	current, _, cerr := u.currentName(folder, maildirBase(filename))
	if cerr != nil || current == filename {
		u.reportRemoveMiss(folder, filename, current, cerr)
		return nil
	}
	if err := os.Remove(filepath.Join(dir, current)); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		u.reportRemoveMiss(folder, filename, current, nil)
		return nil
	}
	u.afterRemoved(folder, dir, current, held)
	return nil
}

// afterRemoved updates the cached listing after this process unlinked a file.
// Only a holder may keep it (#1809).
func (u *userMailbox) afterRemoved(folder, dir, filename string, held bool) {
	if !held {
		u.folderCacheFor(folder).invalidateDir("expunge")
		return
	}
	fi, err := statPath(dir)
	if err != nil {
		u.folderCacheFor(folder).invalidateDirEntries("expunge")
		return
	}
	u.folderCacheFor(folder).forgetEntry(filename, fi.ModTime())
}

// reportRemoveMiss names what the counter counted: a number with no line names
// nobody, and this counter is how #1797 is read.
func (u *userMailbox) reportRemoveMiss(folder, asked, shown string, err error) {
	metricRemoveMiss.Inc()
	slog.Warn("maildir: a removal found no file under either name",
		"user", u.username, "folder", folder, "asked", asked, "listed", shown, "err", err)
}

func (u *userMailbox) List(folder string) ([]*mailbox.MessageMeta, error) {
	dir := filepath.Join(u.folderPath(folder), "cur")

	dirFi, statErr := statPath(dir)
	if errors.Is(statErr, os.ErrNotExist) {
		return nil, nil
	}
	if statErr != nil {
		return nil, statErr
	}

	// A pass that decides the truth reads the directory itself: the cached
	// listing names a message, it does not say what is on disk (as the reference does).
	c := u.folderCacheFor(folder)
	metricDirRead.WithLabelValues("scan").Inc()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	c.storeDirEntries(entries, dirFi.ModTime())

	uidMap, err := u.readUIDList(folder)
	if err != nil {
		return nil, err
	}
	kwNames := u.keywordNames(folder)

	var msgs []*mailbox.MessageMeta
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		flags, keywords := decodeFlagsWith(name, kwNames)
		phys, virt, hasPhys, _ := parseSizeInfo(name)
		var sz uint32
		switch {
		case hasPhys:
			sz = phys
		default:
			if info, _ := e.Info(); info != nil {
				sz = u.plainSize(filepath.Join(dir, name), info.Size())
			}
		}
		uid := uidMap[maildirBase(name)]
		msgs = append(msgs, &mailbox.MessageMeta{
			UID:      uid,
			Flags:    flags,
			Keywords: keywords,
			Size:     sz,
			VSize:    virt,
			GUID:     u.guidFor(folder, name),
		})
	}
	sort.Slice(msgs, func(i, j int) bool {
		return msgs[i].UID < msgs[j].UID
	})
	return msgs, nil
}

func (u *userMailbox) FolderExists(folder string) (bool, error) {
	_, err := statPath(u.folderPath(folder))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (u *userMailbox) walkFolders() ([]mailbox.FolderEntry, error) {
	entries, err := os.ReadDir(u.mailPath)
	if err != nil {
		return nil, err
	}
	// maildir++ is flat: every ".<name>" dir is selectable and hierarchy lives
	// in the dotted name, so there are no \NoSelect containers.
	folders := []mailbox.FolderEntry{{Name: "INBOX", Selectable: true}}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "INBOX" {
			continue
		}
		if !strings.HasPrefix(name, ".") {
			continue
		}
		disk := strings.TrimPrefix(name, ".")
		logical := disk
		if !u.listUTF8 {
			decoded, decErr := fromModUTF7(disk)
			if decErr != nil {
				continue // skip malformed names silently
			}
			logical = decoded
		}
		// maildir++ is flat with "." per level; map it back to the namespace
		// separator. Under escaping a literal "." is not a level but an escape,
		// decoded after the split.
		if u.escapeChar != "" {
			parts := strings.Split(logical, ".")
			for i, p := range parts {
				parts[i] = mailbox.UnescapeStorageName(p, u.escapeChar)
			}
			logical = strings.Join(parts, u.separator)
		} else if u.separator != "." {
			logical = strings.ReplaceAll(logical, ".", u.separator)
		}
		folders = append(folders, mailbox.FolderEntry{Name: logical, Selectable: true})
	}
	return folders, nil
}

// Scan walks cur/ + new/ and returns one ScanRecord per message, reading flags
// and size from the name and the date from the mtime. GUID stays zero -- a
// maildir name carries none, so a rebuild must keep the index's.
func (u *userMailbox) Scan(folder string) ([]mailbox.ScanRecord, error) {
	if u.inSection.Load() > 0 {
		u.sectionDir.Add(1) // a walk under the lock is what #1626 took apart
	}
	// Warm the uidlist cache so explicit GUID overrides win over the derived
	// value; a missing uidlist just leaves every GUID name-derived.
	_, _ = u.refreshUIDList(folder)
	out := make([]mailbox.ScanRecord, 0, 128)
	kwNames := u.keywordNames(folder)
	cache := u.folderCacheFor(folder)
	kept := make(map[string]scanFacts, 128)
	for _, sub := range []string{"cur", "new"} {
		dir := filepath.Join(u.folderPath(folder), sub)
		// The mtime before the read, so the listing is never keyed to a moment
		// later than its own contents.
		var mtime time.Time
		if fi, serr := statPath(dir); serr == nil {
			mtime = fi.ModTime()
		}
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("maildir/scan: read %s: %w", dir, err)
		}
		// A name that moved inside the tick the key cannot resolve is answered
		// by the re-sync a miss earns, at both consumers (#1987, #1797).
		if sub == "cur" && !mtime.IsZero() {
			cache.storeDirEntries(entries, mtime)
		}
		// Sized once from the listing: grown by doubling, the records and the
		// facts were allocated about twice over on a large folder (#2661).
		out = slices.Grow(out, len(entries))
		if len(kept) == 0 {
			kept = make(map[string]scanFacts, len(entries))
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			facts, known := cache.scanFactsFor(name)
			if !known {
				scanStats.Add(1)
				phys, virt, hasPhys, _ := parseSizeInfo(name)
				info, statErr := e.Info()
				switch {
				case hasPhys:
					facts.size = phys
				case statErr == nil:
					facts.size = u.plainSize(filepath.Join(dir, name), info.Size())
				}
				facts.vsize = virt
				if virt == 0 {
					// A name with no W= says nothing about the RFC822 form, and
					// the index keeps one number: measured here, or the byte
					// count stands as the message's size for ever (#1962).
					if _, measured, merr := measureSizes(u.cryptRead(folder), filepath.Join(dir, name)); merr == nil {
						facts.vsize = measured
					}
				}
				if statErr == nil {
					facts.date = info.ModTime()
				}
			}
			kept[name] = facts
			// Derived every walk: the keyword file and the list's overrides
			// change without renaming anything.
			flags, keywords, unnamed := decodeFlagsKnown(name, kwNames)
			out = append(out, mailbox.ScanRecord{
				Filename:           name,
				Size:               facts.size,
				VSize:              facts.vsize,
				InternalDate:       facts.date,
				Flags:              flags,
				Keywords:           keywords,
				KeywordsIncomplete: unnamed,
				GUID:               u.guidFor(folder, name),
			})
		}
	}
	cache.keepScanned(kept)
	return out, nil
}

// scanNamed builds the records for named files in cur/, without reading the
// directory: an arrivals-only pass already knows which names it moved, and
// walking cur/ to find them is the cost this pass exists to avoid (#1875).
func (u *userMailbox) scanNamed(folder string, names []string) []mailbox.ScanRecord {
	if len(names) == 0 {
		return nil
	}
	_, _ = u.refreshUIDList(folder)
	kwNames := u.keywordNames(folder)
	curDir := filepath.Join(u.folderPath(folder), "cur")
	out := make([]mailbox.ScanRecord, 0, len(names))
	for _, name := range names {
		if rec, ok := u.scanFile(folder, filepath.Join(curDir, name), name, kwNames); ok {
			out = append(out, rec)
		}
	}
	return out
}

// scanFile builds the record for one message file at path, named name; false
// when it is gone.
func (u *userMailbox) scanFile(folder, path, name string, kwNames map[byte]string) (mailbox.ScanRecord, bool) {
	info, err := statPath(path)
	if err != nil {
		return mailbox.ScanRecord{}, false
	}
	phys, virt, hasPhys, _ := parseSizeInfo(name)
	size := phys
	if !hasPhys {
		size = u.plainSize(path, info.Size())
	}
	if virt == 0 {
		// As in Scan: a name with no W= says nothing about the RFC822 form,
		// and the index keeps one number for both (#1962).
		if _, measured, merr := measureSizes(u.cryptRead(folder), path); merr == nil {
			virt = measured
		}
	}
	flags, keywords, unnamed := decodeFlagsKnown(name, kwNames)
	return mailbox.ScanRecord{
		Filename:           name,
		Size:               size,
		VSize:              virt,
		InternalDate:       info.ModTime(),
		Flags:              append([]string(nil), flags...),
		Keywords:           append([]string(nil), keywords...),
		KeywordsIncomplete: unnamed,
		GUID:               u.guidFor(folder, name),
	}, true
}

// Close lets go of the list descriptors the folder caches hold.
func (u *userMailbox) Close() error {
	u.cacheMu.Lock()
	defer u.cacheMu.Unlock()
	for _, c := range u.cache {
		c.mu.Lock()
		c.uidMap, c.guidMap, c.byUID, c.shared, c.checked = nil, nil, nil, nil, false
		c.dropFDLocked()
		c.mu.Unlock()
	}
	return nil
}

// ProactiveScan says the store changes out of band -- an MDA into new/, another
// MUA renaming for flags -- so opening a folder must scan. The dbox drivers say
// no, and maildir_sync_on_select says whether this deployment wants it.
func (u *userMailbox) ProactiveScan() bool { return u.b.proactiveScan }

// guidFor returns the message GUID for a stored file: the explicit uidlist
// override when one exists, else the name-derived value. Never zero.
func (u *userMailbox) guidFor(folder, filename string) [16]byte {
	if g, ok := u.folderCacheFor(folder).guidOf(maildirBase(filename)); ok {
		return g
	}
	return guidFromBase(filename)
}

// maildirBase returns everything before the ":" info separator - the stable
// identity of a maildir filename. A flag change renames only the ":2,<flags>"
// trailer, so names sharing a base are the same message and keep the same UID.
func maildirBase(name string) string {
	if i := strings.IndexByte(name, ':'); i >= 0 {
		return name[:i]
	}
	return name
}

// guidFromBase derives the GUID from the base name, which is never rewritten: a
// flag change touches the trailer and Move keeps it, so EMAILID survives both.
func guidFromBase(filename string) [16]byte {
	// Through a buffer on the stack: the conversion of a name this long
	// allocates once per file of every walk (#2661).
	var buf [256]byte
	sum := sha256.Sum256(append(buf[:0], maildirBase(filename)...))
	var g [16]byte
	copy(g[:], sum[:16])
	return g
}

// moveNewToCurLocked moves every file from new/ into cur/, appending the ":2,"
// info marker for a message with no flags. The MDA delivers into new/; the rest
// of the driver (Fetch, Remove, List) only looks in cur/. Caller holds the lock.
func (u *userMailbox) moveNewToCurLocked(folder string) ([]string, error) {
	base := u.folderPath(folder)
	newDir := filepath.Join(base, "new")
	curDir := filepath.Join(base, "cur")
	entries, err := os.ReadDir(newDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("maildir/sync: read new: %w", err)
	}
	var moved []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		curName := name
		if !strings.ContainsRune(name, ':') {
			curName = name + ":2,"
		}
		if err := os.Rename(filepath.Join(newDir, name), filepath.Join(curDir, curName)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // moved by a concurrent sync
			}
			return nil, fmt.Errorf("maildir/sync: move new->cur %s: %w", name, err)
		}
		moved = append(moved, curName)
	}
	return moved, nil
}

// ReconcileIndex brings idx into agreement with the maildir, matching by base
// name so a flag rename keeps its UID. An unchanged name is left alone: the
// index is authoritative for flags this server set.
var _ mailbox.HeldScanner = (*userMailbox)(nil)

func (u *userMailbox) ReconcileIndex(box mailbox.Box, idx mailbox.UserIndex, folder *mailbox.Folder) (mailbox.SyncStats, error) {
	return u.reconcile(idx, folder, false)
}

// ReconcileArrivals reads new/ alone and judges no absence, as the reference's
// partial sync does when cur/ has not moved.
func (u *userMailbox) ReconcileArrivals(box mailbox.Box, idx mailbox.UserIndex, folder *mailbox.Folder) (mailbox.SyncStats, error) {
	return u.reconcile(idx, folder, true)
}

func (u *userMailbox) reconcile(idx mailbox.UserIndex, folder *mailbox.Folder, arrivalsOnly bool) (mailbox.SyncStats, error) {
	st, racing, err := u.reconcileOnce(idx, folder, arrivalsOnly, nil)
	if err != nil || len(racing) == 0 {
		return st, err
	}
	// A listed file with no record under its uid is decided by a second, whole
	// pass in the same call, as the reference's sync runs again: no session has
	// to come back for it, and an arrivals pass would not see the file (#2663).
	again, _, err := u.reconcileOnce(idx, folder, false, racing)
	st.Imported += again.Imported
	st.Expunged += again.Expunged
	st.Updated += again.Updated
	st.Relinked += again.Relinked
	st.Deferred = again.Deferred
	st.Changed = st.Changed || again.Changed
	return st, err
}

// reconcileOnce is one pass; wasRacing is what the pass before it in the same
// call left waiting, and it returns what this one left.
func (u *userMailbox) reconcileOnce(idx mailbox.UserIndex, folder *mailbox.Folder, arrivalsOnly bool, wasRacing map[string]uint32) (mailbox.SyncStats, map[string]uint32, error) {
	var st mailbox.SyncStats
	nowRacing := map[string]uint32{}
	// The pass reads the list against its file: a window left open since the
	// last pass hides the rows other processes wrote meanwhile (#2181).
	u.folderCacheFor(folder.Name).closeWindow("reconcile")
	// A full walk earns the window; so does a uid list the index was built
	// from, by one stat (#1875, as the reference does).
	// The directories as the walk found them, recorded only when it finished:
	// a stamp after a failed walk would call the folder settled (#2661).
	var walkDirs mailbox.DirTimes
	var walkStart time.Time
	walked := false
	if !arrivalsOnly {
		defer u.folderCacheFor(folder.Name).markChecked()
		defer func() {
			if walked {
				u.stampFolder(idx, folder, walkDirs, walkStart)
			}
		}()
	} else {
		// At the end, as the full pass does: a window opened before the pass
		// runs is one the pass itself closes.
		defer u.windowFromStamp(idx, folder)
	}
	// The move precedes the scan because it renames, and is asked about before
	// the lock: one acquisition taken to find an empty new/ is paid on every
	// poll (#1630).
	movedNew := u.hasNewMail(folder.Name)
	if movePhaseProbe != nil {
		movePhaseProbe(movedNew)
	}
	var arrivals []string
	var beforeMove mailbox.DirTimes
	if movedNew {
		beforeMove = u.DirTimes(folder.Name)
	}
	if movedNew {
		// Shared: the swap looks names up in new/ as well, where delivered and
		// never opened mail lies.
		release, cerr := u.sharedCrypt(folder.Name, lockSiteReconcileMove)
		if cerr != nil {
			return st, nil, cerr
		}
		err := u.withMailboxLockSite(folder.Name, lockSiteReconcileMove, func() error {
			var merr error
			arrivals, merr = u.moveNewToCurLocked(folder.Name)
			return merr
		})
		release()
		if err != nil {
			return st, nowRacing, err
		}
		if arrivalsOnly {
			u.carryDirTimes(idx, folder.ID, folder.Name, beforeMove)
		}
	}
	if !arrivalsOnly {
		walkStart, walkDirs = mailbox.SyncClock(), u.DirTimes(folder.Name)
	}

	// The walk, holding nothing. A flag change renames only the part after
	// ":2,", and everything here is keyed by the base name -- so the scan is
	// sound about which messages exist and unsound about the flags they carry.
	//
	// Unless this pass is an arrivals-only one: then the names that moved are
	// what it reads, and cur/ is not walked at all (#1875).
	var scanned []mailbox.ScanRecord
	var err error
	if arrivalsOnly {
		scanned = u.scanNamed(folder.Name, arrivals)
	} else {
		scanned, err = u.Scan(folder.Name)
	}
	if err != nil {
		return st, nil, fmt.Errorf("maildir/sync: scan: %w", err)
	}
	if afterScan != nil {
		afterScan()
	}

	// Nothing to apply, no lock at all: fifty sessions polling one folder took
	// it to find the first had done the work (#1630). A stale answer errs
	// toward taking the lock, and the section re-reads before writing.
	if arrivalsOnly && len(scanned) == 0 {
		// Nothing arrived, and absence is not this pass's business: the whole
		// cost was one readdir of an empty new/ (#1952).
		metricPartialEmpty.Inc()
		return st, nil, nil
	}
	if !arrivalsOnly && u.reconcileIsClean(idx, folder, scanned) {
		walked = true
		return st, nil, nil
	}

	// The list for the whole apply, taken before the mailbox: another process's
	// reconcile or save cannot write it in between, and every path takes the
	// two in this order (#2184).
	releaseList, err := u.holdList(folder.Name, lockSiteReconcileApply)
	if err != nil {
		return st, nowRacing, err
	}
	defer releaseList()
	err = u.withMailboxLockSite(folder.Name, lockSiteReconcileApply, func() (rerr error) {
		u.inSection.Add(1)
		defer u.inSection.Add(-1)
		if !arrivalsOnly {
			if err := u.setAsideBrokenList(folder.Name); err != nil {
				return err
			}
		}
		// The list's UID space before any uid is read or handed out (#2083); the
		// seed rides on the list write this pass makes, not a hold of its own.
		_, seed, err := u.alignIndexUIDSpace(idx, folder.ID, folder.Name)
		if err != nil {
			return err
		}
		defer func() {
			if seed != 0 && rerr == nil {
				rerr = u.seedUIDValidityHeld(folder.Name, seed)
			}
		}()
		defer func() {
			if sectionProbe != nil {
				sectionProbe(int(u.sectionDir.Load()), int(u.sectionFS.Load()))
			}
		}()
		var recorded []listEntry
		var pending []pendingImport
		// An allocated uid whose record never lands is released, so the
		// index stops holding it open.
		defer func() {
			for _, p := range pending {
				if !p.done {
					mailbox.ReleaseUID(idx, folder.ID, p.meta.UID)
				}
			}
		}()
		var reissue map[string]struct{}
		// The scan read the keyword file and the directory at two moments: a
		// flag write between them gave it current names decoded with an older
		// table. A writer adds letters and renames only under the list, held
		// here, so a name still on disk means what the table says now (#2957).
		u.redecodeHeld(folder.Name, scanned, lockSiteReconcileApply)
		onDisk := make(map[string]*mailbox.ScanRecord, len(scanned))
		for i := range scanned {
			if scanned[i].Filename != "" {
				onDisk[maildirBase(scanned[i].Filename)] = &scanned[i]
			}
		}

		// The view first, then the decision: "this folder does not hold the
		// file" must mean the folder, not this process's last read (#1739).
		if r, ok := idx.(mailbox.FolderRefresher); ok {
			if rerr := r.RefreshFolder(folder.ID); rerr != nil {
				return fmt.Errorf("maildir/sync: refresh: %w", rerr)
			}
		}
		// A pass that takes in arrivals asks the index about them alone; one
		// that judges the folder reads every record (#2941).
		var existing []*mailbox.MessageMeta
		var uidToBase map[uint32]string
		var listFrom listRead
		var ownUID map[string]string
		tracked := map[string]struct{}{}
		if arrivalsOnly {
			if ownUID, err = u.claimArrivals(idx, folder, onDisk, tracked); err != nil {
				return err
			}
		} else {
			if existing, err = idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}}); err != nil {
				return fmt.Errorf("maildir/sync: get messages: %w", err)
			}
			if afterRecordsRead != nil {
				afterRecordsRead()
			}
			// The list says which base a uid holds; the record itself no
			// longer carries a name (#1700).
			if uidToBase, listFrom, err = u.basesByUIDFrom(folder.Name); err != nil {
				return err
			}
			tracked = make(map[string]struct{}, len(existing))
		}
		// Read once, and only when a record's base is missing from the scan:
		// the old name a flag change left behind proves nothing (#2176).
		var basesNow map[string]struct{}
		basesRead, basesOK := false, false
		var vanishedBases map[string]struct{}
		var restamp map[uint32][16]byte
		var relink []listEntry
		var zeroGUID [16]byte
		// Once for the pass: an unlisted record is looked up by identity, and
		// a scan of the whole map per record is quadratic on a big folder.
		baseByGUID := make(map[[16]byte]string, len(onDisk))
		for base, rec := range onDisk {
			if rec.GUID != zeroGUID {
				baseByGUID[rec.GUID] = base
			}
		}
		// One transaction for the pass: a write per message was a journal
		// append per message, five per STORE under concurrent writers (#714).
		var tx mailbox.IndexTx
		queue := func() (mailbox.IndexTx, error) {
			if tx == nil {
				t, err := idx.Begin(folder.ID)
				if err != nil {
					return nil, fmt.Errorf("maildir/sync: begin: %w", err)
				}
				tx = t
			}
			return tx, nil
		}
		for _, m := range existing {
			base, known := uidToBase[m.UID]
			if !known {
				// The row is what was lost, so write it back: importing the
				// file instead left the message there twice (#1785).
				if b, found := unlistedBase(m, baseByGUID, tracked); found {
					relink = append(relink, listEntry{uid: m.UID, filename: onDisk[b].Filename})
					tracked[b] = struct{}{}
					slog.Info("maildir: the list stopped naming this record, and its own message is on disk; the row is written back",
						"user", u.username, "folder", folder.Name, "uid", m.UID, "base", b, "modseq", m.ModSeq,
						"list_from", listFrom.from, "list_ino", listFrom.stamp.inode(), "list_size", listFrom.stamp.size,
						"list_mtime", listFrom.stamp.mtime.UnixNano())
					continue
				}
				reportUnlisted(u.username, folder.Name, m.UID)
				continue
			}
			rec, ok := onDisk[base]
			if !ok {
				// Absent from an unlocked scan, so confirmed before the record
				// is dropped.
				if !basesRead {
					basesNow, basesOK = u.basesOnDisk(folder.Name)
					basesRead = true
				}
				if _, here := basesNow[base]; here || !basesOK {
					continue
				}
				// Vanished out of band → expunge (QRESYNC tombstone).
				t, err := queue()
				if err != nil {
					return err
				}
				t.Expunge(m.UID)
				// The row goes with the record: left behind, it hands the
				// tombstoned uid back to the file if it ever returns (#2176).
				if vanishedBases == nil {
					vanishedBases = make(map[string]struct{}, 4)
				}
				vanishedBases[base] = struct{}{}
				st.Expunged++
				continue
			}
			if _, dup := tracked[base]; dup {
				// Another record already owns this message. GetMessages is
				// UID-ordered, so the lowest UID is the keeper and the rest go:
				// left in place, expunging one would unlink the shared body.
				t, err := queue()
				if err != nil {
					return err
				}
				t.Expunge(m.UID)
				st.Expunged++
				continue
			}
			tracked[base] = struct{}{}
			if m.GUID == zeroGUID && rec.GUID != zeroGUID {
				// Regardless of the backfill marker: a record imported into a
				// complete folder is invisible to it, and would have no EMAILID.
				if restamp == nil {
					restamp = make(map[uint32][16]byte, 4)
				}
				restamp[m.UID] = rec.GUID
			}
			keywords := rec.Keywords
			if rec.KeywordsIncomplete {
				// A letter nothing names says the message has a keyword, not
				// which: the record's own keywords stand (#2957).
				keywords = m.Keywords
			}
			if !sameFlags(rec.Flags, m.Flags) || !sameFlags(keywords, m.Keywords) {
				// The name carries the flags and is the truth, except where a
				// failed rename marked the record's own flags dirty (#1700).
				if m.FlagsDirty {
					continue
				}
				if !u.stillOnDisk(folder.Name, rec.Filename) {
					continue
				}
				t, err := queue()
				if err != nil {
					return err
				}
				if rec.KeywordsIncomplete {
					// The kept set is the one this pass read: a change the index
					// took since then is not undone with it.
					t.Expect(m.UID, m.ModSeq)
				}
				t.UpdateFlags(m.UID, mailbox.FlagsUpdate{Flags: rec.Flags, Keywords: keywords})
				st.Updated++
			}
		}

		if tx != nil {
			_, err := tx.Commit()
			tx.Rollback()
			if err != nil {
				return fmt.Errorf("maildir/sync: commit: %w", err)
			}
		}
		if len(vanishedBases) > 0 {
			if err := u.dropRowsHeld(folder.Name, vanishedBases); err != nil {
				return err
			}
		}
		if len(relink) > 0 {
			if _, err := u.recordUIDsHeld(folder.Name, relink, seed); err != nil {
				return err
			}
			seed = 0
			st.Relinked += len(relink)
		}
		for i := range scanned {
			rec := &scanned[i]
			if rec.Filename == "" {
				continue
			}
			base := maildirBase(rec.Filename)
			if _, ok := tracked[base]; ok {
				continue
			}
			// Still on disk: the scan was unlocked, and a record for a message
			// since expunged serves a uid whose body cannot be read. A file in
			// new/ counts now that readers reach it (#1959).
			if !u.bodyReadable(folder.Name, rec.Filename) {
				continue
			}
			// Claim the base before appending: a scan that reports one message
			// twice (the same base left in both new/ and cur/) would otherwise
			// get two records, and expunging either would delete the shared file.
			tracked[base] = struct{}{}
			m := &mailbox.MessageMeta{
				Size:         rec.Size,
				VSize:        rec.VSize,
				InternalDate: rec.InternalDate,
				Flags:        rec.Flags,
				Keywords:     rec.Keywords,
				GUID:         rec.GUID,
			}
			// An arrival whose list uid is not shown to be its own takes a new
			// one, its row with it: tracked by the uid alone it was hidden behind
			// another message, appended there it was refused (#2941).
			if why, own := ownUID[base]; own {
				metricArrivalOwnUID.WithLabelValues(why).Inc()
				slog.Debug("maildir: an arrival's list uid is not shown to be its own; it takes a new uid",
					"user", u.username, "folder", folder.Name, "file", rec.Filename, "reason", why)
				if reissue == nil {
					reissue = map[string]struct{}{}
				}
				reissue[base] = struct{}{}
			} else if uid, known := u.UIDFor(folder.Name, rec.Filename); known {
				// The list's uid for this file wins (#1739). The index cannot refuse a
				// returned uid, allocated before the append, so expunges drop the row (#2176).
				m.UID = uid
				err := idx.AppendMessage(folder.ID, m)
				if err == nil {
					st.Imported++
					continue
				}
				if !errors.Is(err, mailbox.ErrUIDNotIssued) {
					return fmt.Errorf("maildir/sync: append %s at its recorded uid %d: %w",
						rec.Filename, uid, err)
				}
				// A row below the next uid with no record is an expunge still
				// finishing or a reconcile stopped between rows and records: once
				// it waits, twice the file takes a new uid, as the reference's sync
				// decides; the old uid is not handed out again.
				if was, seen := wasRacing[base]; !seen || was != uid {
					nowRacing[base] = uid
					st.Deferred++
					metricExpungeRace.WithLabelValues("wait").Inc()
					slog.Info("maildir: a listed file has no record under its uid, from an expunge still finishing or a reconcile that stopped before its records; the next pass decides",
						"user", u.username, "folder", folder.Name, "uid", uid, "file", rec.Filename)
					continue
				}
				metricExpungeRace.WithLabelValues("new-uid").Inc()
				slog.Warn("maildir: a listed file still has no record under its uid, left by an expunge whose file stayed or by a reconcile that stopped before its records; it takes a new uid",
					"user", u.username, "folder", folder.Name, "was_uid", uid, "file", rec.Filename)
				if reissue == nil {
					reissue = map[string]struct{}{}
				}
				reissue[base] = struct{}{}
			}
			uid, err := idx.AllocateUID(folder.ID)
			if errors.Is(err, mailbox.ErrUIDSpaceFull) {
				// One file with no uid left stops no other change the pass makes.
				slog.Error("maildir: a file has no uid left to take; it stays out of the folder until UIDVALIDITY is reset",
					"user", u.username, "folder", folder.Name, "file", rec.Filename)
				continue
			}
			if err != nil {
				return fmt.Errorf("maildir/sync: allocate uid for %s: %w", rec.Filename, err)
			}
			m.UID = uid
			pending = append(pending, pendingImport{meta: m, filename: rec.Filename})
			recorded = append(recorded, listEntry{uid: uid, filename: rec.Filename})
		}
		if len(reissue) > 0 {
			if err := u.dropRowsHeld(folder.Name, reissue); err != nil {
				return err
			}
		}
		if len(pending) > 0 {
			// The row first: a record older than its row is a message the
			// folder holds and cannot name (#1745).
			if testBeforeRowWrite != nil {
				testBeforeRowWrite()
			}
			taken, err := u.recordUIDsHeld(folder.Name, recorded, seed)
			if err != nil {
				return err
			}
			if testAfterImportRows != nil {
				testAfterImportRows()
			}
			seed = 0
			if testStopAfterRows {
				return errStoppedAfterRows
			}
			refused := make(map[uint32]struct{}, len(taken))
			for _, uid := range taken {
				refused[uid] = struct{}{}
				metricImportRowRefused.Inc()
			}
			if len(taken) > 0 {
				slog.Warn("maildir: the list already names these files under other uids; they stay with their owners",
					"user", u.username, "folder", folder.Name, "count", len(taken))
			}
			for i := range pending {
				p := &pending[i]
				if _, no := refused[p.meta.UID]; no {
					continue
				}
				p.done = true
				if err := idx.AppendMessage(folder.ID, p.meta); err != nil {
					return fmt.Errorf("maildir/sync: append %s: %w", p.filename, err)
				}
				st.Imported++
			}
		}
		if len(restamp) > 0 {
			if err := idx.SetGUIDs(folder.ID, restamp); err != nil {
				return fmt.Errorf("maildir/sync: restamp guids: %w", err)
			}
			// Not counted as a change: the client's view is the same, only the
			// internal id stops being all-zero.
			slog.Info("maildir: stamped missing message GUIDs",
				"folder", folder.Name, "count", len(restamp))
		}
		return nil
	})
	st.Changed = st.Imported > 0 || st.Expunged > 0 || st.Updated > 0 || st.Relinked > 0
	walked = err == nil
	return st, nowRacing, err
}

// testAfterImportRows runs when an import's rows are written and its records
// are not. Test seam (#2183, #2184).
var testAfterImportRows func()

// testStopAfterRows ends a reconcile between the rows and the records. Test
// seam: the crash window the order is chosen for.
var testStopAfterRows bool

// errStoppedAfterRows is what the seam returns.
var errStoppedAfterRows = errors.New("maildir/sync: stopped after the rows (test seam)")

// testBeforeRowWrite runs just before the rows are written. Test seam: another
// writer taking a base between the scan and the write.
var testBeforeRowWrite func()

// SetTestBeforeRowWrite arms that seam and returns a function disarming it.
func SetTestBeforeRowWrite(fn func()) func() {
	testBeforeRowWrite = fn
	return func() { testBeforeRowWrite = nil }
}

// SetTestStopAfterRows arms the seam and returns a function disarming it.
func SetTestStopAfterRows() func() {
	testStopAfterRows = true
	return func() { testStopAfterRows = false }
}

// pendingImport is a message whose uid is allocated and whose row is not yet
// written; the record follows the row (#1745).
type pendingImport struct {
	meta     *mailbox.MessageMeta
	filename string
	done     bool // its append was made: the uid is no longer this pass's to release
}

// sameFlags reports whether two flag sets are equal ignoring order.
func sameFlags(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, f := range a {
		seen[f]++
	}
	for _, f := range b {
		seen[f]--
		if seen[f] < 0 {
			return false
		}
	}
	return true
}

// SyncToken is an opaque token over cur/ and new/ mtime and size; unchanged lets
// the caller skip the reconcile. A directory touched this wall-clock second
// carries a nonce: at 1s granularity a same-tick change moves nothing.
func (u *userMailbox) SyncToken(folder string) string {
	base := u.folderPath(folder)
	var b strings.Builder
	for _, sub := range []string{"cur", "new"} {
		fi, err := statPath(filepath.Join(base, sub))
		if err != nil {
			continue
		}
		mt := fi.ModTime()
		fmt.Fprintf(&b, "%s=%d/%d;", sub, mt.UnixNano(), fi.Size())
	}
	return b.String()
}

// PartialScope reports whether new/ alone may be read: cur/ stands where the
// last walk left it, the question the reference asks.
func (u *userMailbox) PartialScope(folder, prevToken string) bool {
	// By mtime alone, as the reference compares it: a directory's size can move
	// for a removal that leaves the timestamp, which this question does not ask.
	prev, _, ok := strings.Cut(tokenPart(prevToken, "cur"), "/")
	if !ok || prev == "" {
		return false
	}
	fi, err := statPath(filepath.Join(u.folderPath(folder), "cur"))
	if err != nil {
		return false
	}
	return prev == fmt.Sprintf("%d", fi.ModTime().UnixNano())
}

// tokenPart pulls one directory's half out of a token this driver built.
func tokenPart(token, sub string) string {
	for _, part := range strings.Split(token, ";") {
		if name, value, ok := strings.Cut(part, "="); ok && name == sub {
			return value
		}
	}
	return ""
}

// SyncDirty says which of the two directories the mtime cannot yet vouch for.
// A filesystem that keeps mtime to the second cannot distinguish two changes
// inside one, so a directory written just now is re-walked -- but bounded by
// the caller's last check, not on every open (#1875).
func (u *userMailbox) SyncDirty(folder string) (arrivalHot, storeDirty bool, window time.Duration) {
	base := u.folderPath(folder)
	if fi, err := statPath(filepath.Join(base, "new")); err == nil && !settled(fi.ModTime()) {
		arrivalHot = true
	}
	if fi, err := statPath(filepath.Join(base, "cur")); err == nil && !settled(fi.ModTime()) {
		storeDirty = true
	}
	return arrivalHot, storeDirty, dirSettleWindow
}

// ---- uidlist ---------------------------------------------------------------

// keywordsFileName is their keyword file: letters in a name against the words
// they stand for. Read, not written (#1601).
const keywordsFileName = "dovecot-keywords"

const (
	UIDListFileName       = "yarilo-uidlist"
	LegacyUIDListFileName = "dovecot-uidlist"
)

func (u *userMailbox) uidListPath(folder string) string {
	return filepath.Join(u.controlFolderPath(folder), UIDListFileName)
}

// UIDListPaths are folder's uidlist as another implementation left it and as
// this driver keeps it once taken up, the header the same in both
// (yarilo-migrate --reference-keys reads the folder's GUID from it).
func (u *userMailbox) UIDListPaths(folder string) []string {
	return []string{filepath.Join(u.folderPath(folder), LegacyUIDListFileName), u.uidListPath(folder)}
}

// migrateLegacyUIDList renames the legacy uidlist file (LegacyUIDListFileName)
// to yarilo-uidlist when the yarilo file is absent. Idempotent.
// Every path walk in this package goes through these, so a row can count what
// an operation costs and a guard can keep new ones from slipping past (#1875).
var (
	statPath  = os.Stat
	lstatPath = os.Lstat
	openPath  = os.Open
)

func (u *userMailbox) migrateLegacyUIDList(folder string) error {
	dst := u.uidListPath(folder)
	if _, err := statPath(dst); err == nil {
		return nil
	}
	// Ours was set aside, not missing: theirs is not taken up for it (#1593, #2086).
	if aside, _ := filepath.Glob(dst + ".broken.*"); len(aside) > 0 {
		return nil
	}
	src := filepath.Join(u.folderPath(folder), LegacyUIDListFileName)
	if _, err := statPath(src); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("maildir: legacy uidlist stat: %w", err)
	}
	if err := os.Rename(src, dst); err != nil {
		// Called from paths holding no lock, so the loser of a race sees the
		// source already gone -- that is the migration having happened (#1626).
		if _, serr := statPath(dst); serr == nil {
			return nil
		}
		return fmt.Errorf("maildir: legacy uidlist rename: %w", err)
	}
	return nil
}

// setAsideBrokenList moves a list whose uids do not ascend out of the way, as
// the reference drops one: the folder rebuilds from its index and its files.
func (u *userMailbox) setAsideBrokenList(folder string) error {
	path := u.uidListPath(folder)
	// The reconcile holds the list (#2184).
	l, err := readUIDListFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("maildir/uidlist: read: %w", err)
	}
	if l.unordered == "" {
		return nil
	}
	aside := fmt.Sprintf("%s.broken.%d", path, time.Now().Unix())
	if err := os.Rename(path, aside); err != nil {
		return fmt.Errorf("maildir/uidlist: set aside: %w", err)
	}
	u.folderCacheFor(folder).invalidateUIDs("broken")
	metricListBroken.Inc()
	slog.Warn("maildir: the list's uids do not ascend; it is set aside and the folder rebuilt from its index",
		"user", u.username, "folder", folder, "row", l.unordered, "aside", filepath.Base(aside))
	return nil
}

// openUIDList opens our list, adopting a copied-in store's own list when ours
// is not there yet: after our first write the other name is not looked at (#1593).
// A nil file with a nil error means neither exists.
func (u *userMailbox) openUIDList(folder string) (*os.File, os.FileInfo, error) {
	path := u.uidListPath(folder)
	f, err := openPath(path)
	if errors.Is(err, os.ErrNotExist) {
		if merr := u.migrateLegacyUIDList(folder); merr != nil {
			return nil, nil, merr
		}
		f, err = openPath(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
	}
	if err != nil {
		return nil, nil, err
	}
	// On the open descriptor: no second path walk, and no window where the
	// file changes between the stat and the read.
	fi, serr := f.Stat()
	if serr != nil {
		_ = f.Close()
		return nil, nil, serr
	}
	return f, fi, nil
}

// appendedAt reports whether the byte before at ends a line, which is what
// makes the rest of the file a whole number of rows (#1875).
func appendedAt(f *os.File, at int64) bool {
	if at <= 0 {
		return false
	}
	var b [1]byte
	if _, err := f.ReadAt(b[:], at-1); err != nil {
		return false
	}
	return b[0] == '\n'
}

func (u *userMailbox) readUIDList(folder string) (map[string]uint32, error) {
	m, _, err := u.readUIDListFrom(folder)
	return m, err
}

// listRead is where a read took the map from (window, cache, tail, file) and
// the stamp of the file it stands for: a rebind line without them says what
// was done, not why the row was missing (#2183).
type listRead struct {
	from  string
	stamp listStamp
}

func (u *userMailbox) readUIDListFrom(folder string) (map[string]uint32, listRead, error) {
	return u.readUIDListAs(folder, true)
}

// refreshUIDList makes the folder's cached list current and returns no map:
// the caller asks the cache under its lock afterwards, so nothing is lent and
// the next row changes the map in place (#2941).
func (u *userMailbox) refreshUIDList(folder string) (listRead, error) {
	_, read, err := u.readUIDListAs(folder, false)
	return read, err
}

// readUIDListAs makes the folder's cached list current. With lend it returns
// the cache's map, lent; without, it returns nil.
func (u *userMailbox) readUIDListAs(folder string, lend bool) (map[string]uint32, listRead, error) {
	// The stamp first, by one path walk: a hit must open nothing, and knowing
	// whether another process changed the file needs the filesystem asked
	// (#1875).
	cache := u.folderCacheFor(folder)
	if m, rows, st, ok := cache.snapshotChecked(lend); ok {
		u.debugListRead(folder, "checked", rows, st)
		u.touch(cache)
		return m, listRead{"window", st}, nil
	}
	metricCacheStat.WithLabelValues("list").Inc()
	if fi, err := statPath(u.uidListPath(folder)); err == nil {
		st := stampOf(fi)
		if m, rows, ok := cache.snapshotUIDsAs(st, lend); ok {
			u.debugListRead(folder, "cache", rows, st)
			u.touch(cache)
			return m, listRead{"cache", st}, nil
		}
		m, rows, ok, terr := cache.readTail(st, lend)
		if terr != nil {
			return nil, listRead{}, terr
		}
		if ok {
			listAppendReads.Add(1)
			metricUIDListRead.WithLabelValues("tail").Inc()
			u.debugListRead(folder, "tail", rows, st)
			u.touch(cache)
			return m, listRead{"tail", st}, nil
		}
	}
	f, fi, err := u.openUIDList(folder)
	if err != nil {
		return nil, listRead{}, err
	}
	if f == nil {
		if !lend {
			return nil, listRead{"none", listStamp{}}, nil
		}
		return make(map[string]uint32), listRead{"none", listStamp{}}, nil
	}
	st := stampOf(fi)
	if m, rows, ok := cache.snapshotUIDsAs(st, lend); ok {
		_ = f.Close()
		u.debugListRead(folder, "cache", rows, st)
		u.touch(cache)
		return m, listRead{"cache", st}, nil
	}
	m, guids, err := parseUIDRows(f, make(map[string]uint32), nil)
	if err != nil {
		_ = f.Close()
		return nil, listRead{}, err
	}
	listReads.Add(1)
	metricUIDListRead.WithLabelValues("whole").Inc()
	// Counted before the cache owns m: from there on a map not lent is
	// changed in place under the cache's lock.
	rows := len(m)
	cache.storeUIDsAs(m, guids, st, f, lend)
	u.touch(cache)
	u.boundHeldLists()
	u.debugListRead(folder, "disk", rows, st)
	if !lend {
		return nil, listRead{"file", st}, nil
	}
	return m, listRead{"file", st}, nil
}

// parseUIDRows adds the rows r holds to m and guids.
func parseUIDRows(r io.Reader, m map[string]uint32, guids map[string][16]byte) (map[string]uint32, map[string][16]byte, error) {
	err := eachUIDRow(r, func(base string, uid uint32, guid [16]byte, hasGUID bool) {
		m[base] = uid
		if hasGUID {
			if guids == nil {
				guids = make(map[string][16]byte)
			}
			guids[base] = guid
		}
	})
	if err != nil {
		return nil, nil, err
	}
	return m, guids, nil
}

// uidRow is one row of the list as it lies, base and uid.
type uidRow struct {
	base string
	uid  uint32
}

// parseUIDRowsOrdered is the rows r holds in the order they lie, for a merge
// that must apply them as a later row supersedes an earlier one.
func parseUIDRowsOrdered(r io.Reader) ([]uidRow, map[string][16]byte, error) {
	var rows []uidRow
	var guids map[string][16]byte
	err := eachUIDRow(r, func(base string, uid uint32, guid [16]byte, hasGUID bool) {
		rows = append(rows, uidRow{base: base, uid: uid})
		if hasGUID {
			if guids == nil {
				guids = make(map[string][16]byte)
			}
			guids[base] = guid
		}
	})
	if err != nil {
		return nil, nil, err
	}
	return rows, guids, nil
}

// eachUIDRow calls fn for every row r holds, in order.
func eachUIDRow(r io.Reader, fn func(base string, uid uint32, guid [16]byte, hasGUID bool)) error {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "3 V") {
			continue
		}
		sep := strings.Index(line, " :")
		if sep < 0 {
			continue
		}
		filename := line[sep+2:]
		parts := strings.Fields(line[:sep])
		if len(parts) == 0 {
			continue
		}
		uid64, err := strconv.ParseUint(parts[0], 10, 32)
		if err != nil || uid64 == 0 || uid64 > mailbox.MaxUID {
			continue // corrupt, as the reference reads a uid of 2^32-1 or above
		}
		// The key is the base name: it survives a flag change, and it is what
		// the other implementation writes. Normalising on read keeps the files
		// we wrote whole under one rule instead of two (#1593).
		base := maildirBase(filename)
		// Optional "G<hex>" field: an explicit GUID that must win over the
		// name-derived one. A later record for the same file supersedes.
		var guid [16]byte
		hasGUID := false
		for _, fld := range parts[1:] {
			if len(fld) != 1+2*16 || fld[0] != 'G' {
				continue
			}
			raw, decErr := hex.DecodeString(fld[1:])
			if decErr != nil {
				continue
			}
			copy(guid[:], raw)
			hasGUID = true
		}
		fn(base, uint32(uid64), guid, hasGUID)
	}
	return sc.Err()
}

// folderCacheFor returns this folder's cache entry, creating it if needed.
// Under the in-process mutex, because the reconcile's scan reaches it holding
// no mailbox lock (#1626); that mutex is not the cross-process one.
func (u *userMailbox) folderCacheFor(folder string) *folderCache {
	u.cacheMu.Lock()
	defer u.cacheMu.Unlock()
	if u.cache == nil {
		u.cache = make(map[string]*folderCache)
	}
	c, ok := u.cache[folder]
	if !ok {
		c = &folderCache{}
		u.cache[folder] = c
	}
	return c
}

// ---- path helpers ----------------------------------------------------------

// folderDiskName maps a folder to its on-disk component: escaping, then
// modified-UTF-7 under legacy encoding. It does not normalise -- NFC happens
// once at name entry, so its order against escaping cannot be got wrong (#1113).
func (u *userMailbox) folderDiskName(folder string) string {
	folder = mailbox.EscapeLogicalName(folder, u.separator, ".", u.escapeChar)
	if !u.listUTF8 {
		folder = toModUTF7(folder)
	}
	return folder
}

// checkName refuses a name resolving outside its own folder. INBOX is exempt
// because it names the root deliberately; any other name doing so is an accident
// that removes a mailbox.
func (u *userMailbox) checkName(folder string) error {
	if folder == "INBOX" {
		return nil
	}
	return mailbox.ValidateFolderName(folder, u.separator)
}

// folderPath maps a folder to its directory, sending anything resolving at or
// above the mailbox root to a path that cannot exist -- here and not only in the
// mutating calls, since an IMAP separator of "." stops neutralising "../" (#1063).
func (u *userMailbox) folderPath(folder string) string {
	if folder != "INBOX" {
		if err := mailbox.ValidateFolderName(folder, u.separator); err != nil {
			return filepath.Join(u.mailPath, invalidFolderMarker)
		}
	}
	if folder == "INBOX" {
		if u.explicitMailPath {
			return u.inboxPath
		}
		return filepath.Join(u.home, "INBOX")
	}
	return filepath.Join(u.mailPath, mailbox.FolderSubpath("maildir", folder, u.folderDiskName(folder), u.separator))
}

// invalidFolderMarker is where an invalid name resolves: not a legal maildir++
// name, so it cannot collide, and absent, so every read and write fails.
const invalidFolderMarker = "invalid-folder-name"

func (u *userMailbox) controlFolderPath(folder string) string {
	if folder != "INBOX" {
		if err := mailbox.ValidateFolderName(folder, u.separator); err != nil {
			return filepath.Join(u.mailPath, invalidFolderMarker)
		}
	}
	sub := mailbox.FolderSubpath("maildir", folder, u.folderDiskName(folder), u.separator)
	if u.controlDir != "" {
		if folder == "INBOX" {
			return filepath.Join(u.controlDir, "INBOX")
		}
		return filepath.Join(u.controlDir, sub)
	}
	if folder == "INBOX" {
		if u.explicitMailPath {
			return u.inboxPath
		}
		return filepath.Join(u.home, "INBOX")
	}
	return filepath.Join(u.mailPath, sub)
}

// ---- flag helpers ----------------------------------------------------------

// WriteFlags renames a message so its name carries its flags, which is where a
// maildir keeps them. Within one directory, so the rename is atomic; a new
// keyword takes the first free letter and never renumbers one in use.
func (u *userMailbox) WriteFlags(folder, filename string, flags, keywords []string) (string, error) {
	release, err := u.sharedCrypt(folder, lockSiteWriteFlags)
	if err != nil {
		return filename, err
	}
	defer release()
	letters, err := u.keywordLetters(folder, keywords)
	if err != nil {
		return filename, err
	}
	var newName string
	err = u.withMailboxLockSite(folder, lockSiteWriteFlags, func() error {
		var werr error
		newName, werr = u.writeFlagsLocked(folder, filename, flags, letters)
		return werr
	})
	if err != nil {
		return filename, err
	}
	return newName, nil
}

// WriteFlagsMulti records a command's flag writes under one acquisition, reading
// the keyword file once for the batch rather than once per message (#1623). Best
// effort stays per message: a failure is reported against its uid.
func (u *userMailbox) WriteFlagsMulti(folder string, writes []mailbox.FlagWrite) []mailbox.FlagWriteResult {
	out := make([]mailbox.FlagWriteResult, len(writes))
	for i := range writes {
		out[i] = mailbox.FlagWriteResult{UID: writes[i].UID, Filename: writes[i].Filename}
	}
	// Timed in three: one acquisition covers the batch (#1623), so a slow one
	// is either the wait, the keyword file, or the renames themselves -- and
	// the summed number said only that the batch was slow (#1662).
	whole := time.Now()
	var lockMS, keywordsMS, renamesMS int64
	renamed := 0
	// Shared, before the mutex: a re-encryption's swap renames onto these
	// names holding it exclusive (MAILCRYPT section 13.5).
	release, err := u.sharedCrypt(folder, lockSiteWriteFlagsBulk)
	if err == nil {
		defer release()
		// The letters before the mutex: a new one takes the folder's list,
		// which every path takes first (#2184, #2733).
		kwStart := time.Now()
		sets := make([][]string, len(writes))
		for i := range writes {
			sets[i] = writes[i].Keywords
		}
		var t *keywordTable
		t, err = u.keywordTableFor(folder, sets...)
		keywordsMS = time.Since(kwStart).Milliseconds()
		if err == nil {
			err = u.withMailboxLockSite(folder, lockSiteWriteFlagsBulk, func() error {
				lockMS = time.Since(whole).Milliseconds() - keywordsMS
				renStart := time.Now()
				defer func() { renamesMS = time.Since(renStart).Milliseconds() }()
				for i := range writes {
					if beforeFlagRename != nil {
						beforeFlagRename()
					}
					name, werr := u.writeFlagsLocked(folder, writes[i].Filename,
						writes[i].Flags, t.letters(writes[i].Keywords))
					if werr != nil {
						out[i].Err = werr
						continue
					}
					if name != writes[i].Filename {
						renamed++
					}
					out[i].Filename = name
				}
				return nil
			})
		}
	}
	slog.Debug("maildir: flags timing",
		"user", u.username, "folder", folder, "writes", len(writes), "renamed", renamed,
		"lock_ms", lockMS, "keywords_ms", keywordsMS, "renames_ms", renamesMS,
		"total_ms", time.Since(whole).Milliseconds())
	if err != nil {
		// The lock itself: nothing in the batch was written.
		for i := range out {
			out[i].Err = err
		}
	}
	return out
}

// WriteFlagsHeld takes the folder's crypt lock shared, its list and its
// mutex, the order a save, a sync and an expunge take them in, then runs
// section, whose write renames under them. The list held, a keyword with no
// letter gets one in the write itself, from the file read again under it.
func (u *userMailbox) WriteFlagsHeld(folder string, section func(write func([]mailbox.FlagWrite) []mailbox.FlagWriteResult) error) error {
	release, err := u.sharedCrypt(folder, lockSiteWriteFlagsBulk)
	if err != nil {
		return err
	}
	defer release()
	releaseList, err := u.holdList(folder, lockSiteWriteFlagsBulk)
	if err != nil {
		return err
	}
	defer releaseList()
	return u.withMailboxLockSite(folder, lockSiteWriteFlagsBulk, func() error {
		return section(func(writes []mailbox.FlagWrite) []mailbox.FlagWriteResult {
			return u.writeFlagsListHeld(folder, writes)
		})
	})
}

// writeFlagsListHeld renames each message to carry its set, with the list and
// the mutex held; a failure is reported against its uid.
func (u *userMailbox) writeFlagsListHeld(folder string, writes []mailbox.FlagWrite) []mailbox.FlagWriteResult {
	out := make([]mailbox.FlagWriteResult, len(writes))
	for i := range writes {
		out[i] = mailbox.FlagWriteResult{UID: writes[i].UID, Filename: writes[i].Filename}
	}
	t := u.loadKeywordTable(folder)
	added := false
	for i := range writes {
		if t.allocate(u, folder, writes[i].Keywords) {
			added = true
		}
	}
	if added {
		if err := u.writeKeywordFileHeld(folder, t.names); err != nil {
			for i := range out {
				out[i].Err = err
			}
			return out
		}
	}
	for i := range writes {
		if beforeFlagRename != nil {
			beforeFlagRename()
		}
		name, err := u.writeFlagsLocked(folder, writes[i].Filename, writes[i].Flags, t.letters(writes[i].Keywords))
		if err != nil {
			out[i].Err = err
			continue
		}
		out[i].Filename = name
	}
	return out
}

// beforeFlagRename runs before each rename. Test seam: the rename clock has to
// be proven to span the writes, since a fast disk reports zero either way.
var beforeFlagRename func()

// writeFlagsLocked renames one file, with its keyword letters already resolved.
// The caller holds the folder lock.
func (u *userMailbox) writeFlagsLocked(folder, filename string, flags []string, letters string) (string, error) {
	name, err := u.renameForFlags(folder, filename, flags, letters)
	if err != nil || name != "" {
		return nameOr(name, filename), err
	}
	// The name came from a listing that has moved on: re-sync it and ask once
	// more, the way an open does (#1987, as the reference does).
	metricListingRetry.WithLabelValues("rename").Inc()
	if rerr := u.relistFor(folder); rerr != nil {
		return filename, nil
	}
	now, _, nerr := u.currentName(folder, maildirBase(filename))
	if nerr != nil || now == filename {
		return filename, nil
	}
	name, err = u.renameForFlags(folder, now, flags, letters)
	// Still not there: left to the reconcile pass, because failing here turns
	// a flag change into an error a client cannot act on.
	return nameOr(name, filename), err
}

func nameOr(name, fallback string) string {
	if name == "" {
		return fallback
	}
	return name
}

// renameForFlags renames the file if it is where the name says. An empty name
// back means it is not there, which is the caller's to answer.
//
// The rename itself is the lookup: a source gone by then, renamed by another
// writer or expunged, is "not there" like one never found (#2701, as the
// reference does). Any other failure stays an error.
func (u *userMailbox) renameForFlags(folder, filename string, flags []string, letters string) (string, error) {
	want := renameWithFlags(filename, encodeFlags(flags)+letters)
	if want == filename {
		return filename, nil
	}
	dir := u.folderPath(folder)
	for _, sub := range []string{"cur", "new"} {
		from := filepath.Join(dir, sub, filename)
		if beforeFlagRenameCall != nil {
			beforeFlagRenameCall(from)
		}
		// A name that carries flags cannot stay in new/: the flags land in
		// cur/ with the file, which is the move the sync would have made
		// anyway (#1959).
		rerr := os.Rename(from, filepath.Join(dir, "cur", want))
		if errors.Is(rerr, fs.ErrNotExist) {
			continue
		}
		if rerr != nil {
			return "", fmt.Errorf("maildir/flags: rename %s: %w", filename, rerr)
		}
		u.afterFlagRename(folder, sub, filename, want)
		return want, nil
	}
	return "", nil
}

// beforeFlagRenameCall runs between a name being known and its rename, with
// the source path. Test seam: another writer moves the file in that gap.
var beforeFlagRenameCall func(from string)

// afterFlagRename keeps the listing this process just changed, under the name
// it now wears.
func (u *userMailbox) afterFlagRename(folder, sub, from, to string) {
	cache := u.folderCacheFor(folder)
	dir := filepath.Join(u.folderPath(folder), "cur")
	fi, err := statPath(dir)
	if err != nil {
		cache.invalidateDirEntries("own-write")
		return
	}
	// A file coming out of new/ was never in the cur/ listing, so it is an
	// arrival there rather than a rename of a row it holds.
	if sub == "new" {
		cache.addEntry(dir, to, fi.ModTime())
		return
	}
	cache.renameEntry(from, to, fi.ModTime())
}

// renameWithFlags returns the filename with its ":2," info part replaced.
func renameWithFlags(filename, info string) string {
	base := filename
	if i := strings.Index(filename, ":2,"); i >= 0 {
		base = filename[:i]
	}
	return base + ":2," + info
}

// keywordLetters returns the letters standing for keywords, giving a letter
// to any the folder's keyword file does not name yet. Sorted, so a name is one
// string regardless of the order the keywords arrived in.
func (u *userMailbox) keywordLetters(folder string, keywords []string) (string, error) {
	if len(keywords) == 0 {
		return "", nil
	}
	t, err := u.keywordTableFor(folder, keywords)
	if err != nil {
		return "", err
	}
	return t.letters(keywords), nil
}

// keywordTableFor returns the folder's keyword table, naming every keyword in
// sets. The keyword file has no lock of its own: as in the reference, a new
// letter is given only under the folder's list lock, which holds across
// sessions, processes and pods, from the file read again under it. A table in
// which every keyword already has a letter needs no lock, since the file is
// replaced by a rename and a letter once given never changes (#2733). Taken
// before the mailbox mutex, the order every path keeps (#2184).
func (u *userMailbox) keywordTableFor(folder string, sets ...[]string) (*keywordTable, error) {
	t := u.loadKeywordTable(folder)
	if t.namesAll(sets) {
		return t, nil
	}
	release, err := u.holdList(folder, lockSiteKeywords)
	if err != nil {
		return nil, err
	}
	defer release()
	t = u.loadKeywordTable(folder)
	added := false
	for _, keywords := range sets {
		if t.allocate(u, folder, keywords) {
			added = true
		}
	}
	if added {
		if err := u.writeKeywordFileHeld(folder, t.names); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// sectionProbe reports what the reconcile's critical section did to the
// filesystem, so "no directory walk under the lock" is counted rather than
// described (#1626).
var sectionProbe func(dirReads, stats int)

// cleanProbe reports how many records the clean-check compared, so a test
// asserting "no lock taken" knows it ran over a real folder (#1630).
var cleanProbe func(records int)

// movePhaseProbe reports whether the new/ move phase took the lock, so a test
// asserting "one acquisition, not two" knows the phase was skipped rather than
// assuming it (#1630).
var movePhaseProbe func(taken bool)

// afterScan runs between the unlocked scan and the apply, so a test can make
// the scan stale on purpose -- which is the only way to exercise the rule that
// a name the scan saw may already have moved on (#1626).
var afterScan func()

// afterRecordsRead runs once a full pass has read the folder's records under
// the list. Test seam: a STORE's index half commits without the list.
var afterRecordsRead func()

// keywordFileRead is called with the keyword file's path on every read of it.
// Nil in a running server; a test sets it to count reads, which is how "once
// per batch" is asserted rather than described (#1623).
var keywordFileRead func(path string)

// keywordTable is a folder's keyword file held in memory, so a batch reads and
// rewrites it once rather than per message (#1623).
type keywordTable struct {
	names  map[byte]string
	byName map[string]byte
}

func (u *userMailbox) loadKeywordTable(folder string) *keywordTable {
	names := u.keywordNames(folder)
	if names == nil {
		// No keyword file yet: this folder is about to have its first keyword.
		names = make(map[byte]string)
	}
	byName := make(map[string]byte, len(names))
	for letter, name := range names {
		byName[name] = letter
	}
	return &keywordTable{names: names, byName: byName}
}

// namesAll reports whether every keyword in sets already has a letter.
func (t *keywordTable) namesAll(sets [][]string) bool {
	for _, keywords := range sets {
		for _, kw := range keywords {
			if _, ok := t.byName[kw]; !ok {
				return false
			}
		}
	}
	return true
}

// allocate gives every keyword a letter it does not already have, and reports
// whether the table changed.
func (t *keywordTable) allocate(u *userMailbox, folder string, keywords []string) bool {
	added := false
	for _, kw := range keywords {
		if _, ok := t.byName[kw]; ok {
			continue
		}
		letter, ok := firstFreeKeywordLetter(t.names)
		if !ok {
			// Twenty-six is all a maildir name can carry. The keyword stays in
			// the index with no letter; dropping it there would lose it.
			slog.Warn("maildir: no free keyword letter left in this folder",
				"user", u.username, "folder", folder, "keyword", kw)
			continue
		}
		t.names[letter] = kw
		t.byName[kw] = letter
		added = true
	}
	return added
}

func (t *keywordTable) letters(keywords []string) string {
	letters := make([]byte, 0, len(keywords))
	for _, kw := range keywords {
		if letter, ok := t.byName[kw]; ok {
			letters = append(letters, letter)
		}
	}
	sort.Slice(letters, func(i, j int) bool { return letters[i] < letters[j] })
	return string(letters)
}

// firstFreeKeywordLetter returns the lowest letter no keyword holds -- filling a
// hole rather than taking the next, as the reference does. Either way nothing is
// renumbered, which would change the meaning of every filename already written.
func firstFreeKeywordLetter(names map[byte]string) (byte, bool) {
	for c := byte('a'); c <= 'z'; c++ {
		if _, taken := names[c]; !taken {
			return c, true
		}
	}
	return 0, false
}

// writeKeywordFileHeld rewrites the folder's keyword file from the mapping.
// The caller holds the folder's list.
func (u *userMailbox) writeKeywordFileHeld(folder string, names map[byte]string) error {
	letters := make([]byte, 0, len(names))
	for c := range names {
		letters = append(letters, c)
	}
	sort.Slice(letters, func(i, j int) bool { return letters[i] < letters[j] })

	var b strings.Builder
	for _, c := range letters {
		fmt.Fprintf(&b, "%d %s\n", c-'a', names[c])
	}
	path := filepath.Join(u.folderPath(folder), keywordsFileName)
	// Unique per writer, as the list's: a temp named by the pid alone is one
	// file every session of the process fills (#2733).
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp.*")
	if err != nil {
		return fmt.Errorf("maildir/keywords: create tmp: %w", err)
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()      //nolint:errcheck
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("maildir/keywords: write: %w", err)
	}
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()      //nolint:errcheck
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("maildir/keywords: write: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("maildir/keywords: write: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("maildir/keywords: commit: %w", err)
	}
	removeStaleListTemps(path)
	return nil
}

func encodeFlags(flags []string) string {
	set := make(map[byte]bool)
	for _, f := range flags {
		switch strings.ToLower(f) {
		case `\answered`:
			set['R'] = true
		case `\deleted`:
			set['T'] = true
		case `\draft`:
			set['D'] = true
		case `\flagged`:
			set['F'] = true
		case `\seen`:
			set['S'] = true
		}
	}
	order := []byte{'D', 'F', 'R', 'S', 'T'}
	var b strings.Builder
	for _, c := range order {
		if set[c] {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func parseSizeInfo(name string) (phys, virt uint32, hasPhys, hasVirt bool) {
	prefix := name
	if i := strings.Index(name, ":2,"); i >= 0 {
		prefix = name[:i]
	}
	for _, kv := range strings.Split(prefix, ",") {
		switch {
		case strings.HasPrefix(kv, "S="):
			if n, err := strconv.ParseUint(kv[2:], 10, 32); err == nil {
				phys = uint32(n)
				hasPhys = true
			}
		case strings.HasPrefix(kv, "W="):
			if n, err := strconv.ParseUint(kv[2:], 10, 32); err == nil {
				virt = uint32(n)
				hasVirt = true
			}
		}
	}
	return
}

// keywordNames reads the folder's keyword file, one "<index> <name>" per line
// with the letter being 'a'+index. An unnamed letter stays unresolved: inventing
// one served a client something nothing on disk said (#1600).
func (u *userMailbox) keywordNames(folder string) map[byte]string {
	path := filepath.Join(u.folderPath(folder), keywordsFileName)
	if keywordFileRead != nil {
		keywordFileRead(path)
	}
	f, err := openPath(path)
	if err != nil {
		return nil
	}
	defer f.Close() //nolint:errcheck
	out := make(map[byte]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		idxStr, name, found := strings.Cut(strings.TrimRight(sc.Text(), "\r"), " ")
		if !found || name == "" {
			continue
		}
		idx, cerr := strconv.ParseUint(idxStr, 10, 32)
		if cerr != nil || idx >= 26 {
			continue
		}
		out['a'+byte(idx)] = name
	}
	return out
}

func decodeFlags(filename string) (flags, keywords []string) {
	return decodeFlagsWith(filename, nil)
}

// decodeFlagsWith reads a filename's flags, resolving keyword letters through
// the folder's keyword file when it names them.
func decodeFlagsWith(filename string, names map[byte]string) (flags, keywords []string) {
	flags, keywords, _ = decodeFlagsKnown(filename, names)
	return flags, keywords
}

// decodeFlagsKnown is decodeFlagsWith that also says whether the name carries
// a keyword letter the table does not name.
func decodeFlagsKnown(filename string, names map[byte]string) (flags, keywords []string, unnamed bool) {
	idx := strings.Index(filename, ":2,")
	if idx < 0 {
		return nil, nil, false
	}
	var set uint8
	for _, c := range filename[idx+3:] {
		if bit, ok := infoFlagBit[c]; ok {
			set |= bit
			continue
		}
		if c >= 'a' && c <= 'z' {
			// Only what the keyword file names: a letter with no line has
			// its name recorded nowhere, and inventing one shows a client
			// what nothing on disk said (#1600).
			if name, ok := names[byte(c)]; ok {
				keywords = append(keywords, name)
			} else {
				unnamed = true
			}
		}
	}
	return infoFlagSets[set], keywords, unnamed
}

// infoFlagBit is each system flag's letter in a maildir name, in name order.
var infoFlagBit = map[rune]uint8{'D': 1, 'F': 2, 'R': 4, 'S': 8, 'T': 16}

// infoFlagSets is every set of system flags as one shared, read-only slice: a
// walk returned a new one per file, a fifth of what it allocates (#2661). Their
// capacity is their length, so a caller that appends gets a copy.
var infoFlagSets = func() (out [32][]string) {
	names := []string{`\Draft`, `\Flagged`, `\Answered`, `\Seen`, `\Deleted`}
	for set := 1; set < 32; set++ {
		var f []string
		for i, n := range names {
			if set&(1<<i) != 0 {
				f = append(f, n)
			}
		}
		out[set] = f[:len(f):len(f)]
	}
	return out
}()

func randomGUID() string {
	b := make([]byte, 16)
	rand.Read(b) //nolint:errcheck
	return fmt.Sprintf("%032x", b)
}

// UIDSpace reports the UIDVALIDITY and next UID from the uidlist header, which
// both implementations write alike -- so the file is adopted, not converted. The
// numbers used to be parsed past, costing a taken-over store its UIDs (#1593).
func (u *userMailbox) UIDSpace(folder string) (uidValidity, nextUID uint32, ok bool) {
	f, _, err := u.openUIDList(folder)
	if err != nil || f == nil {
		return 0, 0, false
	}
	defer f.Close() //nolint:errcheck
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return 0, 0, false
	}
	fields := strings.Fields(sc.Text())
	if len(fields) == 0 || fields[0] != "3" {
		return 0, 0, false
	}
	for _, fld := range fields[1:] {
		if len(fld) < 2 {
			continue
		}
		n, cerr := strconv.ParseUint(fld[1:], 10, 32)
		if cerr != nil {
			continue
		}
		switch fld[0] {
		case 'V':
			uidValidity = uint32(n)
		case 'N':
			nextUID = uint32(n)
		}
	}
	// The header's next uid can trail the rows appended after it; the reference
	// reads past it to the last uid, and so does this.
	if m, cached := u.folderCacheFor(folder).snapshotUIDs(u.listStampNow(folder)); cached {
		for _, uid := range m {
			if uid >= nextUID && uid <= mailbox.MaxUID {
				nextUID = uid + 1
			}
		}
		return uidValidity, nextUID, uidValidity != 0
	}
	for sc.Scan() {
		line := sc.Text()
		sp := strings.IndexByte(line, ' ')
		if sp <= 0 {
			continue
		}
		if uid, perr := strconv.ParseUint(line[:sp], 10, 32); perr == nil && uint32(uid) >= nextUID && uid <= mailbox.MaxUID {
			nextUID = uint32(uid) + 1
		}
	}
	return uidValidity, nextUID, uidValidity != 0
}

// UIDFor returns the UID a folder's uidlist records for one file.
func (u *userMailbox) UIDFor(folder, filename string) (uint32, bool) {
	uid, known, _, err := u.listUIDOf(folder, maildirBase(filename))
	if err != nil {
		return 0, false
	}
	return uid, known
}

// listUIDOf answers base's uid from the folder's list, and whether another
// base names that uid too, lending the cached map to no one: a lookup made
// per delivery would otherwise make the next row copy the whole map (#2941).
func (u *userMailbox) listUIDOf(folder, base string) (uid uint32, known, shared bool, err error) {
	if _, err = u.refreshUIDList(folder); err != nil {
		return 0, false, false, err
	}
	c := u.folderCacheFor(folder)
	c.mu.Lock()
	if c.uidMap != nil {
		uid, known, shared = c.lookupLocked(base)
		c.mu.Unlock()
		return uid, known, shared, nil
	}
	c.mu.Unlock()
	// No map held: the folder has no list, or another call dropped the map
	// since. The read that hands one out answers instead.
	m, err := u.readUIDList(folder)
	if err != nil {
		return 0, false, false, err
	}
	uid, known = m[base]
	if known {
		n := 0
		for _, v := range m {
			if v == uid {
				n++
			}
		}
		shared = n > 1
	}
	return uid, known, shared, nil
}

// unlistedBase finds the base holding an unlisted record's own identity. Zero
// identity matches nothing -- it would pair with whatever file came first.
func unlistedBase(m *mailbox.MessageMeta, baseByGUID map[[16]byte]string, tracked map[string]struct{}) (string, bool) {
	var zero [16]byte
	if m.GUID == zero {
		return "", false
	}
	base, ok := baseByGUID[m.GUID]
	if !ok {
		return "", false
	}
	if _, taken := tracked[base]; taken {
		return "", false
	}
	return base, true
}

// stillOnDisk reports whether a name the unlocked scan produced is still on
// disk. One stat, and only for a record the pass changes, so the section's cost
// follows the changes and not the size of the folder (#1626).
func (u *userMailbox) stillOnDisk(folder, filename string) bool {
	if u.inSection.Load() > 0 {
		u.sectionFS.Add(1)
	}
	dir := u.folderPath(folder)
	for _, sub := range []string{"cur", "new"} {
		if _, err := lstatPath(filepath.Join(dir, sub, filename)); err == nil {
			return true
		}
	}
	return false
}

// ScanHeld is Scan with the folder's list held until fn returns: no flag
// write renames a file or adds a keyword letter in between, so what fn writes
// to the index is what the files said (#2957).
func (u *userMailbox) ScanHeld(folder string, fn func([]mailbox.ScanRecord) error) error {
	release, err := u.holdList(folder, lockSiteRebuildScan)
	if err != nil {
		return err
	}
	defer release()
	scanned, err := u.Scan(folder)
	if err != nil {
		return err
	}
	for i := range scanned {
		if scanned[i].KeywordsIncomplete {
			u.noteUnnamedLetter(folder, scanned[i].Filename, lockSiteRebuildScan)
		}
	}
	return fn(scanned)
}

// redecodeHeld decodes every scanned name again with the keyword file as it
// is now. The caller holds the folder's list.
func (u *userMailbox) redecodeHeld(folder string, scanned []mailbox.ScanRecord, site string) {
	names := u.keywordNames(folder)
	for i := range scanned {
		rec := &scanned[i]
		if rec.Filename == "" {
			continue
		}
		rec.Flags, rec.Keywords, rec.KeywordsIncomplete = decodeFlagsKnown(rec.Filename, names)
		if rec.KeywordsIncomplete {
			u.noteUnnamedLetter(folder, rec.Filename, site)
		}
	}
}

// noteUnnamedLetter counts a name whose keyword letter the keyword file does
// not name, read under the list. The record keeps its keywords, so nothing is
// lost and nothing needs the operator: Debug, with the counter for how often.
func (u *userMailbox) noteUnnamedLetter(folder, filename, site string) {
	metricUnnamedKeywordLetter.WithLabelValues(site).Inc()
	slog.Debug("maildir: a file carries a keyword letter the keyword file does not name; the record keeps its keywords",
		"user", u.username, "folder", folder, "file", filename, "site", site)
}

// basesOnDisk is every base in cur/ and new/, read under the list lock (#2184):
// no other reconcile or save moves files meanwhile; false drops nothing.
func (u *userMailbox) basesOnDisk(folder string) (map[string]struct{}, bool) {
	if u.inSection.Load() > 0 {
		u.sectionDir.Add(1)
	}
	out := make(map[string]struct{})
	dir := u.folderPath(folder)
	for _, sub := range []string{"cur", "new"} {
		entries, err := os.ReadDir(filepath.Join(dir, sub))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, false
		}
		for _, e := range entries {
			out[maildirBase(e.Name())] = struct{}{}
		}
	}
	return out, true
}

// hasNewMail reports whether new/ holds anything to move: one unlocked read
// deciding whether a round trip is worth it. Unreadable answers yes, so the
// locked phase fails loudly rather than leaving mail invisible (#1630).
func (u *userMailbox) hasNewMail(folder string) bool {
	entries, err := os.ReadDir(filepath.Join(u.folderPath(folder), "new"))
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	for _, e := range entries {
		if !e.IsDir() {
			return true
		}
	}
	return false
}

// bodyReadable reports whether a scanned name resolves to a file at all. Both
// directories count: a delivery waits in new/ until a sync moves it, and its
// body is readable from there (#1959).
func (u *userMailbox) bodyReadable(folder, filename string) bool {
	if u.inSection.Load() > 0 {
		u.sectionFS.Add(1)
	}
	_, ok := u.locate(folder, filename)
	return ok
}

// locate finds a message in cur/ first, then new/ under its bare name; the
// reference orders by a remembered bit, with the same answers (#1959).
func (u *userMailbox) locate(folder, filename string) (path string, ok bool) {
	base := u.folderPath(folder)
	cur := filepath.Join(base, "cur", filename)
	if _, err := lstatPath(cur); err == nil {
		return cur, true
	}
	arrival := filepath.Join(base, "new", maildirBase(filename))
	if _, err := lstatPath(arrival); err == nil {
		return arrival, true
	}
	return "", false
}

// reconcileIsClean reports whether the scan and the index agree, so the apply
// phase need not take its lock. False whenever it cannot be sure, including an
// empty folder still waiting to adopt a UID space.
func (u *userMailbox) reconcileIsClean(idx mailbox.UserIndex, folder *mailbox.Folder, scanned []mailbox.ScanRecord) bool {
	reader, ok := idx.(mailbox.UnlockedReader)
	if !ok {
		return false
	}
	existing, err := reader.GetMessagesUnlocked(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil || len(existing) == 0 {
		return false
	}
	// By base name, which the list holds and a flag change does not move.
	uidToBase, err := u.basesByUID(folder.Name)
	if err != nil {
		return false
	}
	var zeroGUID [16]byte
	byName := make(map[string]*mailbox.MessageMeta, len(existing))
	for _, m := range existing {
		base, known := uidToBase[m.UID]
		if !known {
			return false
		}
		if _, dup := byName[base]; dup {
			// Two records on one file: the pass collapses them, which is work.
			return false
		}
		byName[base] = m
	}
	// Counted, not just matched: a record for a file the scan does not report
	// is work even when every scanned file is known.
	if len(byName) != len(scanned) {
		return false
	}
	for i := range scanned {
		if scanned[i].Filename == "" {
			return false
		}
		m, known := byName[maildirBase(scanned[i].Filename)]
		if !known {
			return false
		}
		if m.GUID == zeroGUID && scanned[i].GUID != zeroGUID {
			// The record has no identity and the storage has one for it:
			// stamping it is the only thing that ever will.
			return false
		}
		if !m.FlagsDirty &&
			(!sameFlags(scanned[i].Flags, m.Flags) || !sameFlags(scanned[i].Keywords, m.Keywords)) {
			// The name says something else about the flags, and the name is
			// the truth: adopting it is work (#1700).
			return false
		}
		if !m.FlagsDirty && scanned[i].KeywordsIncomplete {
			// A letter the unheld scan could not name may be one a writer
			// named since: only the table read under the list says (#2957).
			return false
		}
	}
	if cleanProbe != nil {
		cleanProbe(len(existing))
	}
	return true
}

// Username implements mailbox.SelfNaming: a diagnostic line names the account.
func (u *userMailbox) Username() string { return u.username }

// LockUser is the name this store's lock keys are built from.
func (u *userMailbox) LockUser() string { return u.lockUser }

// HoldFolder runs fn under this folder's hold (mailbox.FolderHolder).
func (u *userMailbox) HoldFolder(folder, site string, fn func() error) error {
	release, err := u.sharedCrypt(folder, lockSiteExpunge)
	if err != nil {
		return err
	}
	defer release()
	// The list too: it is what keeps another process's reconcile out, which
	// would read a file whose record this hold is taking (#2663).
	releaseList, err := u.holdList(folder, lockSiteExpunge)
	if err != nil {
		return err
	}
	defer releaseList()
	return u.withMailboxLockSite(folder, site, fn)
}

// The base falls back to Remove for a driver that does not implement it, which
// would put the per-message read back without failing anything (#1809).
var _ mailbox.HeldRemover = (*userMailbox)(nil)
var _ mailbox.SaveDiscarder = (*userMailbox)(nil)
var _ mailbox.MoveRestorer = (*userMailbox)(nil)

// RemoveHeld is Remove inside a hold the caller already took: a maildir unlink
// takes none of its own, and the listing survives because nothing else writes.
func (u *userMailbox) RemoveHeld(folder, filename string) error {
	return u.removeFile(folder, filename, true)
}

// ExpungesBodyFirst: a file here is a message the reconcile reads back, so it
// goes before its record, as in the reference.
func (u *userMailbox) ExpungesBodyFirst() bool { return true }

// DriverName is the label this driver's messages are counted under.
func (u *userMailbox) DriverName() string { return driverName }

// FsyncMode is what a delivery makes durable here, so the wiring of the
// configured mode has a reader (#1969).
func (b *Backend) FsyncMode() mailbox.FsyncMode { return b.fsync }

// uidListStamp is the uid list as one stat sees it, in the fields the stamp
// keeps (as the reference does).
func (u *userMailbox) uidListStamp(folder string) (mailbox.MaildirStamp, bool) {
	metricCacheStat.WithLabelValues("list").Inc()
	fi, err := statPath(u.uidListPath(folder))
	if err != nil {
		return mailbox.MaildirStamp{}, false
	}
	mt := fi.ModTime()
	return mailbox.MaildirStamp{
		UIDListMtime:      uint32(mt.Unix()),
		UIDListMtimeNsecs: uint32(mt.Nanosecond()),
		UIDListSize:       uint32(fi.Size()),
	}, true
}

// stampFolder records what a full pass read: the list, and the directories as
// it found them before the walk with the walk's start as their check time, the
// reference's layout, so every process sees the walk (#2661).
func (u *userMailbox) stampFolder(idx mailbox.UserIndex, folder *mailbox.Folder, dirs mailbox.DirTimes, start time.Time) {
	st, ok := idx.(mailbox.MaildirStamped)
	if !ok {
		return
	}
	now, _ := u.uidListStamp(folder.Name)
	check := uint32(start.Unix())
	now.NewMtime, now.NewMtimeNsecs, now.NewCheckTime = dirs.NewSec, dirs.NewNsec, check
	now.CurMtime, now.CurMtimeNsecs, now.CurCheckTime = dirs.CurSec, dirs.CurNsec, check
	// A check already past the window says what a new one would: kept, a pass
	// that changed nothing writes nothing (#1875). Nor does a check go back.
	if was, have := st.MaildirStamp(folder.ID); have {
		if was.NewMtime == now.NewMtime && was.NewMtimeNsecs == now.NewMtimeNsecs &&
			(was.NewCheckTime > was.NewMtime+syncSecs || was.NewCheckTime > now.NewCheckTime) {
			now.NewCheckTime = was.NewCheckTime
		}
		if was.CurMtime == now.CurMtime && was.CurMtimeNsecs == now.CurMtimeNsecs &&
			(was.CurCheckTime > was.CurMtime+syncSecs || was.CurCheckTime > now.CurCheckTime) {
			now.CurCheckTime = was.CurCheckTime
		}
	}
	if err := st.SetMaildirStamp(folder.ID, now); err != nil {
		slog.Warn("maildir: the folder stamp was not recorded",
			"user", u.username, "folder", folder.Name, "err", err)
	}
}

// DirTimes is when the folder's new/ and cur/ last changed.
func (u *userMailbox) DirTimes(folder string) mailbox.DirTimes {
	var d mailbox.DirTimes
	base := u.folderPath(folder)
	if fi, err := statPath(filepath.Join(base, "new")); err == nil {
		t := fi.ModTime()
		d.NewSec, d.NewNsec = uint32(t.Unix()), uint32(t.Nanosecond())
	}
	if fi, err := statPath(filepath.Join(base, "cur")); err == nil {
		t := fi.ModTime()
		d.CurSec, d.CurNsec = uint32(t.Unix()), uint32(t.Nanosecond())
	}
	return d
}

// carryDirTimes carries the stamp over a change of ours begun at before.
func (u *userMailbox) carryDirTimes(idx mailbox.UserIndex, folderID uint64, folder string, before mailbox.DirTimes) {
	c, ok := idx.(mailbox.DirCarrier)
	if !ok {
		return
	}
	if err := c.CarryDirTimes(folderID, before, u.DirTimes(folder)); err != nil {
		slog.Warn("maildir: the folder stamp was not carried", "user", u.username, "err", err)
	}
}

// syncSecs is the tick a directory's time is trusted to: one checked within it
// of its change may have taken another change in the same tick.
const syncSecs = 1

// SyncedPerIndex answers from the index's stamp whether the folder needs no
// walk, as the reference's quick check: both directories at the recorded time
// to the nanosecond, and neither changed so close to its check that a second
// change could hide in the same tick, unless that check is still recent.
func (u *userMailbox) SyncedPerIndex(idx mailbox.UserIndex, folderID uint64, folder string, now time.Time) (synced, dirty bool) {
	st, ok := idx.(mailbox.MaildirStamped)
	if !ok {
		return false, false
	}
	s, have := st.MaildirStamp(folderID)
	if !have || s.NewMtime == 0 || s.CurMtime == 0 {
		return false, false // never walked into the stamp
	}
	d := u.DirTimes(folder)
	if d.NewSec != s.NewMtime || d.NewNsec != s.NewMtimeNsecs || d.CurSec != s.CurMtime || d.CurNsec != s.CurMtimeNsecs {
		return false, false
	}
	nowSec := now.Unix()
	// A dirty directory is walked once its change is two whole seconds old: a
	// walk starting then records a check past the window, so one write costs
	// one walk; the reference's bound costs one or two (reviewer, 2026-11-22).
	delayed := func(check, mtime uint32) bool {
		return check <= mtime+syncSecs && nowSec >= int64(mtime)+2*syncSecs
	}
	if delayed(s.NewCheckTime, s.NewMtime) || delayed(s.CurCheckTime, s.CurMtime) {
		return false, true
	}
	return true, s.NewCheckTime <= s.NewMtime+syncSecs || s.CurCheckTime <= s.CurMtime+syncSecs
}

// windowFromStamp opens the window a walk would have earned, when the list is
// the one the index was built from.
func (u *userMailbox) windowFromStamp(idx mailbox.UserIndex, folder *mailbox.Folder) {
	st, ok := idx.(mailbox.MaildirStamped)
	if !ok {
		return
	}
	was, have := st.MaildirStamp(folder.ID)
	if !have || was.UIDListSize == 0 {
		return
	}
	now, fresh := u.uidListStamp(folder.Name)
	if !fresh || !now.SameList(was) {
		metricStampMiss.Inc()
		return
	}
	metricStampHit.Inc()
	u.folderCacheFor(folder.Name).markChecked()
}

// ListFolders walks the store's folders.
func (u *userMailbox) ListFolders() ([]mailbox.FolderEntry, error) { return u.walkFolders() }

// KeptFolders is ListFolders for the delivery's quota check, kept while the
// account's stamp holds where the process keeps lists (#2773).
func (u *userMailbox) KeptFolders() ([]mailbox.FolderEntry, error) {
	return folderstamp.List(u.mailPath, u.walkFolders)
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
		if berr := folderstamp.Bump(u.mailPath); berr != nil {
			slog.Warn("maildir: folder list stamp not written; kept lists may miss the change", "dir", u.mailPath, "err", berr)
		}
	}
	return err
}

// StoreRoot is where the account's store keeps its own files: the folder list
// stamp (#2773) and the count summary (#2812).
func (u *userMailbox) StoreRoot() string { return u.mailPath }

// CryptFolderDir is where a folder's keys live under keys: folder: the
// folder's own directory, beside its mail (MAILCRYPT §14.2).
func (u *userMailbox) CryptFolderDir(folder string) string { return u.folderPath(folder) }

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

// cryptRead is the view for a measure, which fails on its own when the view
// cannot be had.
func (u *userMailbox) cryptRead(folder string) *mailcrypt.Layer {
	if v, err := u.crypt(folder); err == nil {
		return v
	}
	return u.b.crypt
}

// aclPlaceOf is where ui's store keeps its ACL files.
func aclPlaceOf(ui *mailbox.UserInfo, driver string) mailcrypt.ACLPlace {
	if ui.Driver != "" {
		driver = ui.Driver
	}
	return mailcrypt.ACLPlace{Home: ui.Home, MailPath: ui.MailPath, Driver: driver, Separator: ui.Separator, EscapeChar: ui.StorageEscapeChar}
}

var _ mailbox.FileChangeTimer = (*userMailbox)(nil)

// FileChangeTime is the change time of the message's file wherever it lies,
// new/ or cur/.
func (u *userMailbox) FileChangeTime(folder, filename string) (time.Time, error) {
	p, ok := u.locate(folder, filename)
	if !ok {
		return time.Time{}, fmt.Errorf("maildir: %s in %s: %w", filename, folder, os.ErrNotExist)
	}
	return mailbox.FileChangeTime(p)
}

// HierarchySeparator is the separator of the folder names this store is given
// (mailbox.HierarchySeparated): RENAME finds a folder's children by it.
func (u *userMailbox) HierarchySeparator() string { return u.separator }

// claimArrivals marks in tracked the arrivals the index already holds, asking
// it about their uids alone: a delivery's reconcile read every record of the
// folder for this and paid for the folder's size (#2941). It returns the
// arrivals whose list uid cannot be shown to be theirs, with why: they take a
// uid of their own.
//
// A record under the uid an arrival's row names is that arrival's when no
// other base names the uid, or, if one does, when the record carries the
// arrival's GUID. A uid two bases name with nothing to tell them apart is
// given to neither arrival: tracked by it, the arrival would be hidden behind
// the other message; appended under it, refused.
func (u *userMailbox) claimArrivals(idx mailbox.UserIndex, folder *mailbox.Folder, onDisk map[string]*mailbox.ScanRecord, tracked map[string]struct{}) (map[string]string, error) {
	type claim struct {
		base   string
		shared bool
	}
	byUID := make(map[uint32][]claim, len(onDisk))
	set := make(mailbox.SeqSet, 0, len(onDisk))
	for base := range onDisk {
		uid, known, shared, err := u.listUIDOf(folder.Name, base)
		if err != nil {
			return nil, fmt.Errorf("maildir/sync: read list %q: %w", folder.Name, err)
		}
		if !known {
			continue
		}
		if len(byUID[uid]) == 0 {
			set = append(set, mailbox.SeqRange{From: uid, To: uid})
		}
		byUID[uid] = append(byUID[uid], claim{base: base, shared: shared})
	}
	if len(set) == 0 {
		return nil, nil
	}
	recs, err := idx.GetMessages(folder.ID, set)
	if err != nil {
		return nil, fmt.Errorf("maildir/sync: get messages: %w", err)
	}
	held := make(map[uint32]*mailbox.MessageMeta, len(recs))
	for _, m := range recs {
		held[m.UID] = m
	}
	var own map[string]string
	give := func(base, why string) {
		if own == nil {
			own = make(map[string]string, 1)
		}
		own[base] = why
	}
	var zero [16]byte
	for uid, claims := range byUID {
		rec, has := held[uid]
		for _, c := range claims {
			scanned := onDisk[c.base]
			theirs := rec != nil && rec.GUID != zero && scanned.GUID != zero && rec.GUID == scanned.GUID
			switch {
			case has && !c.shared && (theirs || rec.GUID == zero || scanned.GUID == zero):
				tracked[c.base] = struct{}{}
			case has && c.shared && theirs:
				tracked[c.base] = struct{}{}
			case has && !c.shared:
				give(c.base, "other")
			case c.shared:
				give(c.base, "shared")
			}
		}
	}
	return own, nil
}
