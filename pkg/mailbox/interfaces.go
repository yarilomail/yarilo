package mailbox

import (
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"time"
)

// ErrCorruptStorage is wrapped by a driver's read path when a message's backing
// storage is missing, truncated or malformed. Callers detect it via errors.Is and
// mark the folder for a rebuild on next open. Transient I/O errors (EIO, timeouts)
// must NOT be wrapped with it.
var ErrCorruptStorage = errors.New("mailbox: corrupt message storage")

// ErrExpunged is a read of a message whose storage another session already
// reclaimed: gone, not corrupt, so nothing is marked for a rebuild.
var ErrExpunged = errors.New("mailbox: message expunged")

// FlagWriter records a message's flag state where the storage keeps it, and
// returns the name the message now has.
//
// One point, not three: a driver that keeps flags outside the index has to be
// told once, with the whole set, after the index has settled it. Kept off the
// core UserMailbox interface -- the dbox drivers do not implement it, because
// there the flags live in the index by design and the reference does the same.
//
// Maildir is the driver that needs it. A maildir keeps flags in the filename so
// the store describes itself: rebuild the index from the directory and the
// state comes back. A flag change that never reaches the name breaks that --
// the rebuild returns the state each message had when it was delivered, in our
// own store, with no other implementation involved (#1601).
type FlagWriter interface {
	// WriteFlags renames the message to carry flags and keywords, and returns
	// its new filename. The name is unchanged when nothing about it changes,
	// and the caller records whatever comes back.
	WriteFlags(folder, filename string, flags, keywords []string) (string, error)
}

// ErrUIDSpaceInUse says a folder already holds messages, so its UID space is one
// a session may have seen and is not open to being replaced.
//
// Not a failure at the call site: a caller adopting a store asks about every
// folder it opens, and most of them are ordinary folders with mail in them.
var ErrUIDSpaceInUse = errors.New("the folder already holds messages")

// UIDSpaceAdopter takes a folder's UID space from what a store already records
// rather than minting a fresh one. Kept off the core UserIndex interface, like
// CorruptionMarker: callers type-assert.
//
// For adopting a store another implementation wrote. A client reconnecting over
// the same mailbox keeps its cache only if both the UIDVALIDITY and the UIDs are
// the ones it saw; a fresh UID space makes it refetch everything, which costs
// what a migration over IMAP costs.
type UIDSpaceAdopter interface {
	// AdoptUIDSpace sets the folder's UIDVALIDITY and next UID. It must refuse a
	// folder that already holds messages: rewriting the UID space under a
	// mailbox somebody is already reading is the one thing UIDVALIDITY exists to
	// prevent.
	AdoptUIDSpace(folderID uint64, uidValidity, nextUID uint32) error
}

// UIDSpaceAligner brings a folder's UID space in line with what its store names.
type UIDSpaceAligner interface {
	// AlignUIDSpace takes the store's space: adopted when empty, records dropped
	// on another UIDVALIDITY, next uid raised; a zero uidValidity only raises it.
	AlignUIDSpace(folderID uint64, uidValidity, nextUID uint32) (current uint32, reset bool, err error)
}

// NextUIDReader reads a folder's next uid as a writer deciding on it sees it,
// whenever it is below want.
type NextUIDReader interface {
	NextUIDHeld(folderID uint64, want uint32) (uint32, error)
}

// UIDSpaceAligningStore is a store that names its own UID space, aligned with the
// index before a uid is handed out; it answers the index's UIDVALIDITY after.
type UIDSpaceAligningStore interface {
	AlignUIDSpace(idx UserIndex, folderID uint64, folder string) (uint32, error)
	// AlignUIDSpaceHeld is AlignUIDSpace inside the store's save section.
	AlignUIDSpaceHeld(idx UserIndex, folderID uint64, folder string) (uint32, error)
}

// DeleteSectioner removes a folder under the store's hold that every save to
// it takes, so a save lands before the removal or fails after it (#2838).
// remove deletes the folder on disk and is called only inside fn.
type DeleteSectioner interface {
	DeleteSection(folder string, fn func(remove func() error) error) error
}

// EmptyFolderDeleter is an index that deletes a folder only while it holds no
// message: the count is read and the folder removed under the folder's write
// hold, which every append takes, so a record appended before the check is
// seen and one after it finds the folder gone (#2838). removeStore deletes
// the store's folder inside that hold.
type EmptyFolderDeleter interface {
	DeleteFolderIfEmpty(folderID uint64, folder string, removeStore func() error) error
}

// AfterStoreDeleter is an index that reads what it needs of a folder, has the
// store delete it, and then forgets it; a failed removeStore changes nothing.
type AfterStoreDeleter interface {
	DeleteFolderAfter(folder string, removeStore func() error) error
}

// DeletedClearer is an index that removes what an interrupted delete left of a
// folder exists says the store does not have.
type DeletedClearer interface {
	ClearDeleted(folder string, exists func() (bool, error)) error
}

// ErrFolderNotEmpty is a folder that held messages when its delete looked.
var ErrFolderNotEmpty = errors.New("mailbox: folder is not empty")

// SaveSectioner runs a save's naming and record under the store's own locks,
// taken before the index journal so a row is never visible without its record
// in another process (#2184).
type SaveSectioner interface {
	SaveSection(folder string, fn func() error) error
	// AssignUIDHeld is UIDNamer.AssignUID for a caller inside the section.
	AssignUIDHeld(folder, saved string, uid uint32) (string, error)
}

// ReceivedStamper puts a named message's INTERNALDATE on its file, where a
// file-per-message store's rebuild reads it back (#2175).
type ReceivedStamper interface {
	StampReceived(folder, name string, when time.Time) error
}

// ErrUIDInUse says the folder already holds a record for this uid.
var ErrUIDInUse = errors.New("the folder already holds this uid")

// ErrUIDNotIssued says a record was offered under a uid below the folder's
// next one that this process did not hand out: a uid the folder gave up once
// stays given up (RFC 9051 §2.3.1.1).
var ErrUIDNotIssued = errors.New("the uid is below the folder's next uid and was not handed out for this record")

// ErrUIDSpaceFull says the folder has handed out its last uid: uids stay below
// 2^32-1, as the reference keeps them, and a new UIDVALIDITY starts another
// space.
var ErrUIDSpaceFull = errors.New("the folder has no uid left to hand out")

// MaxUID is the highest uid a record may carry.
const MaxUID = 1<<32 - 2

// UIDReleaser takes back a uid AllocateUID handed out whose record will never
// be appended, so the index stops holding it open for one.
type UIDReleaser interface {
	ReleaseUID(folderID uint64, uid uint32)
}

