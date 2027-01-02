// Package file is the per-folder index implementation that
// underlies every yarilo storage driver (maildir, dbox, mdbox).
//
// It is a thin adapter on top of internal/storage/mailindex; the
// on-disk format is byte-for-byte the canonical mail-index v7.3.
// Records name their own storage; the legacy .names sidecar is read
// once during adoption and then removed (#1700).
//
// The package exposes the Backend / OpenUser / UserIndex surface.
package file

import (
	"container/list"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/logrotate"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mboxenc"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailindex"
	"github.com/yarilomail/yarilo/v2/internal/userstate/folders"
	"github.com/yarilomail/yarilo/v2/internal/userstate/uidvalidity"
	"github.com/yarilomail/yarilo/v2/pkg/filelock"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The fold thresholds live in one place for both logs; see internal/storage/logrotate.
var (
	defaultLogCompactMinBytes = logrotate.MinSize
	defaultLogCompactMaxBytes = logrotate.MaxSize
	defaultLogCompactMinAge   = logrotate.MinAge
	// defaultLog2MaxAge is the reference's mail_index_log2_max_age.
	defaultLog2MaxAge = 48 * time.Hour
)

// sidecarTmpSeq gives concurrent sidecar writers unique tmp names, so a shared
// "<path>.tmp" cannot make the loser's rename fail after the winner consumes it.
var sidecarTmpSeq atomic.Uint64

// sidecarTmpPath is a unique working path for a sidecar rewrite of dst. With
// volatileDir the caller must stage it back: os.Rename cannot cross devices.
func sidecarTmpPath(dst, volatileDir string) string {
	suffix := fmt.Sprintf(".tmp.%d.%d", os.Getpid(), sidecarTmpSeq.Add(1))
	if volatileDir != "" {
		return filepath.Join(volatileDir, filepath.Base(dst)+suffix)
	}
	return dst + suffix
}

// sidecarStagePath returns a same-filesystem-as-dst staging path, used only
// when the tmp file was written to a different device (volatileDir set).
func sidecarStagePath(dst string) string {
	return fmt.Sprintf("%s.stage.%d.%d", dst, os.Getpid(), sidecarTmpSeq.Add(1))
}

// sidecarCommit renames tmp onto dst, staging through a same-device copy when
// volatileDir put tmp on another filesystem. Cleans up its own scratch files.
func sidecarCommit(tmp, dst, volatileDir string) error {
	if volatileDir == "" {
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		return nil
	}
	stage := sidecarStagePath(dst)
	if err := copySidecarTmp(tmp, stage); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Remove(tmp)
	if err := os.Rename(stage, dst); err != nil {
		_ = os.Remove(stage)
		return err
	}
	return nil
}

func copySidecarTmp(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// Backend is the per-process factory for fileindex handles. It holds only
// process-wide state; per-user state lives in userIndex (created by OpenUser).
type Backend struct {
	locker locks.Locker

	// lockMethod is how a journal append excludes another process's append.
	lockMethod filelock.Method
	// fsync says what reaches the disk before a write returns (#1847).
	fsync mailbox.FsyncMode

	// listUTF8 is the on-disk folder name encoding, mirroring the mailbox
	// backends' option of the same name. Default true, as theirs is.
	listUTF8 bool

	// noCreate fails OpenFolder instead of initialising a missing index: a
	// fabricated one reads as healthy and empty, hiding what the store held.
	noCreate bool

	// guidSource gives a new folder its GUID; nil draws a random one.
	guidSource func() [16]byte

	logCompactMinBytes int64
	logCompactMaxBytes int64
	logCompactMinAge   time.Duration
	// log2MaxAge caps the age of the log a fold keeps as .log.2; zero keeps none.
	log2MaxAge time.Duration

	// cachePurgeDeletePct is the deleted-record share that purges a folder's
	// cache; negative never purges on its own.
	cachePurgeDeletePct int
	// cachePurgeContinuedPct is the continued-record share that purges a cache.
	cachePurgeContinuedPct int
	// cachePurgeMinSize is the cache file size below which nothing purges it.
	cachePurgeMinSize int64

	// users caches one userIndex per username, so a pod's sessions serialise on
	// fs.mu rather than contending the cross-process lock.
	usersMu sync.Mutex
	users   map[string]*refUserIndex

	// keep holds an index past its last handle (keep.go, #2766); idle lists
	// the kept ones nobody holds, oldest first, by cache key, and idleFolders
	// is the folder states they hold together. All under usersMu.
	keep        KeepIdle
	idle        list.List
	idleFolders int
	sweepArmed  bool
	// now and after are test seams: the clock idle time is read from and the
	// timer that sweeps. Nil is the wall clock and time.AfterFunc, so two
	// Backends built alike compare equal (app/yarilo-backend-api).
	now   func() time.Time
	after func(time.Duration, func())
}

// refUserIndex is the cache entry: a shared userIndex plus a reference
// count tracking how many active sessions (userHandle values) use it.
type refUserIndex struct {
	ui   *userIndex
	refs int // protected by Backend.usersMu
	// idle is set while the index is kept with no handle (keep.go).
	idle *idleEntry
}

// Option configures a Backend at construction time.
type Option func(*Backend)

// WithLocker wires a lock client in, so every mutation takes the cross-process
// X lock. Nil disables that -- for unit tests, never safe in production.
func WithLocker(l locks.Locker) Option {
	return func(b *Backend) { b.locker = l }
}

// WithLockMethod picks the file-lock transport used around a journal append.
func WithLockMethod(m filelock.Method) Option {
	return func(b *Backend) { b.lockMethod = m }
}

// WithFsync sets whether an index write is made durable before it returns.
func WithFsync(m mailbox.FsyncMode) Option {
	return func(b *Backend) { b.fsync = m }
}

// WithListUTF8 sets the on-disk name encoding; it must match the mailbox
// backend's, or the two trees spell a folder differently (#1586).
func WithListUTF8(v bool) Option { return func(b *Backend) { b.listUTF8 = v } }

// WithGUIDSource gives each new folder the GUID fn returns instead of a random
// one, for a run that must index the same bytes every time (#2279).
func WithGUIDSource(fn func() [16]byte) Option {
	return func(b *Backend) { b.guidSource = fn }
}

// WithNoCreate refuses to initialise a missing folder index. Use it in any tool
// that must observe a store rather than establish one.
func WithNoCreate() Option {
	return func(b *Backend) { b.noCreate = true }
}

// WithLogCompaction sets the compaction thresholds; a zero keeps that arm's
// default, so setting one leaves the others alone. No way to disable rotation.
func WithLogCompaction(minBytes, maxBytes int64, minAge time.Duration) Option {
	return func(b *Backend) {
		b.logCompactMinBytes = minBytes
		b.logCompactMaxBytes = maxBytes
		b.logCompactMinAge = minAge
	}
}

// WithLog2MaxAge sets how long a fold keeps the log it folded as .log.2, for
// the expunge history JMAP and QRESYNC read; zero keeps none.
func WithLog2MaxAge(d time.Duration) Option {
	return func(b *Backend) { b.log2MaxAge = d }
}

// WithCachePurgeDeletePercentage sets the deleted-record share that purges a
// cache; zero keeps the default, negative never purges on its own.
func WithCachePurgeDeletePercentage(p int) Option {
	return func(b *Backend) { b.cachePurgeDeletePct = p }
}

// WithCachePurgeContinuedPercentage sets the continued-record share that purges
// a cache; zero keeps the default.
func WithCachePurgeContinuedPercentage(p int) Option {
	return func(b *Backend) { b.cachePurgeContinuedPct = p }
}

// WithIndexIdleCacheSize sets what base images no folder state references
// may hold together; the cache is the process's, so the last Backend built
// sets it.
func WithIndexIdleCacheSize(n int64) Option {
	return func(*Backend) { imageIdleBudget.Store(n) }
}

// WithCachePurgeMinSize sets the cache file size below which nothing purges it;
// zero purges at any size.
func WithCachePurgeMinSize(n int64) Option {
	return func(b *Backend) { b.cachePurgeMinSize = n }
}

// New constructs a Backend.
func New(opts ...Option) *Backend {
	b := &Backend{
		listUTF8:           true,
		lockMethod:         filelock.MethodFlock,
		fsync:              mailbox.FsyncOptimized,
		users:              make(map[string]*refUserIndex),
		logCompactMinBytes: defaultLogCompactMinBytes,
		logCompactMaxBytes: defaultLogCompactMaxBytes,
		logCompactMinAge:   defaultLogCompactMinAge,
		log2MaxAge:         defaultLog2MaxAge,

		cachePurgeDeletePct: defaultCachePurgeDeletePct,
		cachePurgeMinSize:   defaultCachePurgeMinSize,

		cachePurgeContinuedPct: defaultCachePurgeContinuedPct,
	}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// OpenUser returns a per-session handle bound to u. All sessions for the same
// username share one userIndex, serialising on the in-process mutex rather
// than competing for the cross-process lock.
// cacheKey identifies a shared userIndex: username plus every field that
// determines the on-disk index root, so distinct storage roots for one user
// get separate index state instead of colliding.
func cacheKey(u *mailbox.UserInfo) string {
	return strings.Join([]string{u.Username, u.IndexDir, u.MailPath, u.Home, u.Driver}, "\x00")
}

func (b *Backend) OpenUser(u *mailbox.UserInfo) mailbox.UserIndex {
	key := cacheKey(u)
	b.usersMu.Lock()
	ref, ok := b.users[key]
	if !ok {
		ui := &userIndex{
			b:           b,
			home:        u.Home,
			mailPath:    u.MailPath,
			driver:      u.Driver,
			separator:   mailbox.SepOrDefault(u.Separator),
			escapeChar:  u.StorageEscapeChar,
			listUTF8:    b.listUTF8,
			volatileDir: u.VolatileDir,
			indexRoot:   u.IndexDir,
			// Through the same function every other service calls: a second
			// spelling of a path rule is what misplaced our map (#1579).
			controlRoot: mailbox.ControlRoot(u),
			username:    u.Username,
			lockUser:    u.LockUser(),
			// The shared index keeps one for the paths that have no handle in hand;
			// a locked call made through a handle stamps its own (#1664).
			owner: locks.Owner(u.Username, u.LockID()),
			open:  make(map[uint64]*folderState),
		}
		ui.uidValidity = uidvalidity.New(ui.controlRoot, ui.lockUser, ui.owner, b.locker)
		ui.folders = folders.New(ui.controlRoot, ui.lockUser, ui.owner, b.locker)
		ref = &refUserIndex{ui: ui}
		b.users[key] = ref
	}
	b.reuseLocked(ref)
	ref.refs++
	b.usersMu.Unlock()
	// u.SessionID is the IMAP/POP3 login-proxy correlation ID (empty for LMTP
	// and other non-session contexts) - see folderState.traceID.
	return &userHandle{
		ui: ref.ui, b: b, cacheKey: key,
		traceID: u.SessionID,
		owner:   locks.Owner(u.Username, u.LockID()),
	}
}

// userHandle is the per-session view into a shared userIndex, forwarding every
// call to it. Close() decrements the refcount and evicts on the last session.
type userHandle struct {
	ui       *userIndex
	b        *Backend
	cacheKey string
	// owner is this session's own; the shared userIndex keeps its creator's,
	// which is the name held_by used to report for everyone else (#1664).
	owner string
	// traceID is this session's correlation ID (see folderState.traceID).
	traceID string
}

// lockOwner is what this folder's next acquisition announces: the session that
// touched it last, or the shared index's for a path with no handle.
func (fs *folderState) lockOwner(fallback string) string {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	if fs.owner != "" {
		return fs.owner
	}
	return fallback
}

// stamped records this session's trace id and lock owner on the folder state and
// returns the index: every folder verb goes through it, so none can announce the
// name of whichever session opened the folder (#1664).
func (h *userHandle) stamped(folderID uint64) *userIndex {
	if h.traceID == "" && h.owner == "" {
		return h.ui
	}
	h.ui.mu.Lock()
	fs, ok := h.ui.open[folderID]
	h.ui.mu.Unlock()
	if ok {
		fs.mu.Lock()
		if h.traceID != "" {
			fs.traceID = h.traceID
		}
		if h.owner != "" {
			fs.owner = h.owner
		}
		fs.mu.Unlock()
	}
	return h.ui
}

func (h *userHandle) OpenFolder(folder string, uidValidity uint32) (*mailbox.Folder, error) {
	return h.ui.OpenFolder(folder, uidValidity, h.traceID)
}

// CreateFolder satisfies mailbox.FolderCreator. On the handle as well as on the
// index, because callers hold the handle.
func (h *userHandle) CreateFolder(folder string, uidValidity uint32) (*mailbox.Folder, error) {
	return h.ui.CreateFolder(folder, uidValidity, h.traceID)
}

// OpenFolderForRebuild satisfies mailbox.LostIndexOpener, on the handle as
// the rebuild holds it.
func (h *userHandle) OpenFolderForRebuild(folder string) (*mailbox.Folder, error) {
	return h.ui.OpenFolderForRebuild(folder, h.traceID)
}

func (h *userHandle) SaveFolder(f *mailbox.Folder) error { return h.ui.SaveFolder(f) }

// AdoptUIDSpace satisfies mailbox.UIDSpaceAdopter, on the handle as well as the
// index: a capability only on the inner type is one no assertion finds.
func (h *userHandle) AdoptUIDSpace(folderID uint64, uidValidity, nextUID uint32) error {
	return h.stamped(folderID).AdoptUIDSpace(folderID, uidValidity, nextUID)
}

func (h *userHandle) AlignUIDSpace(folderID uint64, uidValidity, nextUID uint32) (uint32, bool, error) {
	return h.stamped(folderID).AlignUIDSpace(folderID, uidValidity, nextUID)
}

// MaildirStamp and SetMaildirStamp satisfy mailbox.MaildirStamped on the handle
// too: a capability only on the inner type is one no assertion finds.
func (h *userHandle) MaildirStamp(folderID uint64) (mailbox.MaildirStamp, bool) {
	return h.ui.MaildirStamp(folderID)
}

func (h *userHandle) SetMaildirStamp(folderID uint64, s mailbox.MaildirStamp) error {
	return h.stamped(folderID).SetMaildirStamp(folderID, s)
}

// RenameStamp and SetRenameStamp satisfy mailbox.RenameStamped on the handle.
func (h *userHandle) RenameStamp(folderID uint64) (uint32, bool) {
	return h.ui.RenameStamp(folderID)
}

func (h *userHandle) SetRenameStamp(folderID uint64, at uint32) error {
	return h.stamped(folderID).SetRenameStamp(folderID, at)
}

// OldestMessages satisfies mailbox.OldestReader on the handle.
func (h *userHandle) OldestMessages(folderID uint64, n int) ([]*mailbox.MessageMeta, error) {
	return h.ui.OldestMessages(folderID, n)
}

// GUIDCopies satisfies mailbox.GUIDResolver on the handle too.
func (h *userHandle) GUIDCopies(guids [][16]byte) ([]mailbox.GUIDRecord, error) {
	return h.ui.GUIDCopies(guids)
}

func (h *userHandle) GUIDStoreComplete(folderIDs []uint64) (bool, error) {
	return h.ui.GUIDStoreComplete(folderIDs)
}

func (h *userHandle) RebuildGUIDStore(folderIDs []uint64) (int, error) {
	return h.ui.RebuildGUIDStore(folderIDs)
}

func (h *userHandle) AppendMessage(folderID uint64, m *mailbox.MessageMeta) error {
	return h.stamped(folderID).AppendMessage(folderID, m)
}

// The handle is what OpenUser returns, so the capability is asserted on it.
var _ mailbox.RecentClaimer = (*userHandle)(nil)

func (h *userHandle) ClaimRecent(folderID uint64) (uint32, uint32, error) {
	return h.stamped(folderID).ClaimRecent(folderID)
}

func (h *userHandle) AllocateUID(folderID uint64) (uint32, error) {
	return h.stamped(folderID).AllocateUID(folderID)
}

var _ mailbox.UIDReleaser = (*userHandle)(nil)
var _ mailbox.DirCarrier = (*userHandle)(nil)
var _ mailbox.CarryingAppender = (*userHandle)(nil)

func (h *userHandle) AllocateAndAppendCarried(folderID uint64, m *mailbox.MessageMeta, name func(uint32) (string, *mailbox.MaildirStamp, *mailbox.DirCarry, error)) error {
	return h.stamped(folderID).AllocateAndAppendCarried(folderID, m, name)
}

func (h *userHandle) CarryDirTimes(folderID uint64, pre, post mailbox.DirTimes) error {
	return h.stamped(folderID).CarryDirTimes(folderID, pre, post)
}

func (h *userHandle) ReleaseUID(folderID uint64, uid uint32) { h.ui.ReleaseUID(folderID, uid) }

var _ mailbox.NextUIDReader = (*userHandle)(nil)

func (h *userHandle) NextUIDHeld(folderID uint64, want uint32) (uint32, error) {
	return h.stamped(folderID).NextUIDHeld(folderID, want)
}
func (h *userHandle) AllocateAndAppend(folderID uint64, m *mailbox.MessageMeta) error {
	return h.stamped(folderID).AllocateAndAppend(folderID, m)
}
func (h *userHandle) AllocateAndAppendStamped(folderID uint64, m *mailbox.MessageMeta, name func(uint32) (string, *mailbox.MaildirStamp, error)) error {
	return h.stamped(folderID).AllocateAndAppendStamped(folderID, m, name)
}
func (h *userHandle) AllocateAndAppendNamed(folderID uint64, m *mailbox.MessageMeta, name func(uint32) (string, error)) error {
	return h.stamped(folderID).AllocateAndAppendNamed(folderID, m, name)
}
func (h *userHandle) UpdateFlags(folderID uint64, uid uint32, flags, keywords []string) error {
	return h.stamped(folderID).UpdateFlags(folderID, uid, flags, keywords)
}

func (h *userHandle) AddFlags(folderID uint64, uid uint32, flags, keywords []string) error {
	return h.stamped(folderID).AddFlags(folderID, uid, flags, keywords)
}

func (h *userHandle) RemoveFlags(folderID uint64, uid uint32, flags, keywords []string) error {
	return h.stamped(folderID).RemoveFlags(folderID, uid, flags, keywords)
}

func (h *userHandle) SetFlagsDirty(folderID uint64, uid uint32, dirty bool) error {
	return h.stamped(folderID).SetFlagsDirty(folderID, uid, dirty)
}
func (h *userHandle) IndexDirFor(folder string) string { return h.ui.IndexDirFor(folder) }
func (h *userHandle) StampSizes(folderID uint64, vsizes map[uint32]uint32) (int, error) {
	return h.stamped(folderID).StampSizes(folderID, vsizes)
}
func (h *userHandle) RepairRecordTails(folderID uint64, tails map[uint32]mailbox.RecordTail) (int, error) {
	return h.stamped(folderID).RepairRecordTails(folderID, tails)
}
func (h *userHandle) SizelessUIDs(folderID uint64) ([]uint32, error) {
	return h.stamped(folderID).SizelessUIDs(folderID)
}
func (h *userHandle) RefreshFolder(folderID uint64) error {
	return h.stamped(folderID).RefreshFolder(folderID)
}
func (h *userHandle) MarkFolderCorrupt(folderID uint64) error {
	return h.stamped(folderID).MarkFolderCorrupt(folderID)
}

func (h *userHandle) ClearFolderCorrupt(folderID uint64) error {
	return h.stamped(folderID).ClearFolderCorrupt(folderID)
}
func (h *userHandle) SetAltTier(folderID uint64, filenames []string, altTier bool) error {
	return h.stamped(folderID).SetAltTier(folderID, filenames, altTier)
}
func (h *userHandle) GetPOP3UIDLsUnlocked(folderID uint64) (map[uint32]string, error) {
	return h.stamped(folderID).GetPOP3UIDLsUnlocked(folderID)
}

func (h *userHandle) KeywordsUnlocked(folderID uint64) ([]string, error) {
	return h.stamped(folderID).KeywordsUnlocked(folderID)
}

func (h *userHandle) GetMessagesUnlocked(folderID uint64, uids mailbox.SeqSet) ([]*mailbox.MessageMeta, error) {
	return h.stamped(folderID).GetMessagesUnlocked(folderID, uids)
}

func (h *userHandle) GetMessages(folderID uint64, uids mailbox.SeqSet) ([]*mailbox.MessageMeta, error) {
	return h.stamped(folderID).GetMessages(folderID, uids)
}
func (h *userHandle) CountFolder(folder string) (mailbox.FolderCount, error) {
	return h.ui.CountFolder(folder, h.traceID)
}
func (h *userHandle) FolderVSize(folderID uint64) (uint64, uint32, error) {
	return h.stamped(folderID).FolderVSize(folderID)
}
func (h *userHandle) RecomputeVSize(folderID uint64) error {
	return h.stamped(folderID).RecomputeVSize(folderID)
}
func (h *userHandle) GUIDBackfillNeeded(folderID uint64) (bool, error) {
	return h.stamped(folderID).GUIDBackfillNeeded(folderID)
}
func (h *userHandle) SetGUIDs(folderID uint64, guids map[uint32][16]byte) error {
	return h.stamped(folderID).SetGUIDs(folderID, guids)
}
func (h *userHandle) ExpungeMessage(folderID uint64, uid uint32) error {
	return h.stamped(folderID).ExpungeMessage(folderID, uid)
}
func (h *userHandle) Vanished(folderID uint64, sinceModSeq uint64) ([]uint32, bool, error) {
	return h.stamped(folderID).Vanished(folderID, sinceModSeq)
}
func (h *userHandle) VanishedGUIDs(folderID uint64, sinceModSeq uint64) ([]mailbox.ExpungedCopy, bool, error) {
	return h.stamped(folderID).VanishedGUIDs(folderID, sinceModSeq)
}
func (h *userHandle) FolderStamp(folder string) (mailbox.FolderStamp, error) {
	return h.ui.FolderStamp(folder)
}
func (h *userHandle) ExpungeFloor(folderID uint64) (uint64, error) {
	return h.stamped(folderID).ExpungeFloor(folderID)
}
func (h *userHandle) Keywords(folderID uint64) ([]string, error) {
	return h.stamped(folderID).Keywords(folderID)
}
func (h *userHandle) RenameFolder(oldName, newName string) error {
	return h.ui.RenameFolder(oldName, newName)
}
func (h *userHandle) DeleteFolder(folder string) error {
	return h.ui.DeleteFolder(folder)
}
func (h *userHandle) DeleteFolderAfter(folder string, removeStore func() error) error {
	return h.ui.DeleteFolderAfter(folder, removeStore)
}
func (h *userHandle) ClearDeleted(folder string, exists func() (bool, error)) error {
	return h.ui.ClearDeleted(folder, exists)
}
func (h *userHandle) DeleteFolderIfEmpty(folderID uint64, folder string, removeStore func() error) error {
	return h.ui.DeleteFolderIfEmpty(folderID, folder, removeStore)
}
func (h *userHandle) GetPOP3UIDLs(folderID uint64) (map[uint32]string, error) {
	return h.stamped(folderID).GetPOP3UIDLs(folderID)
}
func (h *userHandle) SavePOP3UIDLs(folderID uint64, uidls map[uint32]string) error {
	return h.stamped(folderID).SavePOP3UIDLs(folderID, uidls)
}
func (h *userHandle) ResetFolder(folderID uint64, records []*mailbox.MessageMeta) ([]mailbox.ExpungedCopy, error) {
	return h.stamped(folderID).ResetFolder(folderID, records)
}
func (h *userHandle) VirtualHeader(folderID uint64) (mailbox.VirtualHeader, bool) {
	return h.stamped(folderID).VirtualHeader(folderID)
}
func (h *userHandle) SetVirtualHeader(folderID uint64, hdr mailbox.VirtualHeader) error {
	return h.stamped(folderID).SetVirtualHeader(folderID, hdr)
}
func (h *userHandle) OptimizeIndex(folderID uint64) error {
	return h.stamped(folderID).OptimizeIndex(folderID)
}
func (h *userHandle) JournalSizes(folderID uint64) (int64, int64, error) {
	return h.stamped(folderID).JournalSizes(folderID)
}

// Close decrements the session's reference; the last one clears the state and
// removes the cache entry.
func (h *userHandle) Close() error {
	h.b.usersMu.Lock()
	ref := h.b.users[h.cacheKey]
	if ref != nil && ref.idle == nil {
		ref.refs--
		if ref.refs <= 0 {
			// release unlocks usersMu; what it hands back is closed outside it.
			closeAll(h.b.release(h.cacheKey, ref))
			return nil
		}
	}
	h.b.usersMu.Unlock()
	return nil
}

// userIndex is the per-user UserIndex implementation; each (user, folder) pair
// gets a folderState lazily on first OpenFolder and reuses it after.
type userIndex struct {
	b           *Backend
	home        string
	mailPath    string // mail root; index co-locates here when INDEX= is unset
	driver      string // mailbox driver; selects the per-folder layout
	separator   string // IMAP hierarchy separator; passed to FolderSubpath
	escapeChar  string // storage-name escape char; must match the mailbox driver or the trees diverge
	listUTF8    bool   // on-disk folder name encoding; must match the mailbox driver for the same reason
	volatileDir string // base volatile dir (empty = disabled)
	indexRoot   string // INDEX= override root (empty = co-located with mail root)
	controlRoot string // where per-user control state lives (subscriptions)
	// uidValidity hands out a value for a folder that has no past, and never
	// hands one out twice.
	uidValidity *uidvalidity.Allocator
	// folders remembers what each folder was created with, so losing a folder
	// index does not lose its identity.
	folders  *folders.Store
	username string
	lockUser string // lock keys: the user, or a shared store's name
	owner    string

	mu    sync.Mutex
	next  uint64                  // monotonic per-session folder ID counter
	open  map[uint64]*folderState // folderID → state
	byDir map[string]uint64       // index dir path → folderID (dedup OpenFolder)
	guid  guidStore               // the per-user GUID store, opened by name (#1711)

	issuedMu sync.Mutex
	issued   map[issuedUID]struct{} // handed out by AllocateUID, not yet appended
}

type issuedUID struct {
	folderID uint64
	uid      uint32
}

// folderState is one folder's fileindex in memory: mutations append to the log
// and update fs.file, and only flush() rewrites the base.
type folderState struct {
	mu sync.RWMutex

	// mapMu guards current and the reference counts on it, and nothing else:
	// no file is read while it is held. foldMu serialises the folds so N
	// readers pay for one (#1875).
	mapMu   sync.Mutex
	foldMu  sync.Mutex
	current *indexMap
	// pinned is the base image this state references (imagecache.go).
	pinned *baseImage

	// gone marks a folder deleted under this state; guarded by userIndex.mu.
	gone bool

	user     string // whose mailbox this folder is; named in every report
	folder   string // mailbox folder name (e.g. "INBOX", "Sent")
	indexDir string // <home>/<folder-relative>/
	// cacheGone counts this hold's expunged records that had a cache record.
	cacheGone   uint32
	indexPath   string // <indexDir>/yarilo.index
	volatileDir string // local dir for tmp files (empty = same as indexDir)
	// log2MaxAge is how long a fold keeps the log it folded; zero keeps none.
	log2MaxAge time.Duration
	// log2Checked is when this state last looked at the kept log's age.
	log2Checked time.Time

	// intent is why this folder is being opened. A missing index means
	// different things to the two answers.
	intent openIntent

	// fsyncOnFlush makes the next base rewrite durable before its rename, set
	// only where the only other copy is removed right after (#1524).
	fsyncOnFlush bool

	file        *mailindex.File    // the wire-format snapshot
	recs        *mailindex.Records // the records, as chunks; file holds none
	onBase      bool               // a view whose records are the base's, with no tail on them
	recordsLeft bool               // file holds the header only; the next locked use reads all
	// pending is the journal records deferred for chunks not loaded, in
	// journal order; pendingUIDs the uids they append; countersUnknown the
	// header counters they moved unseen; baseNextUID no base record reaches.
	pending         [][]byte
	pendingUIDs     map[uint32]struct{}
	countersUnknown uint8
	baseNextUID     uint32
	pendingExpunge  bool // pending holds an expunge: pendingUIDs may name gone uids
	// A view keeps pending as published; ensureRecords applies it once, under
	// pendMu, to records of its own, and every read of recs follows it.
	isView      bool
	pendMu      sync.Mutex
	applied     atomic.Bool
	loading     bool        // loadWriterRecords is running; a call from inside it returns at once
	headerFixed bool        // the header was corrected from records in memory
	keywords    keywordsHdr // parsed keyword name registry

	// flushes counts base rewrites, so a transaction can tell whether one
	// happened while it was applying its own ops (#1831).
	flushes uint64

	// lineage pairs this base with its log; folded* say which log it absorbed
	// and how far. Zero predates the extension and proves nothing.
	lineage lineageHdr

	logSize int64     // byte count of .index.log after last write/reload
	baseMod time.Time // mtime of base .index at last full reload
	// baseIdent is compared by inode+device: coarse mtime hides a same-tick
	// replace, and reload()'s fast path would trust a stale snapshot.
	baseIdent os.FileInfo
	// baseFrom is how this state took its base (open, reload, adopt, flush,
	// fresh): the label a stale base is counted under.
	baseFrom string
	// countersChecked says the header was held to the records once since the
	// state took its base: later writes move both by increments and are not
	// counted again.
	countersChecked bool

	// logFD stays open so an append costs one write(2). Callers must
	// closeFDs() before anything that replaces the file on disk.
	logFD *os.File

	// lockMethod is the transport for the lock held over a journal append.
	lockMethod filelock.Method
	// fsync says whether a journal append is made durable before it returns.
	fsync mailbox.FsyncMode
	// driver is the user's mailbox driver, the label of the journal's
	// storage metrics (#3038).
	driver string
	// journalHeld says this cycle already holds the journal; the kernel lock
	// is not re-entrant and fs.mu already orders this process (#1840).
	journalHeld bool

	// dboxHdr is the folder GUID + flags from the dbox-hdr ext.
	hdr dboxHdr

	// vsize caches the hdr-vsize aggregate, kept in step with appends and
	// expunges and self-healing when {HighestUID, MessageCount} drift.
	vsize hdrVsize

	// traceID is the calling session's correlation ID. The index is shared, so
	// it names whichever session touched the folder last.
	traceID string

	// owner is the lock owner of the session that touched this folder last,
	// stamped beside traceID, so a BUSY names the holder (#1664).
	owner string
}

// closeFDs closes logFD. Must run before anything replaces that file on disk,
// and when the folderState is evicted.
func (fs *folderState) closeFDs() {
	if fs.logFD != nil {
		_ = fs.logFD.Close()
		fs.logFD = nil
	}
}

// shouldRotate applies the triple shared with the mdbox map log: never below
// minBytes, past minAge between the two, always above maxBytes.
func shouldRotate(logSize, minBytes, maxBytes int64, sinceLastFold, minAge time.Duration) bool {
	if minBytes == 0 {
		return false // compaction disabled
	}
	if maxBytes > 0 && logSize > maxBytes {
		return true
	}
	if logSize < minBytes {
		return false
	}
	return sinceLastFold >= minAge
}

// sinceLastFold takes the base .index mtime as the time of the last fold --
// the base is rewritten exactly then, so every process reads it the same, where
// a per-descriptor stamp would be zero on each fresh open and fold a
// reconnect-per-cycle workload on its first write. Unstattable reads as
// infinitely old, so an unexaminable base folds on size alone rather than
// never.
func (fs *folderState) sinceLastFold() time.Duration {
	mod := fs.baseMod
	if mod.IsZero() {
		st, err := os.Stat(fs.indexPath)
		if err != nil {
			return time.Duration(math.MaxInt64)
		}
		mod = st.ModTime()
	}
	return time.Since(mod)
}

// compactLogIfNeeded flushes and resets the log once it crosses the thresholds.
// Errors are non-fatal; the log stays larger. Caller holds fs.mu.
func (u *userIndex) compactLogIfNeeded(fs *folderState) {
	fs.pruneKeptLogSometimesLocked()
	min := u.b.logCompactMinBytes
	if min == 0 {
		return // compaction disabled
	}
	if !shouldRotate(fs.logSize, min, u.b.logCompactMaxBytes, fs.sinceLastFold(), u.b.logCompactMinAge) {
		return
	}
	// Never flush our header if a compaction replaced the log since our reload:
	// a stale NextUID would regress the counter. Impossible under the lock.
	if fs.logFileReplaced() {
		slog.Warn("fileindex: skipping compaction, .log replaced since reload", "folder", fs.folder)
		fs.closeFDs()
		return
	}
	// Before the flush, because the floor has to be in the base this flush
	// writes: the truncate below takes the expunge records with it.
	if err := fs.stampExpungeFloorLocked(); err != nil {
		slog.Warn("fileindex: could not stamp the expunge floor; not compacting", "folder", fs.folder, "err", err)
		return
	}
	if err := fs.flush(); err != nil {
		// Non-fatal but not silent: the log grows until every open replays it
		// (#1258/#1270), and the counter is what an operator alerts on (#1285).
		metricCompactionRefused.Inc()
		slog.Warn("fileindex: log compaction flush failed; rotation is not happening for this folder",
			"folder", fs.folder, "log_size", fs.logSize, "err", err)
		return
	}
	fs.closeFDs()
	if err := rotateLog(fs.indexPath, fs.file.Header.IndexID, fs.lineage.Lineage, fs.logStartModSeq(), fs.log2MaxAge > 0); err != nil {
		slog.Warn("fileindex: log compaction truncate failed", "folder", fs.folder, "err", err)
		return
	}
	fs.logSize = 0
}

// fdMatchesFile reports whether f still refers to fi's file, by device+inode.
// Unprovable identity is "not the same file".
func fdMatchesFile(f *os.File, fi os.FileInfo) bool {
	if f == nil || fi == nil {
		return false
	}
	st, err := f.Stat()
	if err != nil || st == nil {
		return false
	}
	return os.SameFile(fi, st)
}

// logFileReplaced reports whether the on-disk .log differs by inode+device from
// the one fs.logFD holds -- another process renamed over it. Caller holds fs.mu.
func (fs *folderState) logFileReplaced() bool {
	if fs.logFD == nil {
		return false
	}
	logStat, err := os.Stat(fs.indexPath + ".log")
	if err != nil || logStat == nil {
		return false
	}
	return !fdMatchesFile(fs.logFD, logStat)
}

// indexRootDir resolves the index root: INDEX= when set, else the mail root,
// else Home.
func (u *userIndex) indexRootDir() string {
	root := u.home
	if u.mailPath != "" {
		root = u.mailPath
	}
	if u.indexRoot != "" {
		root = u.indexRoot
	}
	return root
}

// diskName is the folder as it appears on disk. The mailbox driver applies the
// same rule: two spellings is a folder neither tree finds (#1586).
func (u *userIndex) diskName(folder string) string {
	if u.listUTF8 {
		return folder
	}
	return mboxenc.ToModUTF7(folder)
}

// indexDir is the per-folder index directory: the index root joined with the
// driver's folder sub-layout, so the index mirrors the mailbox tree.
func (u *userIndex) indexDir(folder string) string {
	return filepath.Join(u.indexRootDir(), mailbox.FolderSubpathEscaped(u.driver, folder, u.diskName(folder), u.separator, u.escapeChar))
}

// folderVolatileDir returns the per-folder volatile directory when
// volatileDir is configured, or "" when disabled.
func (u *userIndex) folderVolatileDir(folder string) string {
	if u.volatileDir == "" {
		return ""
	}
	return filepath.Join(u.volatileDir, mailbox.FolderSubpathEscaped(u.driver, folder, u.diskName(folder), u.separator, u.escapeChar))
}

// withFolderROUnlocked serves a read without the cross-process lock, when the
// state on disk can prove its own consistency: the base names the log it
// absorbed and how far, and the log names the base it belongs to (see
// lineage.go). Where it cannot -- an index written before the extension -- this
// falls back to the locked path, so the weaker file format keeps the stronger
// guarantee.
//
// Only readers whose answer goes to a client may use it. A read that decides
// what to rewrite or delete stays locked: a stale answer there does not become
// visible a moment later, it decides wrongly and the write lands anyway (#1249).
func (u *userIndex) withFolderROUnlocked(folderID uint64, fn func(*folderState) error) error {
	return u.withFolderUnlocked(folderID, false, fn)
}

// withFolderHeaderUnlocked is withFolderROUnlocked for a read of the header
// alone: a view leaves the chunks a tail touched on disk (INDEX-MEMORY.md §4).
func (u *userIndex) withFolderHeaderUnlocked(folderID uint64, fn func(*folderState) error) error {
	return u.withFolderUnlocked(folderID, true, fn)
}

func (u *userIndex) withFolderUnlocked(folderID uint64, headerOnly bool, fn func(*folderState) error) error {
	whole := time.Now()
	defer func() { metricReadSeconds.Observe(time.Since(whole).Seconds()) }()

	fs, err := u.state(folderID)
	if err != nil {
		return err
	}
	if !fs.canReadUnlocked() || lockedReadsSeam {
		// Counted apart: this is the migration not having reached this folder,
		// not a read that wanted the lock.
		return u.withFolderROSite(folderID, lockSiteFallback, fn)
	}
	// One image per folder version, shared by every reader of it: the base
	// plus the log folded in once, not once per read (#647, #1809, #1875).
	reloadStart := time.Now()
	view, release, err := fs.openView()
	observeReadPart("reload", time.Since(reloadStart))
	if errors.Is(err, errBaseMoving) || errors.Is(err, mailindex.ErrBaseMoved) {
		return u.withFolderROSite(folderID, lockSiteFallback, fn)
	}
	if err != nil {
		fs.mu.RLock()
		err = fs.missingBase(err)
		fs.mu.RUnlock()
		if err == nil {
			return fn(fs)
		}
		return u.evictIfGone(folderID, fs, err)
	}
	if view.onBase {
		// Only a view the base alone holds: a handle dropping its records
		// under one with a tail would read the base whole on every write.
		fs.leaveRecordsOnDisk()
	}
	buildStart := time.Now()
	ferr := error(nil)
	if !headerOnly {
		ferr = view.ensureRecords()
	}
	if ferr == nil {
		ferr = fn(view)
	}
	observeReadPart("build", time.Since(buildStart))
	release()
	if errors.Is(ferr, mailindex.ErrBaseMoved) {
		// The base went from under a lazy load: forget it and answer from the
		// one the path names now (INDEX-MEMORY.md §4).
		fs.dropView(view)
		return u.withFolderROSite(folderID, lockSiteFallback, fn)
	}
	return ferr
}

// lockedReadsSeam is a test seam: every read takes the locked path, the
// writer's records, so a row can compare it with the views. False elsewhere.
var lockedReadsSeam bool

// canReadUnlocked reports whether this folder's files carry the pairing a
// lock-free read stands on. Per read: a folder gains it mid-session.
func (fs *folderState) canReadUnlocked() bool {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	return fs.lineage.Lineage != lineageUnknown
}

// withFolderROSite reads under a SHARED distributed lock. The one caller left
// is the fallback for an index that cannot prove its own freshness (#1809).
func (u *userIndex) withFolderROSite(folderID uint64, site string, fn func(*folderState) error) error {
	whole := time.Now()
	defer func() { metricReadSeconds.Observe(time.Since(whole).Seconds()) }()

	fs, err := u.state(folderID)
	if err != nil {
		return err
	}
	// The lock part covers every trip to the service, release included: timing
	// only the acquisition leaves that, about as costly, unnamed.
	var reloadDur time.Duration
	lockStart := time.Now()
	err = u.withDistLock(fs, true, site, func() error {
		reloadStart := time.Now()
		fs.mu.Lock()
		defer fs.mu.Unlock()
		rerr := fs.missingBase(fs.reload())
		reloadDur = time.Since(reloadStart)
		observeReadPart("reload", reloadDur)
		return rerr
	})
	observeReadPart("lock", time.Since(lockStart)-reloadDur)
	if err != nil {
		return u.evictIfGone(folderID, fs, err)
	}
	// fn only reads the in-memory snapshot; shared lock allows
	// concurrent readers without blocking writers.
	buildStart := time.Now()
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	ferr := fn(fs)
	observeReadPart("build", time.Since(buildStart))
	return ferr
}

// withFolderLock runs fn under the cross-process index lock. The HoldsResource()
// shortcut keeps an outer holder's per-message calls from deadlocking on it.
// withFolderLockSite is withFolderLock with the caller recorded.
func (u *userIndex) withFolderLockSite(fs *folderState, site string, fn func() error) error {
	return u.withDistLock(fs, false, site, func() error {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		t1 := time.Now()
		err := fn()
		slog.Debug("fileindex: lock fn",
			"user", u.username, "folder", fs.folder,
			"fn_ms", time.Since(t1).Milliseconds())
		return err
	})
}

// withDistLock takes no network lock: a second process is excluded where it
// writes, and fs.mu orders this pod's own sessions (#1840).
func (u *userIndex) withDistLock(_ *folderState, _ bool, _ string, fn func() error) error {
	return fn()
}

// withTwoFolderLocks keeps the call shape for a rename; the exclusion it once
// provided is now taken at each file that is written (#1840).
func (u *userIndex) withTwoFolderLocks(_, _ string, fn func() error) error {
	return fn()
}

// Close releases every cached folder state. The fileindex itself
func (u *userIndex) Close() error {
	u.mu.Lock()
	for _, fs := range u.open {
		fs.closeFDs()
		fs.unpinImage()
	}
	u.open = nil
	u.byDir = nil
	u.mu.Unlock()
	u.guid.mu.Lock()
	u.guid.retireLookupLocked()
	u.guid.mu.Unlock()
	return nil
}

// RenameFolder moves the index directory, taking both per-folder locks in
// lexicographic order so concurrent renames and writes cannot deadlock.
func (u *userIndex) RenameFolder(oldName, newName string) error {
	return u.withTwoFolderLocks(oldName, newName, func() error {
		oldDir := u.folderTreeDir(u.indexDir(oldName))
		newDir := u.folderTreeDir(u.indexDir(newName))
		// A child whose index lives inside its parent's directory moved with
		// the parent's rename: its directory is already there, and the rest
		// of the step still is the child's (#2929).
		if _, err := os.Stat(oldDir); err == nil {
			if err := os.MkdirAll(filepath.Dir(newDir), 0o700); err != nil {
				return fmt.Errorf("fileindex/rename: mkdir parent: %w", err)
			}
			if err := os.Rename(oldDir, newDir); err != nil {
				return fmt.Errorf("fileindex/rename %s → %s: %w", oldDir, newDir, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("fileindex/rename: %w", err)
		}
		// A session that holds the old name open is told it is gone, as for a
		// delete, instead of finding no state at all (#2929).
		u.mu.Lock()
		for id, fs := range u.open {
			if fs.folder == oldName {
				u.markGoneLocked(id, fs)
				fs.unpinImage()
			}
		}
		if u.byDir != nil {
			delete(u.byDir, u.indexDir(oldName))
		}
		u.mu.Unlock()
		// The identity moves with the folder: a rename keeps the UIDVALIDITY,
		// which is what a rename means to a client.
		if u.folders != nil {
			if err := u.folders.Rename(oldName, newName); err != nil {
				slog.Warn("fileindex: folder identity not moved with the rename",
					"user", u.username, "from", oldName, "to", newName, "err", err)
			}
		}
		return nil
	})
}

// folderTreeDir is the subtree owned solely by folder: for dbox that is
// indexDir()'s parent. Delete/Rename use it to reclaim the whole subtree.
func (u *userIndex) folderTreeDir(dir string) string {
	switch u.driver {
	case "mdbox", "sdbox", "dbox":
		return filepath.Dir(dir)
	}
	return dir
}

// DeleteFolder removes what the index keeps of a folder the store no longer
// has. Idempotent.
func (u *userIndex) DeleteFolder(folder string) error {
	return u.forgetFolder(folder, u.guidOf(folder))
}

// DeleteFolderAfter deletes the folder in the store and then here. Nothing of
// it changes before removeStore has answered, and once the store says it is
// gone it is: what stays here is logged, and goes when the name is made again
// (#3152).
func (u *userIndex) DeleteFolderAfter(folder string, removeStore func() error) error {
	// Read first: the index may sit in the directory the store removes.
	guid := u.guidOf(folder)
	if err := removeStore(); err != nil {
		return err
	}
	err := deleteStep("store")
	if err == nil {
		err = u.forgetFolder(folder, guid)
	}
	if err != nil {
		slog.Warn("fileindex: folder index left after delete", "user", u.username, "folder", folder, "err", err)
	}
	return nil
}

// ClearDeleted removes what an interrupted delete left of a folder the store
// does not have, so one made under its name starts new (RFC 3501 §6.3.4).
// exists is asked again under each hold, which a folder made meanwhile takes
// only after its directory is there.
func (u *userIndex) ClearDeleted(folder string, exists func() (bool, error)) error {
	if there, err := exists(); there || err != nil {
		return err
	}
	if fileExists(indexPathFor(u.indexDir(folder))) {
		if err := u.clearDeletedIndex(folder, exists); err != nil {
			return err
		}
	}
	if u.folders == nil {
		return nil
	}
	return u.folders.RemoveIf(folder, func() (bool, error) {
		there, err := exists()
		return !there, err
	})
}

func (u *userIndex) clearDeletedIndex(folder string, exists func() (bool, error)) error {
	drop := func() error {
		if there, err := exists(); there || err != nil {
			return err
		}
		slog.Info("fileindex: index of a deleted folder removed before its name is used again", "user", u.username, "folder", folder)
		return u.DeleteFolder(folder)
	}
	f, err := u.OpenFolder(folder, 0, "")
	if err != nil {
		// Unreadable, so nobody can hold it to write: it goes as it is.
		return drop()
	}
	err = u.withFolderSite(f.ID, lockSiteDeleteFolder, func(*folderState) error { return drop() })
	if errors.Is(err, mailbox.ErrFolderGone) {
		return nil
	}
	return err
}

// guidOf is the folder's identity in the GUID store, zero when unknown.
func (u *userIndex) guidOf(folder string) [16]byte {
	u.mu.Lock()
	for _, fs := range u.open {
		if fs.folder == folder {
			guid := fs.hdr.MailboxGUID
			u.mu.Unlock()
			return guid
		}
	}
	u.mu.Unlock()
	if f, _, err := mailindex.OpenLazy(indexPathFor(u.indexDir(folder))); err == nil {
		if ext := findExt(f.Extensions, extNameDboxHdr); ext != nil {
			if hdr, err := decodeDboxHdr(ext.HdrData); err == nil {
				return hdr.MailboxGUID
			}
		}
	}
	return [16]byte{}
}

// forgetFolder removes the folder's open states, its copies in the GUID store,
// its identity and its index directory.
func (u *userIndex) forgetFolder(folder string, guid [16]byte) error {
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		return err
	}
	u.mu.Lock()
	for id, fs := range u.open {
		if fs.folder == folder {
			u.markGoneLocked(id, fs)
		}
	}
	if u.byDir != nil {
		delete(u.byDir, u.indexDir(folder))
	}
	u.mu.Unlock()
	// A search over the account must not answer with a copy in a folder that
	// no longer exists.
	u.trackDeletedFolder(folder, guid)
	if u.folders != nil {
		if err := u.folders.Remove(folder); err != nil {
			slog.Warn("fileindex: folder identity not removed with the folder",
				"user", u.username, "folder", folder, "err", err)
		}
	}
	if err := deleteStep("record"); err != nil {
		return err
	}
	if vd := u.folderVolatileDir(folder); vd != "" {
		if err := os.RemoveAll(u.folderTreeDir(vd)); err != nil {
			slog.Warn("fileindex: volatile directory left after delete", "user", u.username, "dir", vd, "err", err)
		}
	}
	dir := u.folderTreeDir(u.indexDir(folder))
	if err := u.trashIndexDir(dir); err != nil {
		return fmt.Errorf("fileindex/delete %s: %w", dir, err)
	}
	return nil
}

// trashIndexDir deletes a folder's index tree; the index of a folder nested
// in it stays.
func (u *userIndex) trashIndexDir(dir string) error {
	root := u.indexRootDir()
	if err := mailbox.GuardDestructivePath(root, dir); err != nil {
		return err
	}
	if tree := u.folderTreeDir(u.indexDir("")); tree != u.indexDir("") {
		return mailbox.RemoveDboxFolder(tree, dir, mailbox.IsDboxMarkerDir)
	}
	defer mailbox.EmptyTrash(root)
	return mailbox.MoveToTrash(root, dir)
}

// deleteStep runs after each step of a delete; an error stops it there, as a
// crash would. Test seam.
var deleteStep = func(string) error { return nil }

// DeleteFolderIfEmpty deletes the folder, store and index, only while its
// index holds no message, reading the count under the hold every append
// takes: an append before it is counted and refuses the delete, one after it
// finds the folder gone (#2838).
func (u *userIndex) DeleteFolderIfEmpty(folderID uint64, folder string, removeStore func() error) error {
	return u.withFolderSite(folderID, lockSiteDeleteFolder, func(fs *folderState) error {
		if fs.file.Header.MessagesCount > 0 {
			return mailbox.ErrFolderNotEmpty
		}
		if p := deleteHeldPause.Load(); p != nil {
			(*p)(folder)
		}
		return u.DeleteFolderAfter(folder, removeStore)
	})
}

// deleteHeldPause runs inside DeleteFolderIfEmpty's hold, after the count,
// for a test that saves into the folder there.
var deleteHeldPause atomic.Pointer[func(folder string)]

// PauseDeleteHeldForTest makes DeleteFolderIfEmpty call f inside its hold,
// after the count and before the removal; nil stops it. Tests only.
func PauseDeleteHeldForTest(f func(folder string)) {
	if f == nil {
		deleteHeldPause.Store(nil)
		return
	}
	deleteHeldPause.Store(&f)
}

// ---- internal helpers shared across folder.go + legacy.go ----

// Flag bits mirroring mailindex.MailFlag, kept as their own constants for
// grep-ability and against a future rename there.
const (
	flagAnswered = uint8(mailindex.FlagAnswered)
	flagFlagged  = uint8(mailindex.FlagFlagged)
	flagDeleted  = uint8(mailindex.FlagDeleted)
	flagSeen     = uint8(mailindex.FlagSeen)
	flagDraft    = uint8(mailindex.FlagDraft)
)

// imapFlagsToIndex converts an IMAP flag list to the per-record
// flag byte used in mail-index records.
func imapFlagsToIndex(flags []string) uint8 {
	var b uint8
	for _, f := range flags {
		switch f {
		case `\Answered`:
			b |= flagAnswered
		case `\Flagged`:
			b |= flagFlagged
		case `\Deleted`:
			b |= flagDeleted
		case `\Seen`:
			b |= flagSeen
		case `\Draft`:
			b |= flagDraft
		}
	}
	return b
}

// indexFlagsToIMAP is the inverse: per-record flag byte → IMAP
// flag list (stable order, useful for tests).
func indexFlagsToIMAP(b uint8) []string {
	return imapFlagSets[b&(flagAnswered|flagFlagged|flagDeleted|flagSeen|flagDraft)]
}

// imapFlagSets is every set of system flags as one shared, read-only slice, by
// the record's flag bits: one per record was a fifth of a walk (#2661). Their
// capacity is their length, so a caller that appends gets a copy.
var imapFlagSets = func() (out [256][]string) {
	order := []struct {
		bit  uint8
		name string
	}{{flagAnswered, `\Answered`}, {flagFlagged, `\Flagged`}, {flagDeleted, `\Deleted`}, {flagSeen, `\Seen`}, {flagDraft, `\Draft`}}
	for set := 1; set < 256; set++ {
		var f []string
		for _, o := range order {
			if uint8(set)&o.bit != 0 {
				f = append(f, o.name)
			}
		}
		if f != nil {
			out[set] = f[:len(f):len(f)]
		}
	}
	return out
}()

// newFolderGUID is the GUID a folder created now gets.
func (u *userIndex) newFolderGUID() [16]byte {
	if u.b.guidSource != nil {
		return u.b.guidSource()
	}
	return generateGUID()
}

// generateGUID returns a fresh random 16-byte folder GUID.
// Used on first OpenFolder when no on-disk dbox-hdr exists.
func generateGUID() [16]byte {
	var g [16]byte
	_, _ = rand.Read(g[:])
	return g
}

// On-disk filenames: yarilo writes the native names, and legacy canonical ones
// are read once at OpenFolder and renamed in place.
const (
	IndexFileName          = "yarilo.index"
	IndexLogFileName       = "yarilo.index.log"
	LegacyIndexFileName    = "dovecot.index"
	LegacyIndexLogFileName = "dovecot.index.log"
)

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func indexPathFor(indexDir string) string { return filepath.Join(indexDir, IndexFileName) }

// namesPath is the .names sidecar path for an index directory.

// errForeignIndexPresent says the legacy-named index is another
// implementation's. Not a failure: the caller's driver decides what it means.
var errForeignIndexPresent = errors.New("the legacy-named index is another implementation's")

// removeForeignIndexFiles unlinks the derived index files another
// implementation left in a maildir folder -- a maildir is served from its own
// files, so their index says nothing we need, and leaving it lets their tools
// read it as current. Their keyword file stays: it is the only record of what
// the letters in a filename mean until we write our own (#1600, #1601).
// Failures are logged, not returned -- a leftover that cannot be unlinked must
// not turn tidying into an outage.
func removeForeignIndexFiles(indexDir string) {
	for _, name := range []string{
		LegacyIndexFileName,
		LegacyIndexLogFileName,
		"dovecot.index.log.2",
		"dovecot.index.cache",
	} {
		path := filepath.Join(indexDir, name)
		if err := os.Remove(path); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				slog.Warn("fileindex: could not remove a foreign index file", "path", path, "err", err)
			}
			continue
		}
		slog.Info("fileindex: removed a foreign index file a maildir folder does not need", "path", path)
	}
}

// migrateLegacyFilenames renames legacy canonical filenames to native ones,
// atomically and idempotently. Errors only on a partial rename.
func migrateLegacyFilenames(indexDir string) error {
	// Only ours: those are another implementation's current names, and renaming
	// on the name alone moves their index somewhere they cannot find (#1574).
	if legacyIndex := filepath.Join(indexDir, LegacyIndexFileName); fileExists(legacyIndex) &&
		looksForeign(legacyIndex) {
		return errForeignIndexPresent
	}
	pairs := []struct{ legacy, native string }{
		{LegacyIndexFileName, IndexFileName},
		{LegacyIndexLogFileName, IndexLogFileName},
	}
	for _, p := range pairs {
		legacyPath := filepath.Join(indexDir, p.legacy)
		nativePath := filepath.Join(indexDir, p.native)
		if _, err := os.Stat(nativePath); err == nil {
			continue
		}
		if _, err := os.Stat(legacyPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("fileindex/migrate: stat %s: %w", legacyPath, err)
		}
		if err := os.Rename(legacyPath, nativePath); err != nil {
			// A concurrent opener may have renamed this pair; the loser sees
			// ENOENT, and nativePath existing means it is already done.
			if errors.Is(err, os.ErrNotExist) {
				if _, statErr := os.Stat(nativePath); statErr == nil {
					continue
				}
			}
			return fmt.Errorf("fileindex/migrate: rename %s → %s: %w", legacyPath, nativePath, err)
		}
	}
	return nil
}

// ensureLogStub writes an empty .log if none exists: the canonical reader fails
// hard when .index is present without it, even though Recreate never appends.
func ensureLogStub(indexPath, volatileDir string, indexID, lineage uint32, initial uint64) error {
	logPath := indexPath + ".log"
	if _, err := os.Stat(logPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("fileindex/log stub: stat: %w", err)
	}
	if volatileDir != "" {
		if err := os.MkdirAll(volatileDir, 0o700); err != nil {
			return fmt.Errorf("fileindex/log stub: mkdir volatile: %w", err)
		}
	}
	tmp := sidecarTmpPath(logPath, volatileDir)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("fileindex/log stub: create: %w", err)
	}
	// The stub announces the base it belongs to: carrying the old constant it
	// would pair with nothing, leaving the folder unprovable until an append.
	hdr := mailindex.NewLogHeader(indexID, lineage, uint32(nowUnix()))
	hdr.InitialModSeq = initial
	if err := hdr.Encode(f); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("fileindex/log stub: encode header: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("fileindex/log stub: close: %w", err)
	}
	if err := sidecarCommit(tmp, logPath, volatileDir); err != nil {
		return fmt.Errorf("fileindex/log stub: rename: %w", err)
	}
	return nil
}

// debugLog wraps slog.Debug so tests can quiet the package by raising the
// default level. A free function, so no receiver allocation.
func debugLog(msg string, kv ...any) { slog.Debug("fileindex: "+msg, kv...) }

// Cache-pair surface (#1030), forwarded like every other folder verb so the
// interface assertion in the IMAP layer sees it on the handle sessions hold.
func (h *userHandle) CachePairIdentity(folderID uint64) (uint32, uint32, bool, error) {
	return h.stamped(folderID).CachePairIdentity(folderID)
}

func (h *userHandle) CachePath(folderID uint64) (string, error) {
	return h.stamped(folderID).CachePath(folderID)
}

func (h *userHandle) SetCacheOffsets(folderID uint64, stamps map[uint32]mailbox.CacheStamp) error {
	return h.stamped(folderID).SetCacheOffsets(folderID, stamps)
}

// PurgeCache forwards the cache purge (#1030) like every other folder verb.
func (h *userHandle) PurgeCache(folderID uint64) (int, int64, error) {
	return h.stamped(folderID).PurgeCache(folderID)
}

func (h *userHandle) PurgeCacheIfDue(folderID uint64) error {
	return h.stamped(folderID).PurgeCacheIfDue(folderID)
}

// EnsureCacheExtension forwards the lazy add (#1184).
func (h *userHandle) EnsureCacheExtension(folderID uint64) (uint32, uint32, error) {
	return h.stamped(folderID).EnsureCacheExtension(folderID)
}

// BumpCacheGeneration forwards the generation bump (#1184).
func (h *userHandle) BumpCacheGeneration(folderID uint64) (uint32, error) {
	return h.stamped(folderID).BumpCacheGeneration(folderID)
}

// AdoptForeignNames satisfies mailbox.ForeignNameAdopter. On the handle as well
// as on the index, because callers hold the handle.
func (h *userHandle) AdoptForeignNames() error { return h.ui.AdoptForeignNames() }

// StopDeleteAfterForTest makes a folder's delete stop after step ("store" or
// "record"), as a crash there would; the returned function ends it. Tests only.
func StopDeleteAfterForTest(step string, err error) func() {
	old := deleteStep
	deleteStep = func(s string) error {
		if s == step {
			return err
		}
		return nil
	}
	return func() { deleteStep = old }
}
