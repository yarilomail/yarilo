// Package fts defines the full-text-search engine contract: the build-key model
// an indexer feeds documents through, the query/result shapes a lookup speaks,
// and the per-user index handle engines implement. See https://doc.yarilomail.org/latest/features/fts.html.
package fts

import "context"

// BuildKeyType selects which part of a message a build key describes.
type BuildKeyType int

const (
	// KeyHeader is a top-level message header field.
	KeyHeader BuildKeyType = iota
	// KeyMIMEHeader is a header field of a nested MIME part.
	KeyMIMEHeader
	// KeyBodyPart is a decoded text body part.
	KeyBodyPart
	// KeyBodyPartBinary is an undecoded binary part; only offered to engines
	// that declare BinaryMIMEParts.
	KeyBodyPartBinary
)

// BuildKey scopes the BuildMore stream that follows it: which message (UID),
// which part type, and - for headers - the lowercased field name.
type BuildKey struct {
	UID uint32
	// GUID is the message's own identity. One index per user holds every
	// folder's messages, so a uid alone names nothing (#1986).
	GUID        [16]byte
	Type        BuildKeyType
	HdrName     string
	ContentType string
}

// UserRef identifies the user whose index is being opened.
type UserRef struct {
	Username string
	// IndexRoot is the resolved index root (INDEX= override → mail path →
	// home), under which the engine places its on-disk layout.
	IndexRoot string
	// Driver is the user's mailbox storage driver (maildir / mdbox / sdbox).
	// A path-derived engine uses it so its on-disk layout matches the shared
	// per-folder index convention instead of a flat folder-name path.
	Driver string
	// EscapeChar is the storage-name escape character
	// (mailbox_list_storage_escape_char). A path-derived engine must apply it
	// or its tree names folders differently from the mail and index trees:
	// with escaping on, "Invoices.2026" is one directory there and two levels
	// here, so two distinct mailboxes can share one FTS index (#1053, #1078).
	EscapeChar string
	// Separator is the IMAP hierarchy separator, for mapping a folder name to
	// its on-disk sub-path. Empty is treated as "/".
	Separator string
}

// MailboxRef identifies one mailbox within a user's index.
type MailboxRef struct {
	// GUID is the stable folder identity (OBJECTID machinery); survives
	// renames.
	GUID string
	// Name is the folder's full name, for engines whose on-disk layout is
	// path-derived (flatcurve).
	Name        string
	UIDValidity uint32
}

// JobState is where the index service is with a folder's pass.
type JobState string

const (
	// JobIdle means no pass is queued or running for the folder.
	JobIdle JobState = "idle"
	// JobQueued means a pass waits for a worker.
	JobQueued JobState = "queued"
	// JobDeferred means a pass waits to retry after the folder was busy.
	JobDeferred JobState = "deferred"
	// JobRunning means a worker is in the folder's pass.
	JobRunning JobState = "running"
	// JobCommitting means the running pass writes its batch and checkpoint (#3111).
	JobCommitting JobState = "committing"
)

// Status is a folder's index checkpoint and the state of its pass. Progress is
// the highest UID the running pass has handled, ahead of the checkpoint, which
// moves only at a commit; it equals LastUID when no pass runs (#3092).
type Status struct {
	LastUID, Checksum uint32
	Job               JobState
	Progress          uint32
}

// Caps declares what an engine supports so the core can adapt query building
// and the indexing stream.
type Caps struct {
	// Tokenized engines receive one token per BuildMore call and
	// pre-expanded query tokens (flatcurve model).
	Tokenized bool
	// Positions engines store positional data and can run Phrase queries.
	Positions bool
	// Substring engines match inside tokens, not only by prefix.
	Substring bool
	// Scoring engines fill Result.Scores.
	Scoring bool
	// BinaryMIMEParts engines accept KeyBodyPartBinary streams.
	BinaryMIMEParts bool
}

// Engine is a registered FTS driver (flatcurve, bleve, ...).
type Engine interface {
	Name() string
	Caps() Caps
	OpenUser(ctx context.Context, user UserRef) (UserIndex, error)
	Close() error
}