// ReleaseUID releases uid through idx when the index keeps such uids.
func ReleaseUID(idx UserIndex, folderID uint64, uid uint32) {
	if r, ok := idx.(UIDReleaser); ok {
		r.ReleaseUID(folderID, uid)
	}
}

// GUIDRecord is one copy of one message, as the per-user GUID store keeps it:
// the id a JMAP client names, and where that copy lives (INTERNALS.md §35).
type GUIDRecord struct {
	GUID [16]byte
	// FolderGUID, never a number: a folder's id is assigned per process, so a
	// number recorded today names a different folder tomorrow.
	FolderGUID   [16]byte
	UID          uint32
	Flags        uint32
	InternalDate int64
	CID          uint64 // reserved for JMAP Thread; zero until then
}

// GUIDStoreRebuilder writes the per-user GUID store from what the folders say.
// The store is derived, so this is what repairs it (#1711).
type GUIDStoreRebuilder interface {
	// RebuildGUIDStore writes the store from these folders, holding it from the
	// first read to the write, and marks it whole; it returns the copies written.
	RebuildGUIDStore(folderIDs []uint64) (int, error)
}

// GUIDResolver answers where a message id lives, from the per-user GUID store
// rather than from a walk of the folders (#1711).
type GUIDResolver interface {
	// GUIDCopies returns every copy recorded for these GUIDs. An empty answer
	// means the store says nothing, not that the message does not exist.
	GUIDCopies(guids [][16]byte) ([]GUIDRecord, error)
	// GUIDStoreComplete is true once a rebuild made the store whole and none of
	// these folders has missed a command since; then no copy means none exists.
	GUIDStoreComplete(folderIDs []uint64) (bool, error)
}

// MaildirStamp is what a folder's directories and uid list looked like when the
// index was written, in the reference's layout.
type MaildirStamp struct {
	NewCheckTime, NewMtime, NewMtimeNsecs uint32
	CurCheckTime, CurMtime, CurMtimeNsecs uint32
	UIDListMtime, UIDListMtimeNsecs       uint32
	UIDListSize                           uint32
}

// SameList says whether two stamps describe the same uid list, whatever they
// say of the directories.
func (s MaildirStamp) SameList(o MaildirStamp) bool {
	return s.UIDListMtime == o.UIDListMtime && s.UIDListMtimeNsecs == o.UIDListMtimeNsecs && s.UIDListSize == o.UIDListSize
}

// HasDirs says whether the stamp records the directories at all: a stamp with
// the list alone leaves what was recorded of them in place.
func (s MaildirStamp) HasDirs() bool {
	return s.NewMtime != 0 || s.CurMtime != 0 || s.NewCheckTime != 0 || s.CurCheckTime != 0
}

// MaildirStamped is an index that keeps that stamp, so opening a folder can ask
// one stat whether the uid list is the one the index was built from.
type MaildirStamped interface {
	MaildirStamp(folderID uint64) (MaildirStamp, bool)
	SetMaildirStamp(folderID uint64, s MaildirStamp) error
}

// RenameStamped is an index that keeps when a folder was last renamed, in
// Unix seconds, as the reference's last-rename-stamp: an expunge rule counts
// a message's age from it when it is later than the save.
type RenameStamped interface {
	RenameStamp(folderID uint64) (uint32, bool)
	SetRenameStamp(folderID uint64, at uint32) error
}

// OldestReader reads a folder's first n records in uid order, the oldest
// saves, without reading the rest.
type OldestReader interface {
	OldestMessages(folderID uint64, n int) ([]*MessageMeta, error)
}

// DirTimes is when a maildir folder's new/ and cur/ last changed, to the
// nanosecond; a directory not there reads as zero.
type DirTimes struct {
	NewSec, NewNsec, CurSec, CurNsec uint32
}

// DirTimer is a store that reports a folder's DirTimes.
type DirTimer interface {
	DirTimes(folder string) DirTimes
}

// DirCarrier is an index that moves its recorded directory times from pre to
// post, for each directory that still reads pre: a write of ours carries the
// stamp, and one that finds another time there leaves it for a walk.
type DirCarrier interface {
	CarryDirTimes(folderID uint64, pre, post DirTimes) error
}

// DirCarryTx is a transaction that carries the stamp in its own commit.
type DirCarryTx interface {
	CarryDirTimes(pre, post DirTimes)
}

// SyncClock is the time folder syncs decide and stamp by. Test seam: a row
// moves it past the dirty window instead of sleeping.
var SyncClock = time.Now

// IndexSyncChecker is a store that answers, from the index's stamp and one
// stat per directory, whether a folder needs no walk: the stamp is shared by
// every process, so one walk serves them all (#2661).
type IndexSyncChecker interface {
	// dirty says the folder is settled now but changed within its check's
	// tick, so it is walked again once the window has passed.
	SyncedPerIndex(idx UserIndex, folderID uint64, folder string, now time.Time) (synced, dirty bool)
}

// VirtualBacking is one folder a virtual mailbox draws from. Keyed by GUID, so
// a rename keeps the mapping (#1995); the name is for reading, not matching.
type VirtualBacking struct {
	ID            uint32
	GUID          [16]byte
	Name          string
	UIDValidity   uint32
	NextUID       uint32
	HighestModSeq uint64
}

// VirtualHeader is what a virtual mailbox's index says about the set it holds
// (the reference's virtual index header).
type VirtualHeader struct {
	// ChangeCounter rises with each write, so a reader can tell the header it
	// read from one written since.
	ChangeCounter uint32
	// HighestBackingID is never reused: a record written before a folder left
	// must not read as one that joined afterwards.
	HighestBackingID uint32
	// SearchCRC32 covers the configuration's rules; a different value means
	// the set is defined differently, so the mailbox is rebuilt, not extended.
	SearchCRC32 uint32
	Backing     []VirtualBacking
}

// AssignBacking returns the id this folder already holds, or the next one.
func (h *VirtualHeader) AssignBacking(guid [16]byte, name string, uidValidity uint32) uint32 {
	for i := range h.Backing {
		if h.Backing[i].GUID == guid {
			h.Backing[i].Name = name
			h.Backing[i].UIDValidity = uidValidity
			return h.Backing[i].ID
		}
	}
	h.HighestBackingID++
	h.Backing = append(h.Backing, VirtualBacking{
		ID: h.HighestBackingID, GUID: guid, Name: name, UIDValidity: uidValidity,
	})
	return h.HighestBackingID
}

// BackingByGUID is what the header last saw of the folder with this GUID.
func (h *VirtualHeader) BackingByGUID(guid [16]byte) (VirtualBacking, bool) {
	for _, b := range h.Backing {
		if b.GUID == guid {
			return b, true
		}
	}
	return VirtualBacking{}, false
}

// StampBacking records the folder state a pass read, so the next pass can
// tell a folder that did not move (as the reference does).
func (h *VirtualHeader) StampBacking(id, nextUID uint32, highestModSeq uint64) {
	for i := range h.Backing {
		if h.Backing[i].ID == id {
			h.Backing[i].NextUID, h.Backing[i].HighestModSeq = nextUID, highestModSeq
			return
		}
	}
}

// NeedsRebuild says the configuration no longer describes what was indexed.
func (h *VirtualHeader) NeedsRebuild(crc uint32) bool { return h.SearchCRC32 != crc }

// VirtualIndexed is an index that keeps a virtual mailbox's own header.
type VirtualIndexed interface {
	VirtualHeader(folderID uint64) (VirtualHeader, bool)
	SetVirtualHeader(folderID uint64, h VirtualHeader) error
}

// UIDAddressable is a driver that finds a message from the record itself: the
// name is derived from what the folder records, not kept beside it (#1700).
type UIDAddressable interface {
	// OpenRecord returns the message body. Caller closes.
	OpenRecord(folder string, m *MessageMeta) (io.ReadCloser, error)
	// RecordPath names the message for the operations that take a name --
	// copy, move, remove -- which stay the driver's own vocabulary.
	RecordPath(folder string, m *MessageMeta) (string, error)
}

// LockNamer is a store whose lock keys name something other than the user: a
// shared store with no owner is one store for all who open it (#2598).
type LockNamer interface {
	LockUser() string
}

// LockUserOf is the name box's store keys its locks and events with, or user
// when the store keeps no name of its own: a shared store's events reach
// every user's sessions on it (#2600).
func LockUserOf(box Box, user string) string {
	if box == nil {
		return user
	}
	if ln, ok := Driver(box.Store()).(LockNamer); ok && ln.LockUser() != "" {
		return ln.LockUser()
	}
	return user
}

// RawBody is a stored body exactly as it lies on disk: still encrypted when it
// was saved so, with its line ends untouched.
type RawBody interface {
	io.ReaderAt
	io.Closer
	Size() int64
}

// RawReader reads a record's stored bytes, which Fetch and OpenRecord never
// return: they decrypt and serve bare LF as CRLF (#2582). For re-encryption,
// which must write back the bytes it read.
type RawReader interface {
	RawRecord(folder string, m *MessageMeta) (RawBody, error)
}

// BodyRewrite is how a record's stored body is replaced.
type BodyRewrite struct {
	// Fill writes the new stored body from the old one; it returns the
	// plaintext's length and whether what it wrote is sealed.
	Fill func(src RawBody, dst io.Writer) (plainLen int64, sealed bool, err error)
	// Verify reads the written body back before it replaces the old one.
	Verify func(written RawBody) error
	// Recorded asks the index, under the driver's lock, whether the record
	// still stands; nil for a driver whose lock already answers it.
	Recorded func() (bool, error)
}

// ErrRecordChanged is a rewrite given up because the record's file changed
// between the read and the replace; the file is left as it was.
var ErrRecordChanged = errors.New("mailbox: the record changed during the rewrite")

// ErrRecordBusy is a rewrite that could not get the record's lock within its
// bound; the file is left as it was, for a rerun.
var ErrRecordBusy = errors.New("mailbox: the record stayed busy for the rewrite")

// RecordRewriter replaces a record's stored body under its own name, with its
// sizes, identity and date unchanged, after Verify has passed.
type RecordRewriter interface {
	RewriteRecord(folder string, m *MessageMeta, rw BodyRewrite) error
	// SweepRewriteTemps removes the temp files of rewrites that died, older
	// than age, and returns how many went.
	SweepRewriteTemps(folder string, age time.Duration) (int, error)
}

// StoreRewrite is a re-encryption of a store whose messages share files.
type StoreRewrite struct {
	// Needs says whether a record's stored body is to be rewritten.
	Needs func(RawBody) (bool, error)
	// Body rewrites one record; Recorded is not used, the map answers it.
	Body BodyRewrite
	// File reports each file the pass took: records rewritten, records
	// carried over as they were, and why the file was left, if it was.
	File func(FileRewrite)
	// Stop is asked before each file; an error ends the pass with it.
	Stop func() error
	// Pick, when set, chooses each record's rewrite by the folder its
	// trailer names and the references it has (MAILCRYPT §14.9); ok false
	// carries the record over as it is. Needs and Body are not used then.
	Pick func(storageKey uint32, folder string, refs int) (needs func(RawBody) (bool, error), body BodyRewrite, ok bool)
	// LeftoverAge sweeps, before the pass, the rewrite's own temp files
	// older than it: what a pass killed between its holds left. Zero sweeps
	// nothing; no storage file is ever swept.
	LeftoverAge time.Duration
}

// FileRewrite is one shared file's outcome.
type FileRewrite struct {
	FileID    uint32
	Rewritten int
	Copied    int
	// Err leaves the file as it was: ErrRecordChanged when the map moved
	// under it, a Fill or Verify error naming the record otherwise.
	Err error
	// Record is the storage key of the record Err is about, when one is.
	Record uint32
}

// StoreRewriter rewrites such a store one file at a time.
type StoreRewriter interface {
	RewriteStore(rw StoreRewrite) error
}

// UnreferencedRawReader is a store that keeps messages no folder refers to
// (mdbox records with no references, until purge).
type UnreferencedRawReader interface {
	RawUnreferenced(fn func(storageKey uint32, b RawBody) error) error
}

// StorageKeyer is a driver whose messages have a storage key of their own: the
// mdbox map_uid, which the mailbox index carries per record as the reference does.
type StorageKeyer interface {
	// StorageKey reads the key out of what Save returned for this message.
	StorageKey(folder, filename string) (mapUID, saveDate uint32, ok bool)
}

// UIDNamer is a driver whose file name is the uid: the name cannot be settled
// until the uid is, so a save leaves a temp file and this renames it.
type UIDNamer interface {
	// AssignUID renames the file a save left under tempName to the name uid
	// gives it, and returns that name. Called inside the caller's own cycle.
	AssignUID(folder, tempName string, uid uint32) (string, error)
}

// NamingAppender allocates a uid and settles the message's name in one cycle:
// two cycles would take the folder key twice for one APPEND.
type NamingAppender interface {
	// AllocateAndAppendNamed assigns the uid, calls name with it, records the
	// answer as the message's filename, and appends -- all under one hold.
	AllocateAndAppendNamed(folderID uint64, m *MessageMeta, name func(uid uint32) (string, error)) error
}