// OptimizeNotifier is an optional Engine capability for engines whose on-disk
// shard/segment count grows without periodic compaction (flatcurve): the
// service is told when a mailbox crosses its optimize threshold and should be
// queued for background optimization. fn is called synchronously from the
// engine's write path (flatcurve: under its per-user lock, right after a shard
// rotation) and MUST NOT block or compact; it only enqueues.
type OptimizeNotifier interface {
	SetOptimizeCallback(fn func(user UserRef, mbox MailboxRef))
}

// UserIndex is the per-user handle. All writes are serialised by the caller
// (the yarilo-fts service owns the index; pkg/locks guards the directory).
type UserIndex interface {
	// Checkpoint returns the per-mailbox indexing checkpoint: highest indexed UID,
	// the UIDVALIDITY it was recorded under, and the settings checksum. A zero
	// checkpoint means never indexed; a stored UIDVALIDITY that no longer matches
	// means the mailbox was recreated and the checkpoint is stale (caller must
	// reset). uidValidity reads back as 0 for legacy checkpoints written before it
	// was tracked.
	Checkpoint(mbox MailboxRef) (lastUID, uidValidity, settingsChecksum uint32, err error)
	SetCheckpoint(mbox MailboxRef, lastUID, uidValidity, settingsChecksum uint32) error

	BeginUpdate(mbox MailboxRef) (Update, error)
	// Expunge retracts one copy by the message it was: inFolder says another
	// copy of it is still in this folder, anywhere that some folder holds one.
	Expunge(mbox MailboxRef, guid [16]byte, inFolder, anywhere bool) error
	// Rescan reconciles the index against the folder's live copies by the
	// message, never by a docid; what it does not hold comes back as missing.
	Rescan(mbox MailboxRef, present []Copy) (missing []uint32, err error)
	// DocCount is how many documents the user's index holds, read-only. One
	// document is one message, so after a reconcile it equals the live ones.
	DocCount() (uint64, error)
	// DropFolder retracts a deleted mailbox; DropOrphanFolders retracts every
	// folder term naming a mailbox not in live, and reports how many went.
	DropFolder(mbox MailboxRef) error
	DropOrphanFolders(live []string) (int, error)
	// DocGUIDs is every message the index holds a document for, and
	// DropDocuments removes the documents of the ones named.
	DocGUIDs() ([][16]byte, error)
	DropDocuments(guids [][16]byte) (int, error)
	// Mailboxes lists the user's mailboxes this handle has open. Whole-user
	// optimize is expressed as a loop over these under each mailbox's OWN
	// lock, rather than as a second optimize entry point: a user-keyed lock
	// excludes none of the per-mailbox writers, so the two ways to compact
	// would not exclude each other across processes (#1176).
	Mailboxes() []MailboxRef
	// OptimizeMailbox compacts sealed shards for one mailbox - the single
	// compaction entry point, used by the background auto-optimize queue and
	// by whole-user optimize alike.
	OptimizeMailbox(mbox MailboxRef) error
	// Refresh makes writes committed by earlier updates visible to Lookup.
	Refresh() error

	// Lookup searches the folders named by their GUIDs; an empty list is the
	// whole account, which a virtual folder over everything asks for (#1986).
	Lookup(folders []string, q Query) (Result, error)
	Close() error
}

// SplitOptimizer is an engine that can merge outside the caller's lock and
// take it only to put the merged index in place (#1986).
type SplitOptimizer interface {
	OptimizeUnderLock(mbox MailboxRef, withLock func(func() error) error) error
}

// WriteError is a write the index refused or failed: nothing since the last
// Commit is stored, and the message being built is not its cause.
type WriteError struct{ Err error }

func (e *WriteError) Error() string { return e.Err.Error() }
func (e *WriteError) Unwrap() error { return e.Err }

// AsWriteError marks err as a WriteError; nil stays nil.
func AsWriteError(err error) error {
	if err == nil {
		return nil
	}
	return &WriteError{Err: err}
}

// WriteReleaser is an index that keeps its write lock between updates and can
// give it up while the index stays open; released is false when it held none.
type WriteReleaser interface {
	ReleaseWrite() (released bool, err error)
}