// StampingAppender is a NamingAppender that also records, in the same hold,
// the stamp of the uid list the naming left: the next save then need not read
// the list for its UID space (#2643).
type StampingAppender interface {
	AllocateAndAppendStamped(folderID uint64, m *MessageMeta, name func(uid uint32) (string, *MaildirStamp, error)) error
}

// DirCarry is a write's directory times either side of it: the stamp moves
// from Pre to Post where it still reads Pre (see DirCarrier).
type DirCarry struct{ Pre, Post DirTimes }

// CarryingAppender is a StampingAppender whose naming also reports the
// directory times its save moved, carried in the append's own journal write:
// a hold of its own would load a large folder's records for one delivery.
type CarryingAppender interface {
	AllocateAndAppendCarried(folderID uint64, m *MessageMeta, name func(uid uint32) (string, *MaildirStamp, *DirCarry, error)) error
}

// AppendedListStamper is a driver that knows the stamp of its uid list after
// the row it just appended, when that row is all that changed since the list
// last agreed with the index.
type AppendedListStamper interface {
	AppendedListStamp(folder string) (MaildirStamp, bool)
}

// StaleTemp is when a body a save left behind stops meaning "in flight" and
// starts meaning "died": one value, so every driver sweeps alike (#1736).
const StaleTemp = 24 * time.Hour

// FolderRefresher re-reads a folder from disk. A sync that imports what its own
// snapshot does not hold must decide on the folder, not on its snapshot (#1739).
type FolderRefresher interface {
	RefreshFolder(folderID uint64) error
}

// RecordSizer answers a message's sizes from where its driver keeps them: a
// maildir name carries both, a dbox record already holds them (#1726).
type RecordSizer interface {
	RecordSize(folder string, m *MessageMeta) (size, vsize uint32, err error)
}

// SizelessLister names the records carrying no virtual size, so the driver that
// keeps the size elsewhere can fill them (#1728).
type SizelessLister interface {
	SizelessUIDs(folderID uint64) ([]uint32, error)
}

// FolderCount is what a quota count needs of one folder, taken from one read
// of its index: the folder, its aggregate virtual size and message count, and
// the records that sum cannot vouch for yet (#2722).
type FolderCount struct {
	Folder   *Folder
	VSize    uint64
	Messages uint32
	// Sizeless is read only with the rest in one read; SizelessListed says
	// it was, so a caller that fills them need not list them again.
	Sizeless       []uint32
	SizelessListed bool
}

// FolderCounter answers a FolderCount by folder name in one read, where opening,
// sizing and listing the sizeless records would read the index three times.
type FolderCounter interface {
	CountFolder(folder string) (FolderCount, error)
}

// SizeStamper writes a virtual size into records that carry none, for the pass
// that recovered the names those sizes were kept beside (#1728).
type SizeStamper interface {
	StampSizes(folderID uint64, vsizes map[uint32]uint32) (int, error)
}

// RecordTail is the half of a record that follows its storage key: what an
// operator repair rebuilds from the message itself.
type RecordTail struct {
	MapUID   uint32
	SaveDate uint32
	VSize    uint32
	GUID     [16]byte
}

// TailRepairer overwrites those fields for the named records. Unlike a stamp it
// replaces what is there, so only an explicit operator pass calls it (#1770).
type TailRepairer interface {
	RepairRecordTails(folderID uint64, tails map[uint32]RecordTail) (int, error)
}

// FlagsDirtyMarker records that a message's flags have not reached storage. A
// driver that keeps flags in the file name sets it when the rename fails.
type FlagsDirtyMarker interface {
	SetFlagsDirty(folderID uint64, uid uint32, dirty bool) error
}

// CorruptionMarker is an optional capability of an IndexBackend handle that
// persists a per-folder "needs rebuild" marker so a corrupt message detected on
// one read triggers a heal on the next open. Kept off the core UserIndex interface;
// callers type-assert. The marker is exposed read-side as Folder.Fsckd.
type CorruptionMarker interface {
	// MarkFolderCorrupt sets the marker. Idempotent.
	MarkFolderCorrupt(folderID uint64) error
	// ClearFolderCorrupt clears the marker, under the mailbox lock after the heal
	// and by the operator rebuild endpoint.
	ClearFolderCorrupt(folderID uint64) error
}

// ExpungedCopy names an expunged record: the uid it held and the message it
// was, for a search retract (#1986) or a JMAP change list.
type ExpungedCopy struct {
	UID  uint32
	GUID [16]byte
}

// ReactiveHealer is a driver that can self-heal a folder whose index references
// missing/corrupt storage. Only such drivers may have a folder flagged corrupt;
// a driver that cannot heal would strand the folder with nothing to clear the marker.
type ReactiveHealer interface {
	// HealCorruptFolder repairs folder and returns the UIDs it expunged (records
	// whose backing message vanished), so the caller can invalidate their FTS
	// documents.
	HealCorruptFolder(box Box, idx UserIndex, folder *Folder) ([]ExpungedCopy, error)
}

// CanReactiveHeal reports whether box can self-heal corruption. Marking a folder
// corrupt must be gated on this: flag only what something will later clear.
func CanReactiveHeal(box any) bool {
	if um, ok := box.(UserMailbox); ok {
		box = Driver(um)
	}
	_, ok := box.(ReactiveHealer)
	return ok
}

// FolderAgnosticStorage marks a driver whose Scan enumerates storage-wide (not
// per-folder) records, such as mdbox where messages are shared across folders. A
// per-folder rebuild is unsafe for such a driver - it would import every stored
// message into the target folder with fresh UIDs - so it needs a dedicated
// storage-wide rebuild and the per-folder endpoint must reject it.
type FolderAgnosticStorage interface {
	FolderAgnosticScan() bool
}

// HeldScanner is a store whose files carry flags that its writers change by
// renaming. ScanHeld scans folder holding the lock those writers take, and
// runs fn on the scan before releasing it: what fn writes to the index from
// the scan is what the files said while no writer could rename one (#2957).
type HeldScanner interface {
	ScanHeld(folder string, fn func([]ScanRecord) error) error
}

// StorageRebuildStats reports what a storage-wide rebuild did.
type StorageRebuildStats struct {
	Scanned             int    // physical messages read from storage
	FoldersRebuilt      int    // per-folder indexes reset
	Expunged            int    // map records dropped (message vanished from storage)
	UnreferencedZeroref int    // present messages referenced by no folder; refcount reset to 0 for purge (NOT resurrected)
	OrphansRestored     int    // unreferenced messages re-filed into their ORIG_MAILBOX (only when restoreOrphans is set)
	RebuildCount        uint32 // new generation counter after the rebuild
	FilesNormalised     int    // storage files rewritten to the header size they announce
	Repointed           int    // map records moved to where their GUID's bytes are
	Remapped            int    // folder records moved to the map_uid that owns their GUID
	Reregistered        int    // records the map had lost, entered again so they can be restored (only when restoreOrphans is set)
	// ExpungedCopies maps folder name → records dropped from that folder's index by
	// the rebuild, so the operator caller can invalidate their FTS documents
	// (otherwise ghost entries until the next rescan).
	ExpungedCopies map[string][]ExpungedCopy
}

// StorageWideRebuilder is a folder-agnostic driver that can rebuild its whole
// storage under the storage (map) lock: reconcile the shared map against physical
// files, reset every folder index against surviving messages, recompute each map
// record's refcount from actual folder references (unreferenced messages become
// zero-ref garbage for the next purge, never resurrected), and drop map records
// whose message vanished. idx is the user's index backend for the same namespace.
//
// Orphan restore (re-filing an unreferenced message) happens only when
// restoreOrphans is set AND the message carries an ORIG_MAILBOX tag; it is re-filed
// into its recorded home folder, never blindly adopted. The default leaves
// unreferenced messages zero-ref for purge.
type StorageWideRebuilder interface {
	RebuildStorage(box Box, idx UserIndex, restoreOrphans bool) (StorageRebuildStats, error)
}

// FormatObjectID renders a 16-byte GUID as the RFC 8474 object identifier used
// for IMAP MAILBOXID / EMAILID (OBJECTID): 32 lowercase hex characters.
func FormatObjectID(guid [16]byte) string {
	return hex.EncodeToString(guid[:])
}

// MessageMeta holds per-message metadata stored in the index.
type MessageMeta struct {
	UID uint32
	// MapUID and SaveDate are the mdbox storage key, carried in the record so
	// the name is derived rather than stored beside it (#1700).
	MapUID   uint32
	SaveDate uint32
	// VirtualBacking and VirtualRealUID name where a virtual mailbox's message
	// really is: the backing folder's id, and its uid in that folder.
	VirtualBacking uint32
	VirtualRealUID uint32
	// FlagsDirty says the flags in the record have not reached storage yet, so
	// what the store says about them is older than what the client was told.
	FlagsDirty   bool
	Flags        []string
	Keywords     []string
	ModSeq       uint64
	Size         uint32
	VSize        uint32
	InternalDate time.Time
	GUID         [16]byte
	CacheOffset  uint32
	// CacheCRC is the checksum of the cache record at CacheOffset. Zero means
	// the index carries none -- an index another implementation wrote.
	CacheCRC uint32
	// AltTier is true when the message body resides in alt (cold) storage.
	// Stored as FlagBackend (0x40) in the on-disk index record so Fetch() opens
	// the correct tier without a wasted primary-tier syscall. Only meaningful for
	// mdbox; other drivers ignore it.
	AltTier bool
	// WantUID asks the append for a uid: taken when it is not below the
	// folder's next one, as an import keeps its source's. Never stored. Last,
	// so it sits in the tail padding and a walk's records do not grow.
	WantUID uint32
}

// Folder holds index-level folder metadata.
type Folder struct {
	ID          uint64
	Name        string
	UIDValidity uint32
	NextUID     uint32
	Messages    uint32
	Unseen      uint32
	// Deleted counts the messages flagged \Deleted, from the header as the
	// other two: STATUS answers without reading the records (#2661).
	Deleted       uint32
	HighestModSeq uint64
	// FirstRecentUID is the lowest UID no session has claimed as \Recent; an
	// index that never recorded one reads 1 (RFC 3501 §2.3.2).
	FirstRecentUID uint32
	// Recent counts the messages at or above FirstRecentUID.
	Recent uint32
	// GUID is a stable 16-byte identifier stamped at folder creation time.
	// Survives RENAME (unlike Name). Used as the key namespace for per-folder
	// metadata in pkg/dict (RFC 5464 METADATA) and as the rename-stable handle
	// for ACL state, quota counters, etc.
	GUID [16]byte
	// Fsckd is true when the folder index carries the persisted corruption marker:
	// a driver detected a missing/corrupt message and flagged the index for a
	// rebuild on the next open. The session runs the rebuild and clears the marker.
	Fsckd bool
}

// RecentClaimer moves a folder's \Recent mark past its last UID for the session
// that selects it. Kept off the core UserIndex interface; callers type-assert.
type RecentClaimer interface {
	// ClaimRecent returns the UIDs [from, to) the caller now holds as \Recent
	// and moves the mark to to; it writes nothing when the range is empty.
	ClaimRecent(folderID uint64) (from, to uint32, err error)
}

// StoreReconciler brings the index and a driver's own UID records into
// agreement, writing back a record's row when only the row is missing.
type StoreReconciler interface {
	ReconcileIndex(box Box, idx UserIndex, folder *Folder) (SyncStats, error)
}

// SeqSet is a set of UIDs or sequence numbers (use UID=0 for seq).
type SeqSet []SeqRange

// SeqRange is one inclusive range of a SeqSet.
type SeqRange struct {
	From, To uint32 // inclusive; To==0 means '*'
}

// FolderStamp is what a cheap validity check compares. Both files are included
// because a write moves the log and a fold moves both; the SIZE is what makes
// it sound where mtime granularity is coarse, as it is on NFS.
type FolderStamp struct {
	BaseSize, LogSize int64
	BaseMod, LogMod   time.Time
}

// FlagsUpdate carries the new flag and keyword sets for one message in a
// batch, as one transaction.
type FlagsUpdate struct {
	Flags    []string
	Keywords []string
	// Mode says what Flags and Keywords mean. The zero value replaces the whole
	// set, which is what STORE FLAGS (...) asks for. FlagsAdd and FlagsRemove
	// name only what changes, and the index resolves them against the record as
	// its lock finds it - the difference that keeps a concurrent change from
	// being overwritten by a set the caller read earlier (#1250).
	Mode FlagsMode
}

// FlagsMode selects how a FlagsUpdate is applied.
type FlagsMode int

const (
	// FlagsSet replaces the flag and keyword set. Correct where the caller
	// genuinely declares the set: STORE FLAGS (...), a Sieve setflag action, or
	// a maildir sync where the filename is the truth.
	FlagsSet FlagsMode = iota
	// FlagsAdd unions the named flags and keywords into the record's own.
	FlagsAdd
	// FlagsRemove subtracts them from the record's own.
	FlagsRemove
)