// Update is one indexing session for one mailbox. Keys and token/text data
// arrive interleaved: SetBuildKey scopes the following BuildMore calls.
type Update interface {
	// SetBuildKey starts a new part. Returning accept=false skips the part:
	// the caller must not stream its data. An engine that stores the message
	// before here answers a failure to store it with a WriteError, as Commit does.
	SetBuildKey(k BuildKey) (accept bool, err error)
	// BuildMore appends data for the current key. For Tokenized engines each
	// call carries exactly one token; otherwise a chunk of valid UTF-8.
	BuildMore(data []byte) error
	Commit() error
	Rollback() error
}

// FieldKind selects the search field of a query term.
type FieldKind int

const (
	// FieldBody searches decoded body text only (IMAP SEARCH BODY).
	FieldBody FieldKind = iota
	// FieldText searches headers and body (IMAP SEARCH TEXT).
	FieldText
	// FieldHeader searches one header field (IMAP SEARCH HEADER <name>).
	FieldHeader
)

// Word is one search word expanded to its OR-variants (raw, unfiltered,
// filtered): a document matches the word when it matches any variant.
type Word struct {
	Variants []string
}

// Term is one search criterion: all Words must match (AND), within Field.
// Phrase carries the original multi-word text for engines with Positions;
// engines without positions ignore it.
type Term struct {
	Field   FieldKind
	HdrName string
	Words   []Word
	Phrase  string
	Not     bool
}

// Query is the set of terms the engine evaluates. AndTerms selects AND vs OR
// composition.
type Query struct {
	Terms    []Term
	AndTerms bool
}

// Score is one UID's relevancy score.
type Score struct {
	UID   uint32
	Value float64
}

// Result is a lookup outcome for one mailbox. Definite UIDs matched exactly;
// Maybe UIDs need re-verification against the raw message (engines that can only
// over-approximate, e.g. pooled-header matches in flatcurve). All slices are
// sorted by UID ascending.
type Result struct {
	Definite []uint32
	Maybe    []uint32
	Scores   []Score
	// DefiniteGUIDs and MaybeGUIDs are what an engine holding one index per
	// user answers with: the uid of a hit is the store's to say (#1986).
	DefiniteGUIDs [][16]byte
	MaybeGUIDs    [][16]byte
}

// FolderHit is one copy a search over a folder set answered with, by folder
// GUID and uid: a message in two of the folders is two hits.
type FolderHit struct {
	Folder string `json:"folder"`
	UID    uint32 `json:"uid"`
}

// SetResult is a search over a set of folders.
type SetResult struct {
	Definite []FolderHit `json:"definite"`
	Maybe    []FolderHit `json:"maybe"`
}

// MergeScoresAnd folds src into dest for an AND composition: UIDs present
// in both keep the higher score; dest-only UIDs are deliberately left as-is.
// Both slices must be sorted by UID; dest is modified in place.
func MergeScoresAnd(dest []Score, src []Score) []Score {
	di, si := 0, 0
	for di < len(dest) && si < len(src) {
		switch {
		case dest[di].UID < src[si].UID:
			di++
		case dest[di].UID > src[si].UID:
			si++
		default:
			if dest[di].Value < src[si].Value {
				dest[di].Value = src[si].Value
			}
			di++
			si++
		}
	}
	return dest
}

// MergeScoresOr merges src and dest for an OR composition: the union of both,
// common UIDs keeping the higher score. Both inputs must be sorted by UID;
// returns a new slice.
func MergeScoresOr(dest []Score, src []Score) []Score {
	out := make([]Score, 0, len(dest)+len(src))
	di, si := 0, 0
	for di < len(dest) || si < len(src) {
		switch {
		case di == len(dest):
			out = append(out, src[si])
			si++
		case si == len(src):
			out = append(out, dest[di])
			di++
		case src[si].UID < dest[di].UID:
			out = append(out, src[si])
			si++
		case src[si].UID > dest[di].UID:
			out = append(out, dest[di])
			di++
		default:
			if src[si].Value > dest[di].Value {
				out = append(out, src[si])
			} else {
				out = append(out, dest[di])
			}
			di++
			si++
		}
	}
	return out
}

// Copy is one live copy of a message in a folder: the uid the folder gave it
// and the message it is.
type Copy struct {
	UID  uint32
	GUID [16]byte
}