// FlagsResult is what a message ended up with after a batch update: the flags
// and keywords the index holds, and the modseq of the change. The resulting set
// is returned rather than assumed because under FlagsAdd or FlagsRemove the
// caller does not know it - that is the point of naming only the delta.
type FlagsResult struct {
	ModSeq   uint64
	Flags    []string
	Keywords []string
}

// SyncStats reports what a proactive index reconcile changed. Imported counts
// files that gained a UID, Expunged counts index records whose file vanished,
// Updated counts tracked messages whose on-disk filename was repointed. Changed
// is false when the folder matched the index exactly and no index write ran.
type SyncStats struct {
	Imported int
	Expunged int
	Updated  int
	// Relinked counts records whose list row was written back rather than
	// their message being imported a second time (#1785).
	Relinked int
	// Deferred counts files a pass left to the second pass of the same call;
	// none is left once the call returns (#2663).
	Deferred int
	Changed  bool
}

// RFC822Size returns the size to report as RFC822.SIZE and to match in SEARCH
// LARGER/SMALLER: the VIRTUAL size, the octet count of the message as transmitted
// with CRLF line endings (RFC 3501 §6.4.5), never the physical on-disk size. When
// VSize == 0 the backend recorded no virtual size and the physical Size is used.
func (m *MessageMeta) RFC822Size() uint32 {
	if m == nil {
		return 0
	}
	if m.VSize != 0 {
		return m.VSize
	}
	return m.Size
}

// RFC822Size mirrors MessageMeta.RFC822Size for scan records.
func (r *ScanRecord) RFC822Size() uint32 {
	if r == nil {
		return 0
	}
	if r.VSize != 0 {
		return r.VSize
	}
	return r.Size
}

// ScanRecord is one entry produced by UserMailbox.Scan: the raw per-message info
// a driver reconstructs from disk alone (no index). Drives admin rebuild flows.
type ScanRecord struct {
	Filename     string
	GUID         [16]byte
	Size         uint32
	VSize        uint32
	InternalDate time.Time
	// Flags holds only system flags (backslash-prefixed). Keywords live in
	// Keywords and never in here: a merged list reads as a flag set to every
	// consumer that forwards it on, and one that did dropped every keyword an
	// adopted store held (#1605).
	Flags    []string
	Keywords []string
	// KeywordsIncomplete says the stored message carries a keyword the store
	// cannot name: Keywords holds only the ones it can. A consumer keeps the
	// keywords it already has for the message instead of taking this set
	// (#2957).
	KeywordsIncomplete bool
	// OrigMailbox is the mailbox a message was originally saved into, recovered
	// from storage metadata (mdbox trailer). Empty when unrecorded. A storage-wide
	// rebuild uses it to restore an orphan to its home folder instead of guessing.
	OrigMailbox string
}

// MailboxBackend is the per-process factory for user-scoped storage handles.
// It holds no per-user state; all per-user state lives in UserMailbox.
type MailboxBackend interface {
	OpenUser(*UserInfo) UserMailbox
}

// UserMailbox is a per-session, per-user storage handle bound to a single UserInfo
// at creation time. Init MUST be called before any other method; it creates the
// on-disk directory structure.
//
// Save takes the assigned UID as a parameter and returns the message's stored
// filename plus its VIRTUAL (CRLF-normalized) size, which must land in
// MessageMeta.VSize so RFC822.SIZE is consistent from the first FETCH. If Save
// fails after the UID was allocated, the UID is burnt and the index skips the hole
// on the next scan. Close releases any open file descriptors.
//
// Save is the single generation site for per-message GUIDs (RFC 8474 EMAILID,
// JMAP Email.id). A zero guid means "assign a fresh one"; a non-zero guid is
// stored verbatim so MOVE keeps one identity across folders. The returned GUID
// is the effective one and must land in MessageMeta.GUID. Drivers persist it in
// storage (dbox record trailer, maildir uidlist), so it survives an index
// rebuild.
type UserMailbox interface {
	// Username is whose mail this handle holds; every diagnostic line names it.
	Username() string
	Init() error
	Create(folder string) error
	Delete(folder string) error
	Rename(oldName, newName string) error
	// flags holds only system flags and keywords only keywords, the way a
	// record keeps them (#1605). A driver keeping flags in the name keeps both.
	Save(folder string, r io.Reader, uid uint32, size int64, flags, keywords []string, guid [16]byte) (name string, vsize uint32, outGUID [16]byte, err error)
	// SaveReceived is Save keeping the INTERNALDATE in storage, where a rebuild
	// reads it back; zero means now (#2175).
	SaveReceived(folder string, r io.Reader, uid uint32, size int64, flags, keywords []string, guid [16]byte, received time.Time) (name string, vsize uint32, outGUID [16]byte, err error)
	// Move relocates one message between folders keeping its identity: the
	// returned GUID equals guid (RFC 8474: MOVE must not change EMAILID).
	// Source and destination lock in name order, so a concurrent move A to B and B to A
	// pair cannot deadlock.
	Move(srcFolder, dstFolder, filename string, guid [16]byte) (newName string, outGUID [16]byte, err error)
	// Fetch returns a reader for the message body. altTier hints that the
	// message lives in alt (cold) storage so the driver can open it directly
	// without trying the primary path first. The hint is set from
	// MessageMeta.AltTier which is persisted in the index as FlagBackend.
	Fetch(folder, filename string, altTier bool) (io.ReadCloser, error)
	Remove(folder, filename string) error
	List(folder string) ([]*MessageMeta, error)
	FolderExists(folder string) (bool, error)
	// ListFolders returns every folder in the user's personal namespace,
	// including nested folders (dbox drivers recurse the physical tree) and
	// \NoSelect containers (FolderEntry.Selectable=false).
	ListFolders() ([]FolderEntry, error)
	// Scan walks folder's on-disk representation and yields every visible message
	// as a ScanRecord, so the admin rebuild flow can regenerate the fileindex
	// independently of the index. Drivers without disk-scan return a "not yet
	// implemented" error.
	Scan(folder string) ([]ScanRecord, error)
	Close() error
}

// IndexBackend is the per-process factory for user-scoped index handles.
type IndexBackend interface {
	OpenUser(*UserInfo) UserIndex
}

// UserIndex is a per-session, per-user index handle.
// All folder IDs are local to this handle - they must not be shared across handles.
type UserIndex interface {
	OpenFolder(folder string, uidValidity uint32) (*Folder, error)
	// Begin opens a transaction on one folder: changes are queued against a
	// view and written once, under one hold (#1827).
	Begin(folderID uint64) (IndexTx, error)
	SaveFolder(f *Folder) error
	AppendMessage(folderID uint64, m *MessageMeta) error
	// AllocateUID atomically reserves and persists the folder's next UID under the
	// cross-process mailbox lock. If the caller fails between AllocateUID and
	// AppendMessage the UID is burnt (uid hole), reconciled by a later rebuild.
	AllocateUID(folderID uint64) (uint32, error)
	// AllocateAndAppend assigns a UID and records the message in a single
	// lock/reload/flush cycle: m.UID and m.ModSeq are filled in by the call.
	AllocateAndAppend(folderID uint64, m *MessageMeta) error
	UpdateFlags(folderID uint64, uid uint32, flags, keywords []string) error

	// AddFlags adds flags and keywords, keeping whatever the message already
	// carries. Use it wherever the caller wants to set one flag rather than to
	// declare the whole set: UpdateFlags writes an absolute list, so a list
	// built from an earlier read silently drops every change made since (#1250).
	AddFlags(folderID uint64, uid uint32, flags, keywords []string) error

	// RemoveFlags clears flags and keywords, leaving the rest untouched. The
	// counterpart of AddFlags and needed for the same reason: clearing one flag
	// through UpdateFlags means sending the whole remaining set, which is a set
	// the caller read earlier.
	RemoveFlags(folderID uint64, uid uint32, flags, keywords []string) error
	// SetAltTier sets or clears the AltTier marker (FlagBackend) for every record
	// whose storage key matches one of the supplied names, under the
	// folder's cross-process mailbox lock. Called by the altmove API after
	// relocating mdbox files so subsequent Fetch calls skip the primary-tier open.
	SetAltTier(folderID uint64, filenames []string, altTier bool) error
	GetMessages(folderID uint64, uids SeqSet) ([]*MessageMeta, error)
	ExpungeMessage(folderID uint64, uid uint32) error
	// Vanished returns UIDs expunged from folderID with modseq strictly
	// greater than sinceModSeq. Drives QRESYNC (RFC 7162) SELECT and
	// UID FETCH (CHANGEDSINCE N VANISHED) responses. reaches is false when
	// the history no longer goes back to sinceModSeq, decided under the same
	// lock as the read: the caller then answers from the folder itself.
	Vanished(folderID uint64, sinceModSeq uint64) (uids []uint32, reaches bool, err error)
	// VanishedGUIDs answers the same question as Vanished by message identity:
	// a protocol that addresses messages by GUID cannot report a UID, and the
	// message is gone, so its GUID can be read from nowhere else afterwards.
	// complete is false when a record in range cannot be named, or when the
	// history no longer goes back to sinceModSeq, decided under the same lock
	// as the read; the caller must degrade rather than report a shorter list
	// as the whole truth.
	VanishedGUIDs(folderID uint64, sinceModSeq uint64) (copies []ExpungedCopy, complete bool, err error)
	// FolderStamp describes the folder's files without opening it: the sizes
	// and modification times of the base index and its log. It is a proof of
	// unchangedness for a cached read, never a substitute for reading -- the
	// log is what moves modseq between folds, so the base alone would answer
	// with a stale marker.
	FolderStamp(folder string) (FolderStamp, error)
	// ExpungeFloor reports the modseq below which Vanished can no longer
	// answer, because compaction folded the log that held those records. Zero
	// means nothing has been folded away. A caller below the floor must
	// degrade rather than read an empty Vanished as "nothing was deleted".
	ExpungeFloor(folderID uint64) (uint64, error)
	Keywords(folderID uint64) ([]string, error)
	// RenameFolder renames oldName to newName in the index.
	// Called by IMAP RENAME immediately after UserMailbox.Rename succeeds.
	RenameFolder(oldName, newName string) error
	// DeleteFolder removes folder's index state.
	// Called by IMAP DELETE immediately after UserMailbox.Delete succeeds.
	DeleteFolder(folder string) error
	// GetPOP3UIDLs loads saved POP3 UIDLs for a folder (uid → uidl string).
	// Returns an empty map when no saved UIDLs exist yet.
	GetPOP3UIDLs(folderID uint64) (map[uint32]string, error)
	// SavePOP3UIDLs persists POP3 UIDLs so subsequent sessions use stable values.
	SavePOP3UIDLs(folderID uint64, uidls map[uint32]string) error
	// ResetFolder atomically replaces folderID's on-disk record set with the
	// supplied messages. Preserves UIDVALIDITY and the folder GUID; bumps NextUID
	// past max(records.UID). Each surviving record keeps its own ModSeq (a record
	// with none is stamped fresh) and HighestModSeq advances to the greatest one.
	// Returns UIDs present before the reset but absent after, so the caller can
	// invalidate their FTS documents. Caller holds the mailbox lock and has made a
	// .bak of the old base file.
	ResetFolder(folderID uint64, records []*MessageMeta) ([]ExpungedCopy, error)
	// OptimizeIndex compacts the .index.log overlay into the base .index file,
	// under the same write lock as a normal write. No-op nil when nothing to compact.
	OptimizeIndex(folderID uint64) error
	// FolderVSize returns the folder's cached aggregate virtual size and message
	// count (the hdr-vsize extension), which the count quota backend sums across a
	// user's folders.
	FolderVSize(folderID uint64) (bytes uint64, messages uint32, err error)
	// GUIDBackfillNeeded reports whether the folder still holds records written
	// before per-message GUIDs existed. Constant time: it reads a header state,
	// never the records, so a large folder does not pay a scan on every open.
	GUIDBackfillNeeded(folderID uint64) (bool, error)
	// SetGUIDs stamps GUIDs onto existing records and marks the folder done.
	// Values must come from storage (Scan), never be invented here, or the
	// index and the mail store would disagree on a message's identity. Records
	// that already carry a GUID keep it, so a resumed pass is a no-op for them.
	SetGUIDs(folderID uint64, guids map[uint32][16]byte) error
	// RecomputeVSize forces a rebuild of the folder's vsize aggregate from
	// records and persists it - the admin recovery path for a corrupted count.
	RecomputeVSize(folderID uint64) error
	Close() error
}

// UnlockedReader is the optional capability an index has when its on-disk files
// can prove their own freshness: a read whose answer only reaches a caller can
// then be served without the cross-process lock. An index without the property
// is simply an index without this method, so callers ask for it rather than
// require it.
//
// It is deliberately not part of UserIndex. Making it a required method would
// force every index implementation to have the property or to lie about it, and
// the whole point is that a file which cannot prove its state falls back to the
// locked path.
type UnlockedReader interface {
	GetMessagesUnlocked(folderID uint64, uids SeqSet) ([]*MessageMeta, error)
}

// CorruptIndexError says the folder's index cannot be read because what is on
// disk is not what this version writes -- a wrong major version, a truncated
// header. It names the folder because that is the one thing an operator needs
// and the one thing a generic error loses: the failure is per folder, the rest
// of the account keeps working, and without the name there is nothing to point
// a repair at.
type CorruptIndexError struct {
	Folder string
	Err    error
}

func (e *CorruptIndexError) Error() string {
	return "mailbox: index of folder " + e.Folder + " is unreadable: " + e.Err.Error()
}

func (e *CorruptIndexError) Unwrap() error { return e.Err }

// ErrIndexLost says a folder this server recorded as existing has no index of
// ours any more, and cannot be rebuilt where it was found. It is deliberately
// not an empty mailbox: a folder answering 0 EXISTS over mail that is still in
// storage is the answer nobody checks (#1608).
var ErrIndexLost = errors.New("folder index lost")

// ErrFolderGone says another process deleted a folder this one holds open.
var ErrFolderGone = errors.New("mailbox: folder was deleted")

// FolderGoneError is ErrFolderGone naming the folder.
type FolderGoneError struct{ Folder string }

func (e *FolderGoneError) Error() string { return "mailbox: folder " + e.Folder + " was deleted" }

// Is makes errors.Is(err, ErrFolderGone) hold.
func (e *FolderGoneError) Is(target error) bool { return target == ErrFolderGone }

// ErrNoSpace is wrapped by a write the volume refused for room. The data is
// intact and the same write works once there is room (#1831).
var ErrNoSpace = errors.New("mailbox: no space on the volume")

// NoSpaceError names the folder whose write the volume refused: the failure is
// per folder and the name is what an operator acts on (#1831).
type NoSpaceError struct {
	Folder string
	Err    error
}

func (e *NoSpaceError) Error() string {
	return "mailbox: no space for folder " + e.Folder + ": " + e.Err.Error()
}

func (e *NoSpaceError) Unwrap() []error { return []error{ErrNoSpace, e.Err} }

// DriverNamer names the driver a handle belongs to, so a counter can carry it
// without asking what concrete type is underneath.
type DriverNamer interface {
	DriverName() string
}

// DriverNameOf is the label for a box, or "other" for a driver that names none.
func DriverNameOf(box UserMailbox) string {
	if n, ok := Driver(box).(DriverNamer); ok {
		return n.DriverName()
	}
	return "other"
}

// CacheStamp is where a message's cache record starts and what it hashed to:
// a record that does not hash to it is not this message's (#1714).
type CacheStamp struct {
	Offset uint32
	CRC    uint32
}

// FolderCreator is an index that can be told a folder is being created rather
// than opened. The two differ in what a missing index means, and one call site
// answering both served the wrong one.
type FolderCreator interface {
	CreateFolder(folder string, uidValidity uint32) (*Folder, error)
}

// LostIndexOpener is an index the storage-wide rebuild opens a folder through
// when the folder's index is lost: the open a session gets is refused there,
// naming that rebuild as the remedy, and the rebuild files the records back
// itself. Only the rebuild calls it, with the user's mailboxes stopped.
type LostIndexOpener interface {
	OpenFolderForRebuild(folder string) (*Folder, error)
}

// ForeignNameAdopter brings a store written by another implementation to this
// deployment's folder-name encoding. Called when the store is opened, before
// anything lists it: a listing served from their encoding shows names a client
// cannot select (#1609).
type ForeignNameAdopter interface {
	AdoptForeignNames() error
}

// FlagWrite is one message's settled flag set, for a driver that records flags
// outside the index.
type FlagWrite struct {
	UID      uint32
	Filename string
	Flags    []string
	Keywords []string
}

// FlagWriteResult is what the store holds for one message afterwards: the name
// it is under now, and the error that stopped it, if one did.
type FlagWriteResult struct {
	UID      uint32
	Filename string
	Err      error
}

// FlagWriterMulti records a whole command's flag writes at once.
//
// Separate from FlagWriter rather than replacing it: dbox keeps flags in the
// index and implements neither, and a caller falls back to the single-message
// form. The batch exists because the single one takes the folder's
// cross-process lock per message, so one STORE over 200 messages took the lock
// 200 times and every acquisition paid the BUSY retries of a contended folder
// (#1623).
type FlagWriterMulti interface {
	WriteFlagsMulti(folder string, writes []FlagWrite) []FlagWriteResult
}

// FlagWriterHeld writes flags from inside a section its caller opens: the
// driver takes its own locks first, in the order every path keeps, then runs
// section, which writes through write. The caller holds the index inside
// section, so the index is the innermost lock, as for a save or a sync.
type FlagWriterHeld interface {
	WriteFlagsHeld(folder string, section func(write func([]FlagWrite) []FlagWriteResult) error) error
}

// TempSweeper removes bodies a save never published, on a session open and
// behind its own interval gate (#1801).
type TempSweeper interface {
	SweepTemps(folder string)
}

// FolderHolder runs fn under the driver's own folder hold. The lock belongs to
// the storage, not to the protocol that opened it (#1794).
type FolderHolder interface {
	HoldFolder(folder, site string, fn func() error) error
}

// HeldRemover unlinks a body whose folder the caller already holds, for a
// driver whose Remove takes that hold itself and cannot be nested.
type HeldRemover interface {
	RemoveHeld(folder, filename string) error
}

// SaveDiscarder takes back a body Save wrote and nothing records: under the
// name Save gave, or the one a failed cycle settled for m.UID.
type SaveDiscarder interface {
	DiscardSaved(folder, saved string, m *MessageMeta) error
}

// MoveRestorer puts a moved body back under orig, the name the source record
// holds, from wherever the destination's cycle left it.
type MoveRestorer interface {
	RestoreMoved(srcFolder, orig, dstFolder, moved string, m *MessageMeta) error
}

// BodyFirstExpunger is a store whose expunge removes the body before the
// record: a file left behind without its record would come back under a uid.
type BodyFirstExpunger interface {
	ExpungesBodyFirst() bool
}

// BatchRemover unlinks several bodies as one operation. A driver whose removal
// takes a user-wide lock pays for it once instead of once per message (#1884).
type BatchRemover interface {
	RemoveManyHeld(folder string, filenames []string) error
}

// SplitStoredFlags sorts one stored list back into the two fields MessageMeta
// keeps apart (#1605).
func SplitStoredFlags(all []string) (flags, keywords []string) {
	for _, f := range all {
		if strings.HasPrefix(f, `\`) {
			flags = append(flags, f)
		} else {
			keywords = append(keywords, f)
		}
	}
	return flags, keywords
}
