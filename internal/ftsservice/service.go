// Package ftsservice is the yarilo-fts core: the sole owner of the FTS
// indexes (single writer + lookup endpoint, https://doc.yarilomail.org/latest/features/fts.html §4), an indexing
// queue with priority inserts for on-demand search catch-up, and the worker
// that streams messages through buildmail into the engine.
package ftsservice

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/fts/buildmail"
	"github.com/yarilomail/yarilo/v2/internal/fts/ftsstore"
	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Options wires the service dependencies.
type Options struct {
	Engine  fts.Engine
	Mailbox mailbox.MailboxBackend
	Index   mailbox.IndexBackend
	// ResolveUser maps a username to its storage identity (userdb).
	ResolveUser func(username string) (*mailbox.UserInfo, error)
	Chain       *language.MultiChain
	Build       buildmail.Options
	// CommitLimit batches engine commits during an index walk (default 500).
	CommitLimit int
	// Workers is the number of concurrent index workers (default 1).
	Workers int
	// BusyRetries, BusyRetryDelay and BusyRetryMaxDelay are
	// fts_index_busy_retries, fts_index_busy_retry_delay_ms and
	// fts_index_busy_retry_max_delay: how a pass that found its folder busy
	// is tried again.
	BusyRetries                       int
	BusyRetryDelay, BusyRetryMaxDelay time.Duration
	// TryLockMailbox is LockMailbox without the wait, for a request that must
	// not hold its caller; nil uses LockMailbox.
	TryLockMailbox func(user, folder string, fn func() error) error
	// DBLockAttempts and DBLockRetryDelay are fts_index_db_lock_attempts and
	// fts_index_db_lock_retry_delay_ms: an index write the search database
	// refuses as locked is tried this many times in all, this far apart.
	DBLockAttempts   int
	DBLockRetryDelay time.Duration
	// ReconcileAfter is fts_index_reconcile_after_ms: a folder's excess is
	// reconciled by a pass that sees it at least this long after the first; 0 by the next.
	ReconcileAfter time.Duration
	// Clock is the service's time for ReconcileAfter; nil is time.Now.
	Clock func() time.Time
	// HandleIdleTimeout bounds how long an unused per-user handle -- and the
	// write lock its index holds -- is kept open (fts_handle_idle_timeout).
	HandleIdleTimeout time.Duration
	// WriteIdle is fts_index_write_idle_ms: a user's index with no write for this
	// long gives up its write lock and stays open; 0 keeps the lock (#3133).
	WriteIdle time.Duration
	// PrefetchDepth is how many messages a pass reads ahead of the one it is
	// indexing. Below two it reads one at a time, which is the sequential
	// behaviour.
	PrefetchDepth int
	// PrefetchMaxBytes caps the bytes those messages may hold at once. Depth
	// alone is not enough: a handful of large attachments would otherwise sit
	// in memory together.
	PrefetchMaxBytes int64
	// LockMailbox wraps every index write in the cross-process mailbox lock
	// (pkg/locks; wired by the binary). nil = direct call (unit tests only).
	LockMailbox func(user, folder string, fn func() error) error

	// AutoindexExclude lists the mailboxes autoindexing skips
	// (fts_autoindex_exclude): special-use flags written with their backslash,
	// or names with * and ? wildcards.
	AutoindexExclude []string
	// SpecialUseDefaults maps folder name to special-use attribute, from
	// imap_special_use_defaults, so a flag pattern can be resolved without
	// reading the per-user special-use file.
	//
	// The per-user overrides are deliberately not consulted: reading them takes
	// the cross-process lock, and Index runs on every delivery - a network
	// round trip to decide something that changes once in a mailbox's life.
	SpecialUseDefaults map[string]string
	// IndexRoot is where FTS data lives: a location template expanded per user
	// with ~/, %h, %u, %n and %d, as every other storage location is. Empty
	// keeps today's behaviour, which is the mail index tree.
	//
	// It exists because the two have different durability requirements and no
	// way to express it: FTS data is derived and can be deleted and rebuilt,
	// mail cannot. It is also write-heavy, and putting that load on a separate
	// volume is a deployment shape that could not be described.
	IndexRoot string
	// Separator is the hierarchy delimiter exclusion patterns are written in,
	// from the personal namespace. Empty is treated as "/".
	//
	// Deployment-wide rather than per user, for the reason SpecialUseDefaults
	// is: the autoindex hook runs on every delivery and resolving the user
	// there costs a userdb lookup to decide something a deployment fixes once.
	Separator string

	// MailboxByDriver returns the mailbox backend for a per-user storage driver
	// (mdbox / sdbox / maildir) when it differs from the global Mailbox - the
	// userdb mail_location driver, resolved as the session pods do. nil, or a
	// nil result, falls back to Mailbox.
	MailboxByDriver func(driver string) mailbox.MailboxBackend

	// beforeIndexWrite runs between a message being built and the check that
	// it is still there. Unexported: the seam is for #2026's row alone.
	beforeIndexWrite func(uid uint32)
	// onPresentRead runs at each locked read of a folder's messages.
	onPresentRead func()
	// beforeCommit runs at the start of each commit of a pass (#3111).
	beforeCommit func()

	// afterList runs once a job has its message list and before any is read.
	afterList func()
}

// Service implements ftsproto.Service.
type Service struct {
	opts Options
	// lockedSeen is, by user and folder, the highest uid counted as waiting
	// for a locked key, so a message is counted once however many passes
	// find it waiting.
	lockedMu      sync.Mutex
	lockedSeen    map[string]uint32
	exclude       *Exclusion
	builder       *buildmail.Builder
	queue         *queue
	optimizeQueue *optimizeQueue
	retract       retractions
	excess        excessSeen

	mu    sync.Mutex
	users map[string]*userHandle

	// lag holds how far behind each mailbox's index is. Published as two
	// gauges by lagSampler; kept in process because per-mailbox labels would
	// be unbounded cardinality.
	lag *lagTracker

	wg   sync.WaitGroup
	stop context.CancelFunc
}

type userHandle struct {
	info     *mailbox.UserInfo
	ui       fts.UserIndex
	box      mailbox.UserMailbox
	idx      mailbox.UserIndex
	mbox     mailbox.Box // paired once, under mboxOnce
	mboxOnce sync.Once

	// inUse counts the operations holding this handle right now. The idle
	// sweeper must not close an index mid-commit, so a handle is only ever
	// closed at zero -- the same condition the shutdown path relies on, which
	// is why both go through closeHandle.
	inUse    int
	lastUsed time.Time

	// writing counts the operations that may write now; wrote is when the last
	// one ended, zero once the write lock is given up.
	writing int
	wrote   time.Time
}

// New builds the service and starts its workers.
func New(opts Options) (*Service, error) {
	if opts.Engine == nil || opts.Mailbox == nil || opts.Index == nil ||
		opts.ResolveUser == nil || opts.Chain == nil {
		return nil, fmt.Errorf("ftsservice: incomplete options")
	}
	if opts.DBLockAttempts < 1 {
		return nil, fmt.Errorf("ftsservice: DBLockAttempts %d: an index write needs at least one try", opts.DBLockAttempts)
	}
	if opts.WriteIdle < 0 {
		return nil, fmt.Errorf("ftsservice: WriteIdle %v is negative", opts.WriteIdle)
	}
	if opts.ReconcileAfter < 0 {
		return nil, fmt.Errorf("ftsservice: ReconcileAfter %v is negative", opts.ReconcileAfter)
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.HandleIdleTimeout <= 0 {
		return nil, fmt.Errorf("ftsservice: HandleIdleTimeout %v: an unused handle needs a time to close", opts.HandleIdleTimeout)
	}
	// Memoise the per-driver backend once: mailboxFor caches a per-user handle,
	// so without this the builder runs per account and holds one backend (and
	// one write semaphore) per user -- the second-heaviest write path after LMTP
	// (#1149).
	opts.MailboxByDriver = mailbox.MemoizeByDriver(opts.MailboxByDriver)
	if err := checkIndexRoot(opts.IndexRoot); err != nil {
		return nil, err
	}
	if opts.LockMailbox == nil {
		opts.LockMailbox = func(_, _ string, fn func() error) error { return fn() }
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts:          opts,
		exclude:       NewExclusion(opts.AutoindexExclude, opts.SpecialUseDefaults, opts.Separator),
		builder:       buildmail.New(opts.Build, opts.Chain),
		queue:         newQueue(),
		optimizeQueue: newOptimizeQueue(),
		users:         map[string]*userHandle{},
		lag:           newLagTracker(),
		stop:          cancel,
	}
	// Wired before any worker starts, so the field write inside
	// SetOptimizeCallback happens-before every goroutine that could read it. An
	// engine that doesn't grow shards unboundedly simply doesn't implement
	// OptimizeNotifier.
	if on, ok := opts.Engine.(fts.OptimizeNotifier); ok {
		on.SetOptimizeCallback(s.enqueueOptimize)
	}
	for i := 0; i < opts.Workers; i++ {
		s.wg.Add(1)
		go s.worker(ctx)
	}
	s.wg.Add(1)
	go s.optimizeWorker(ctx)
	s.wg.Add(1)
	go s.lagSampler(ctx.Done(), lagSampleInterval)
	s.wg.Add(1)
	go s.idleSweeper(ctx)
	if opts.WriteIdle > 0 {
		s.wg.Add(1)
		go s.writeSweeper(ctx)
	}
	return s, nil
}

// Close drains the workers and closes every open user index.
func (s *Service) Close() error {
	s.stop()
	s.queue.close()
	s.optimizeQueue.close()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	for _, h := range s.users {
		if err := closeHandle(h); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.users = map[string]*userHandle{}
	return firstErr
}

// handle returns the user's open handle, creating it if needed, and marks it
// in use. Every caller must release it.
//
// A handle owns a writable Xapian database per mailbox, and that database
// holds the on-disk write lock for as long as it is open. Cached forever, a
// user who moves to another backend leaves this one holding the lock and the
// new owner can never index them (#1396) -- so the cache is now bounded by
// idleness rather than by process lifetime.
func (s *Service) handle(user string) (*userHandle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h, ok := s.users[user]; ok {
		h.inUse++
		h.lastUsed = time.Now()
		return h, nil
	}
	info, err := s.opts.ResolveUser(user)
	if err != nil {
		return nil, fmt.Errorf("ftsservice: userdb %s: %w", user, err)
	}
	ui, err := s.opts.Engine.OpenUser(context.Background(), userRefFor(info, s.indexRoot(info)))
	if err != nil {
		return nil, err
	}
	h := &userHandle{
		info: info,
		ui:   ui,
		box:  s.mailboxFor(info).OpenUser(info),
		idx:  s.opts.Index.OpenUser(info),
	}
	h.inUse = 1
	h.lastUsed = time.Now()
	s.users[user] = h
	return h, nil
}

// mailboxOf pairs the handle's halves once (#1715).
func (h *userHandle) mailboxOf() mailbox.Box {
	h.mboxOnce.Do(func() { h.mbox = mailboxbase.Open(h.box, h.idx) })
	return h.mbox
}

// release marks an operation on a handle finished. Idleness is measured from
// the last release, so a long indexing run counts as work throughout.
func (s *Service) release(h *userHandle) {
	if h == nil {
		return
	}
	s.mu.Lock()
	if h.inUse > 0 {
		h.inUse--
	}
	h.lastUsed = time.Now()
	s.mu.Unlock()
}

// startWrite marks an operation that may open the index for writing; the
// returned func ends it.
func (s *Service) startWrite(h *userHandle) func() {
	s.mu.Lock()
	h.writing++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		h.writing--
		h.wrote = s.opts.Clock()
		s.mu.Unlock()
	}
}

// writeSweeper gives up the write locks of the users nobody writes for: one
// who moved to another backend is indexed there only once this one lets go.
func (s *Service) writeSweeper(ctx context.Context) {
	defer s.wg.Done()
	t := time.NewTicker(max(s.opts.WriteIdle/4, 1))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.releaseIdleWrites()
		}
	}
}

func (s *Service) releaseIdleWrites() {
	if s.opts.WriteIdle == 0 {
		return
	}
	now := s.opts.Clock()
	type due struct {
		user string
		h    *userHandle
	}
	var idle []due
	s.mu.Lock()
	for user, h := range s.users {
		if h.writing == 0 && !h.wrote.IsZero() && now.Sub(h.wrote) >= s.opts.WriteIdle {
			h.wrote = time.Time{}
			h.inUse++ // the handle is not closed under this
			idle = append(idle, due{user, h})
		}
	}
	s.mu.Unlock()
	for _, d := range idle {
		if w, ok := d.h.ui.(fts.WriteReleaser); ok {
			released, err := w.ReleaseWrite()
			if err != nil {
				slog.Warn("fts: closing an idle write shard failed", "user", d.user, "err", err)
			} else if released {
				metricWriteReleased.Inc()
				slog.Debug("fts: closed idle write shard, released its write lock", "user", d.user)
			}
		}
		s.mu.Lock()
		d.h.inUse-- // not a use: lastUsed stays
		s.mu.Unlock()
	}
}

// handleIdleTimeout is how long a user handle may sit unused before it is
// closed and its write lock released.
func (s *Service) handleIdleTimeout() time.Duration {
	return s.opts.HandleIdleTimeout
}

// idleSweeper closes handles nobody has touched for the idle timeout. The
// write lock goes with them, which is the point: a user who moved away is not
// coming back to this process, and nothing else can tell us so (#1396).
func (s *Service) idleSweeper(ctx context.Context) {
	defer s.wg.Done()
	every := s.handleIdleTimeout() / 4
	if every < time.Second {
		every = time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.sweepIdleHandles(s.handleIdleTimeout())
		}
	}
}

func (s *Service) sweepIdleHandles(idle time.Duration) {
	now := time.Now()
	type closing struct {
		user string
		h    *userHandle
		idle time.Duration
	}
	var due []closing
	s.mu.Lock()
	for user, h := range s.users {
		// In use means work in flight -- a commit, a search, a rescan. Closing
		// under it would tear the index out from beneath a write.
		if h.inUse > 0 {
			continue
		}
		if age := now.Sub(h.lastUsed); age >= idle {
			due = append(due, closing{user: user, h: h, idle: age})
			delete(s.users, user)
		}
	}
	s.mu.Unlock()

	for _, c := range due {
		// Closed outside the lock, and the entry is already gone from the map:
		// a caller arriving now opens a fresh handle while this one is still
		// closing. That is safe only because the engine tolerates two opens of
		// the same index within one process -- Xapian's lock is a POSIX fcntl
		// lock, which does not conflict between descriptors of one process.
		// An engine that locks per handle would need the close to finish
		// first, and this is the line that says so.
		closeHandle(c.h) //nolint:errcheck
		ftsHandlesEvicted.Inc()
		// Logged rather than inferred from the absence of errors: this is the
		// moment another backend can take over the user's index.
		slog.Info("fts: closed idle user handle, released its write lock",
			"user", c.user, "idle", c.idle.Round(time.Second))
	}
}

// closeHandle is the one place a handle is torn down, so the sweeper and
// shutdown cannot drift apart in what they release. Returns the index's close
// error, which is the only one shutdown reports; the mailbox and index handles
// are best-effort on the way out either way.
func closeHandle(h *userHandle) error {
	var err error
	if h.ui != nil {
		err = h.ui.Close()
	}
	if h.box != nil {
		h.box.Close() //nolint:errcheck
	}
	if h.idx != nil {
		h.idx.Close() //nolint:errcheck
	}
	return err
}

// mailboxFor selects the backend matching the user's storage driver, falling
// back to the global Mailbox when no per-driver factory is wired or the driver
// is the global default.
func (s *Service) mailboxFor(info *mailbox.UserInfo) mailbox.MailboxBackend {
	if info.Driver != "" && s.opts.MailboxByDriver != nil {
		if mb := s.opts.MailboxByDriver(info.Driver); mb != nil {
			return mb
		}
	}
	return s.opts.Mailbox
}

// checkIndexRoot refuses a root that resolves to the same directory for every
// user.
//
// The per-folder subpath below the root separates mailboxes, not accounts, so a
// template naming no user puts alice's INBOX index and bob's at the same path.
// That is not over-indexing, which is recoverable; it is two accounts writing
// the same files. Refusing to start is the only answer that does not corrupt
// something quietly.
func checkIndexRoot(tmpl string) error {
	if tmpl == "" {
		return nil
	}
	// Answered by resolving, not by reading the template.
	//
	// Every syntactic version of this check has been wrong in a new way: the
	// first accepted any variable, so %d (a whole domain) and %n (a local part
	// repeated across domains) passed; the second looked for those two by
	// substring, so "%%d" -- an escaped percent followed by a literal d --
	// counted as a domain, and a hash variable like %2.256Nu counted as
	// nothing at all, though it is per-account and the sandbox uses that form
	// for VOLATILEDIR (#1095).
	//
	// Resolving three accounts and requiring three answers asks the question
	// the check is for. It is immune to the escaping, to hash variables, and
	// to whatever the expander grows next, because it uses the expander.
	probes := []*mailbox.UserInfo{
		{Username: "probe-a@probe-one.invalid", Home: "/probe/probe-one.invalid/probe-a"},
		{Username: "probe-b@probe-one.invalid", Home: "/probe/probe-one.invalid/probe-b"},
		{Username: "probe-a@probe-two.invalid", Home: "/probe/probe-two.invalid/probe-a"},
	}
	seen := make(map[string]string, len(probes))
	for _, p := range probes {
		root := mailbox.ExpandLocation(ftsPathOf(tmpl), p.Home, p.Username)
		if other, dup := seen[root]; dup {
			return fmt.Errorf("ftsservice: fts_index_root %q resolves to the same directory for %s and %s, "+
				"so their indexes would merge; name the account with %%h, %%u, ~/, or %%d together with %%n",
				tmpl, other, p.Username)
		}
		seen[root] = p.Username
	}
	return nil
}

// userRefFor builds the engine's view of a user. Extracted so the wiring can be
// asserted on its own: a path-derived engine that is not told the escape
// character silently names folders differently from the mail tree, and that is
// invisible from anywhere except the two paths side by side (#1053).
func userRefFor(info *mailbox.UserInfo, indexRoot string) fts.UserRef {
	return fts.UserRef{
		Username:   info.Username,
		IndexRoot:  indexRoot,
		Driver:     info.Driver,
		Separator:  info.Separator,
		EscapeChar: info.StorageEscapeChar,
	}
}

// ftsPathOf is the path half of an index-root setting; the driver half selects
// the store (ftsstore.New), so both halves are read by one parser.
func ftsPathOf(root string) string {
	_, path := ftsstore.DriverOf(root)
	return path
}

// indexRoot resolves where this user's FTS data lives: the configured root, or
// the index's own order. Changing it leaves old data; the index rebuilds.
func (s *Service) indexRoot(info *mailbox.UserInfo) string {
	if s.opts.IndexRoot != "" {
		return mailbox.ExpandLocation(ftsPathOf(s.opts.IndexRoot), info.Home, info.Username)
	}
	if info.IndexDir != "" {
		return info.IndexDir
	}
	if info.MailPath != "" {
		return info.MailPath
	}
	return info.Home
}

/* --- ftsproto.Service ------------------------------------------------------ */

// errNoMailboxGUID refuses a request whose mailbox carries no identity. The
// index is keyed by the GUID, so an empty one would name a path built from a
// value that is not there (#1183) -- the caller's bug, answered as one rather
// than written to disk.
var errNoMailboxGUID = errors.New("fts: mailbox GUID required")

func requireGUID(mbox fts.MailboxRef) error {
	if mbox.GUID == "" {
		return fmt.Errorf("%w (folder %q)", errNoMailboxGUID, mbox.Name)
	}
	return nil
}

func (s *Service) Index(user string, mbox fts.MailboxRef, maxUID uint32, maxRecent int) error {
	if err := requireGUID(mbox); err != nil {
		return err
	}
	// Autoindex only. Rescan and the search catch-up (Prepend) enqueue
	// directly, so an excluded mailbox stays searchable and stays rebuildable -
	// it is not pre-indexed, which is a different thing from unsearchable.
	if s.exclude.Excludes(mbox.Name) {
		metricAutoindexSkipped.Inc()
		slog.Debug("fts: autoindex skipped by exclusion", "user", user, "folder", mbox.Name)
		return nil
	}
	id := nextJobID()
	slog.Debug("fts: index job queued", "job_id", id, "user", user, "folder", mbox.Name, "guid", mbox.GUID,
		"uidvalidity", mbox.UIDValidity, "max_uid", maxUID, "max_recent", maxRecent, "priority", false)
	s.queue.push(job{id: id, user: user, mbox: mbox, maxUID: maxUID, maxRecent: maxRecent}, false)
	return nil
}

func (s *Service) Prepend(user string, mbox fts.MailboxRef, maxUID uint32) error {
	id := nextJobID()
	slog.Debug("fts: index job queued", "job_id", id, "user", user, "folder", mbox.Name, "guid", mbox.GUID,
		"uidvalidity", mbox.UIDValidity, "max_uid", maxUID, "priority", true)
	s.queue.push(job{id: id, user: user, mbox: mbox, maxUID: maxUID, front: true}, true)
	return nil
}

func (s *Service) Expunge(user string, mbox fts.MailboxRef, uid uint32, guid [16]byte) error {
	if err := requireGUID(mbox); err != nil {
		return err
	}
	if guid == ([16]byte{}) {
		// A caller that lost the identity finds out here, not from an index
		// answering with deleted mail (#1986).
		metricExpungeNoGUID.Inc()
		slog.Warn("fts: expunge names no message", "user", user, "folder", mbox.Name, "uid", uid)
		return fmt.Errorf("ftsservice: expunge of %s uid %d names no message", mbox.Name, uid)
	}
	h, err := s.handle(user)
	if err != nil {
		return err
	}
	defer s.release(h)
	// The index is the user's, so the lock is too: two folders' writers share
	// one file now (#1986).
	// The store answers both questions, and it has already lost this copy:
	// the retraction is tracked inside the same transaction (#1711).
	inFolder, anywhere, cerr := s.copiesLeft(h, mbox, guid, uid)
	if cerr != nil {
		return cerr
	}
	// One try, in the request: a held index answers at once and the folder's
	// next pass reconciles it, so a caller's connection never waits (#3092).
	wrote := s.startWrite(h)
	err = s.opts.tryLockIndex(user, func() error {
		return h.ui.Expunge(mbox, guid, inFolder, anywhere)
	})
	wrote()
	slog.Debug("fts: expunge document", "user", user, "folder", mbox.Name, "uid", uid,
		"in_folder", inFolder, "anywhere", anywhere, "ok", err == nil)
	if s.deferRetraction(user, mbox, uid, err) {
		return nil
	}
	return err
}

// copiesLeft asks the per-user GUID store what is left of a message after one
// copy went: in this folder, and anywhere at all.
func (s *Service) copiesLeft(h *userHandle, mbox fts.MailboxRef, guid [16]byte, uid uint32) (inFolder, anywhere bool, err error) {
	folder, err := hex.DecodeString(mbox.GUID)
	if err != nil || len(folder) != 16 {
		return false, false, fmt.Errorf("ftsservice: folder %q names no guid", mbox.Name)
	}
	var fg [16]byte
	copy(fg[:], folder)
	resolver, ok := h.idx.(mailbox.GUIDResolver)
	if !ok {
		return false, false, fmt.Errorf("ftsservice: this index resolves no GUID, so a retraction names no copy")
	}
	recs, err := resolver.GUIDCopies([][16]byte{guid})
	if err != nil {
		return false, false, fmt.Errorf("ftsservice: guid copies: %w", err)
	}
	for _, r := range recs {
		if r.FolderGUID == fg && r.UID == uid {
			continue // the copy just expunged, if the store has not caught up
		}
		anywhere = true
		if r.FolderGUID == fg {
			inFolder = true
		}
	}
	return inFolder, anywhere, nil
}

func (s *Service) Lookup(user string, mbox fts.MailboxRef, q fts.Query) (fts.Result, error) {
	if err := requireGUID(mbox); err != nil {
		return fts.Result{}, err
	}
	metricLookupTotal.Inc()
	h, err := s.handle(user)
	if err != nil {
		metricLookupErrors.Inc()
		return fts.Result{}, err
	}
	defer s.release(h)
	t0 := time.Now()
	res, err := s.lookupThrough(h, mbox, q)
	metricLookupDuration.Observe(time.Since(t0).Seconds())
	if err != nil {
		metricLookupErrors.Inc()
	} else {
		metricLookupCandidates.Observe(float64(len(res.Definite) + len(res.Maybe)))
	}
	// Term COUNT and result counts only - never the query terms (private content).
	slog.Debug("fts: lookup executed", "user", user, "folder", mbox.Name,
		"terms", len(q.Terms), "and_terms", q.AndTerms,
		"definite", len(res.Definite), "maybe", len(res.Maybe),
		"dur_ms", time.Since(t0).Milliseconds(), "err", err)
	return res, err
}

// LookupIn searches a set of folders with one query: the index is the user's,
// so a virtual mailbox asks once, not once per folder it draws from (#1986).
func (s *Service) LookupIn(user string, folders []fts.MailboxRef, q fts.Query) (fts.SetResult, error) {
	if len(folders) == 0 {
		return fts.SetResult{}, nil
	}
	guids := make([]string, 0, len(folders))
	for _, f := range folders {
		if err := requireGUID(f); err != nil {
			return fts.SetResult{}, err
		}
		guids = append(guids, f.GUID)
	}
	metricLookupTotal.Inc()
	h, err := s.handle(user)
	if err != nil {
		metricLookupErrors.Inc()
		return fts.SetResult{}, err
	}
	defer s.release(h)
	t0 := time.Now()
	res, err := h.ui.Lookup(guids, q)
	if err != nil {
		metricLookupErrors.Inc()
		return fts.SetResult{}, err
	}
	out, err := h.resolveSetHits(res, guids)
	metricLookupDuration.Observe(time.Since(t0).Seconds())
	if err == nil {
		metricLookupCandidates.Observe(float64(len(out.Definite) + len(out.Maybe)))
	}
	slog.Debug("fts: lookup over a folder set", "user", user, "folders", len(folders),
		"definite", len(out.Definite), "maybe", len(out.Maybe), "err", err)
	return out, err
}

// resolveSetHits turns the messages an engine answered with into every copy of
// them inside the set: the store holds each copy, and each is a hit.
func (h *userHandle) resolveSetHits(res fts.Result, folders []string) (fts.SetResult, error) {
	var out fts.SetResult
	if len(res.DefiniteGUIDs) == 0 && len(res.MaybeGUIDs) == 0 {
		return out, nil
	}
	resolver, ok := h.idx.(mailbox.GUIDResolver)
	if !ok {
		return out, fmt.Errorf("ftsservice: this index resolves no GUID, so a hit names no message")
	}
	in := make(map[string]bool, len(folders))
	for _, f := range folders {
		in[f] = true
	}
	hits := func(guids [][16]byte) ([]fts.FolderHit, error) {
		if len(guids) == 0 {
			return nil, nil
		}
		copies, err := resolver.GUIDCopies(guids)
		if err != nil {
			return nil, err
		}
		var list []fts.FolderHit
		for _, c := range copies {
			folder := hex.EncodeToString(c.FolderGUID[:])
			if in[folder] {
				list = append(list, fts.FolderHit{Folder: folder, UID: c.UID})
			}
		}
		return list, nil
	}
	var err error
	if out.Definite, err = hits(res.DefiniteGUIDs); err != nil {
		return out, err
	}
	out.Maybe, err = hits(res.MaybeGUIDs)
	return out, err
}

func (s *Service) Status(user string, mbox fts.MailboxRef) (fts.Status, error) {
	h, err := s.handle(user)
	if err != nil {
		return fts.Status{}, err
	}
	defer s.release(h)
	last, storedUIDV, sum, err := h.ui.Checkpoint(mbox)
	// A checkpoint recorded under a different UIDVALIDITY belongs to a mailbox
	// since recreated - report "not indexed" (last=0) so the client's catch-up
	// queues a reindex that resets it, rather than trust a stale
	// last_indexed_uid that suppresses indexing of the new low UIDs.
	staleUIDV := last > 0 && mbox.UIDValidity != 0 && storedUIDV != mbox.UIDValidity
	if staleUIDV {
		last = 0
	}
	slog.Debug("fts: status", "user", user, "folder", mbox.Name,
		"last_indexed_uid", last, "settings_checksum", sum,
		"stored_uidvalidity", storedUIDV, "mbox_uidvalidity", mbox.UIDValidity, "stale_uidvalidity", staleUIDV, "err", err)
	job, progress := s.queue.state(jobKey{user: user, folder: mbox.Name})
	return fts.Status{LastUID: last, Checksum: sum, Job: job, Progress: max(progress, last)}, err
}

func (s *Service) Rescan(user string, mbox fts.MailboxRef) error {
	if err := requireGUID(mbox); err != nil {
		return err
	}
	h, err := s.handle(user)
	if err != nil {
		return err
	}
	defer s.release(h)
	return s.opts.lockIndex(user, func() error {
		return s.rescanLocked(h, user, mbox)
	})
}

// RescanUser reconciles every selectable folder of one user under a single
// hold: a hold per folder makes the command queue behind itself (#1986).
func (s *Service) RescanUser(user string) ([]string, error) {
	h, err := s.handle(user)
	if err != nil {
		return nil, err
	}
	defer s.release(h)
	folders, err := h.box.ListFolders()
	if err != nil {
		return nil, fmt.Errorf("ftsservice: list folders: %w", err)
	}
	names := mailbox.SelectableNames(folders)
	done := make([]string, 0, len(names))
	err = s.opts.lockIndex(user, func() error {
		done = done[:0] // lockIndex may run this again
		live := make([]string, 0, len(names))
		for _, name := range names {
			mbox, rerr := h.mailboxRef(name)
			if rerr != nil {
				return rerr
			}
			if rerr := s.rescanLocked(h, user, mbox); rerr != nil {
				return rerr
			}
			live = append(live, mbox.GUID)
			done = append(done, name)
		}
		// A folder term naming a mailbox the account no longer has is one a
		// deletion never reached; no per-folder pass can see it (#2022).
		dropped, oerr := h.ui.DropOrphanFolders(live)
		if oerr != nil {
			return oerr
		}
		if dropped > 0 {
			slog.Info("fts: dropped orphan folder terms", "user", user, "folders", dropped)
		}
		return nil
	})
	return done, err
}

// Counts reports documents, live copies, and the distinct messages those
// copies are: after a reconcile documents == messages, and copies >= both.
func (s *Service) Counts(user string) (docs, copies, messages, unrecorded uint64, err error) {
	h, err := s.handle(user)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer s.release(h)
	folders, err := h.box.ListFolders()
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("ftsservice: list folders: %w", err)
	}
	names := mailbox.SelectableNames(folders)
	seen := make(map[[16]byte]struct{})
	// Copies the GUID store has no row for: a hit resolves through it, so
	// such a copy is unsearchable however well it is indexed (#2031).
	byFolder := make(map[[16]byte][]fts.Copy)
	err = s.opts.lockIndex(user, func() error {
		for _, name := range names {
			mbox, rerr := h.mailboxRef(name)
			if rerr != nil {
				return rerr
			}
			present, _, _, perr := s.presentCopies(h, mbox)
			if perr != nil {
				return perr
			}
			fg, ferr := hex.DecodeString(mbox.GUID)
			if ferr != nil || len(fg) != 16 {
				return fmt.Errorf("ftsservice: folder %q names no guid", mbox.Name)
			}
			var key [16]byte
			copy(key[:], fg)
			byFolder[key] = present
			for _, c := range present {
				copies++
				if c.GUID != ([16]byte{}) {
					seen[c.GUID] = struct{}{}
				}
			}
		}
		unrecorded = s.copiesWithoutARow(h, byFolder)
		n, derr := h.ui.DocCount()
		if derr != nil {
			return derr
		}
		docs = n
		return nil
	})
	return docs, copies, uint64(len(seen)), unrecorded, err
}

// copiesWithoutARow counts the live copies the GUID store does not record.
func (s *Service) copiesWithoutARow(h *userHandle, byFolder map[[16]byte][]fts.Copy) uint64 {
	resolver, ok := h.idx.(mailbox.GUIDResolver)
	if !ok {
		return 0
	}
	var guids [][16]byte
	for _, copies := range byFolder {
		for _, c := range copies {
			guids = append(guids, c.GUID)
		}
	}
	recs, err := resolver.GUIDCopies(guids)
	if err != nil {
		return 0
	}
	type place struct {
		folder [16]byte
		uid    uint32
	}
	recorded := make(map[place]struct{}, len(recs))
	for _, r := range recs {
		recorded[place{r.FolderGUID, r.UID}] = struct{}{}
	}
	var missing uint64
	for folder, copies := range byFolder {
		for _, c := range copies {
			if _, ok := recorded[place{folder, c.UID}]; !ok {
				missing++
			}
		}
	}
	return missing
}

// DropFolder retracts a mailbox the account no longer has: its documents lose
// its terms, and a document no folder names goes with them (#2022).
func (s *Service) DropFolder(user string, mbox fts.MailboxRef) error {
	h, err := s.handle(user)
	if err != nil {
		return err
	}
	defer s.release(h)
	return s.opts.lockIndex(user, func() error {
		if err := h.ui.DropFolder(mbox); err != nil {
			return err
		}
		s.retract.take(jobKey{user: user, folder: mbox.Name})
		s.excess.clear(jobKey{user: user, folder: mbox.Name})
		return nil
	})
}

// commitPass writes a pass's batch and checkpoint; STATUS says committing meanwhile (#3111).
func (s *Service) commitPass(key jobKey, write func() error) error {
	return s.queue.commit(key, func() error {
		if s.opts.beforeCommit != nil {
			s.opts.beforeCommit()
		}
		return write()
	})
}

// expungedMidJob reports whether the record this job read is gone by now, by
// the message it was: a uid alone is reused (#2026).
func (s *Service) expungedMidJob(h *userHandle, folderID uint64, m *mailbox.MessageMeta) bool {
	if s.opts.beforeIndexWrite != nil {
		s.opts.beforeIndexWrite(m.UID)
	}
	return !s.recordStillLive(h, folderID, m)
}

// recordStillLive asks the mail index whether the record this job read is
// still there, by the message it was: a uid alone is reused (#2026).
func (s *Service) recordStillLive(h *userHandle, folderID uint64, m *mailbox.MessageMeta) bool {
	recs, err := h.idx.GetMessages(folderID, mailbox.SeqSet{{From: m.UID, To: m.UID}})
	if err != nil {
		return true // an unreadable index is not an expunge
	}
	for _, r := range recs {
		if r.UID == m.UID && (m.GUID == [16]byte{} || r.GUID == m.GUID) {
			return true
		}
	}
	return false
}

// mailboxRef names one folder the way the index knows it: by its own GUID,
// never by a number this process assigned (#1995).
func (h *userHandle) mailboxRef(name string) (fts.MailboxRef, error) {
	f, err := h.mailboxOf().Folder(name, 0)
	if err != nil {
		return fts.MailboxRef{}, fmt.Errorf("ftsservice: open folder %q: %w", name, err)
	}
	return fts.MailboxRef{
		Name:        f.Name,
		GUID:        hex.EncodeToString(f.GUID[:]),
		UIDValidity: f.UIDValidity,
	}, nil
}

// rescanLocked is the reconciliation itself, with the user's index already
// held by the caller.
func (s *Service) rescanLocked(h *userHandle, user string, mbox fts.MailboxRef) error {
	present, maxUID, uidValidity, err := s.presentCopies(h, mbox)
	if err != nil {
		return err
	}
	missing, err := h.ui.Rescan(mbox, present)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		// The checkpoint may sit above the gaps; reset it so the walk revisits
		// the missing range.
		low := missing[0]
		if err := h.ui.SetCheckpoint(mbox, low-1, uidValidity, s.opts.Chain.SettingsChecksum()); err != nil {
			return err
		}
		rid := nextJobID()
		slog.Debug("fts: index job queued", "job_id", rid, "user", user, "folder", mbox.Name,
			"uidvalidity", uidValidity, "max_uid", maxUID, "priority", false, "source", "rescan")
		s.queue.push(job{id: rid, user: user, mbox: mbox, maxUID: maxUID}, false)
	}
	slog.Debug("fts: rescan reconciled", "user", user, "folder", mbox.Name,
		"present", len(present), "missing", len(missing), "max_uid", maxUID, "reindex_queued", len(missing) > 0)
	return nil
}

func (s *Service) Optimize(user string) error {
	h, err := s.handle(user)
	if err != nil {
		return err
	}
	defer s.release(h)
	// One index, one lock: every writer of it -- index jobs, rescan,
	// auto-optimize -- takes FTSKey(user, "") now (#1176, #1986).
	for _, mbox := range h.ui.Mailboxes() {
		if err := s.optimize(h, user, mbox); err != nil {
			return err
		}
	}
	return s.sweep(h, user)
}

// enqueueOptimize implements fts.OptimizeNotifier - the engine's write path
// calls this synchronously when a mailbox crosses its shard threshold. It must
// stay fast: optimizeQueue.push takes its own small mutex and returns, no
// compaction happens here.
func (s *Service) enqueueOptimize(user fts.UserRef, mbox fts.MailboxRef) {
	s.optimizeQueue.push(user, mbox)
}

/* --- worker ----------------------------------------------------------------- */

func (s *Service) worker(ctx context.Context) {
	defer s.wg.Done()
	for {
		j, ok := s.queue.pop(ctx)
		if !ok {
			return
		}
		metricQueueDepth.Set(float64(s.queue.depth()))
		// Deferred immediately: a mailbox stays claimed for the whole pass, so
		// a return, an error or a panic must all release it. Missing this leaves
		// that mailbox claimed forever - silently unindexed mail, which is the
		// worst failure this service has.
		s.runPass(j)
	}
}

// runPass indexes one mailbox and always releases it, whatever happens.
func (s *Service) runPass(j job) {
	defer s.queue.done(j)
	t0 := time.Now()
	err := s.runIndex(j)
	elapsed := time.Since(t0)
	metricIndexDuration.Observe(elapsed.Seconds())
	// Busy time accumulates whatever the pass returned: a worker occupied by a
	// failing pass is just as unavailable as one doing useful work, and
	// utilisation that ignored failures would overstate spare capacity exactly
	// when there is none.
	metricWorkerBusySeconds.Add(elapsed.Seconds())
	if err == nil {
		return
	}
	// Lock contention is not a failure: the pass is rescheduled rather than
	// lost, and counted separately so a busy mailbox does not read as a broken
	// one (#1004).
	if isContention(err) && s.deferJob(j, err) {
		return
	}
	metricIndexErrors.Inc()
	slog.Error("fts: index job failed",
		"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "err", err)
	// Recovery: a broken/closed engine handle stays broken for every subsequent
	// job unless reopened. Drop the cached user handle so the next job re-opens
	// a fresh index - the engine also self-heals its write shard, but evicting
	// here recovers even a wholesale-poisoned UserIndex without an operator
	// deleting the on-disk index.
	if reason := brokenEngineReason(err); reason != "" {
		metricRecoveryTotal.WithLabelValues(reason).Inc()
		s.evict(j.user)
		slog.Warn("fts: engine reported a broken index, evicted user handle for reopen",
			"user", j.user, "folder", j.mbox.Name, "reason", reason)
	}
	// A failed write left the checkpoint where it was: the pass runs again, on
	// the handle reopened above when the engine is broken.
	if !isContention(err) && isWriteError(err) {
		s.deferJob(j, err)
	}
}

// optimizeWorker drains the auto-optimize queue one mailbox at a time: a
// single dedicated goroutine, separate from the index workers, so a long
// compaction never blocks indexing of other users/mailboxes.
func (s *Service) optimizeWorker(ctx context.Context) {
	defer s.wg.Done()
	for {
		j, ok := s.optimizeQueue.pop(ctx)
		if !ok {
			return
		}
		s.runOptimize(j)
		// Cleared only after the run finishes (not on pop): a rotation that
		// happens while this compaction is in flight must be able to queue
		// a fresh pass afterward, since it wasn't covered by this run.
		s.optimizeQueue.done(j.user, j.mbox)
	}
}

func (s *Service) runOptimize(j optimizeJob) {
	h, err := s.handle(j.user.Username)
	if err != nil {
		slog.Warn("fts: auto-optimize could not open user handle",
			"user", j.user.Username, "folder", j.mbox.Name, "err", err)
		return
	}
	defer s.release(h)
	if err := s.optimize(h, j.user.Username, j.mbox); err != nil {
		slog.Warn("fts: auto-optimize failed",
			"user", j.user.Username, "folder", j.mbox.Name, "err", err)
		return
	}
	if err := s.sweep(h, j.user.Username); err != nil {
		slog.Warn("fts: auto-optimize swept nothing",
			"user", j.user.Username, "err", err)
	}
}

// brokenEngineReason returns a bounded label when err indicates the engine's
// on-disk index or open handle is unusable (a Xapian DatabaseClosedError, or
// the rev-file open/write failure that wedges a flatcurve shard), "" otherwise.
// A false positive only costs a handle reopen, so the match is deliberately
// broad.
func brokenEngineReason(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	// Map each marker to a bounded metric label (fts_recovery_total{reason}).
	for _, m := range []struct{ marker, reason string }{
		{"DatabaseClosedError", "database_closed"},
		{"Database has been closed", "database_closed"},
		{"DatabaseOpeningError", "database_opening"},
		{"Couldn't write new rev file", "rev_file"},
	} {
		if strings.Contains(msg, m.marker) {
			return m.reason
		}
	}
	return ""
}

// evict closes and drops the cached handle for user so the next handle() reopens
// a fresh index. Safe when no handle is cached.
func (s *Service) evict(user string) {
	s.mu.Lock()
	h, ok := s.users[user]
	if ok {
		delete(s.users, user)
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	_ = h.ui.Close()
	if h.box != nil {
		h.box.Close() //nolint:errcheck
	}
	if h.idx != nil {
		h.idx.Close() //nolint:errcheck
	}
}

func (s *Service) presentCopies(h *userHandle, mbox fts.MailboxRef) (copies []fts.Copy, maxUID, uidValidity uint32, err error) {
	if s.opts.onPresentRead != nil {
		s.opts.onPresentRead()
	}
	folder, err := h.mailboxOf().Folder(mbox.Name, mbox.UIDValidity)
	if err != nil {
		// A folder with no index yet holds no messages to compare against. The
		// index backend runs with WithNoCreate (#993), so this is the normal
		// answer for such a folder, not a fault: an indexer observes, it does
		// not create the mail index a session owns.
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, 0, nil
		}
		return nil, 0, 0, fmt.Errorf("ftsservice: open folder: %w", err)
	}
	// Deliberately the locked read. This answer feeds Rescan, which decides
	// which documents are DROPPED from the search index - and that is not the
	// monotonic kind of write the indexer does. Indexing a message late fixes
	// itself on the next pass; dropping the document of a message that exists
	// does not, and search misses it silently until something rescans. The
	// classification in #1249 filed both FTS reads under one line; they are two
	// different answers and only one of them is self-correcting.
	msgs, err := h.idx.GetMessages(folder.ID, mailbox.SeqSet{})
	if err != nil {
		return nil, 0, 0, fmt.Errorf("ftsservice: list messages: %w", err)
	}
	copies = make([]fts.Copy, 0, len(msgs))
	for _, m := range msgs {
		copies = append(copies, fts.Copy{UID: m.UID, GUID: m.GUID})
		if m.UID > maxUID {
			maxUID = m.UID
		}
	}
	return copies, maxUID, folder.UIDValidity, nil
}

func (s *Service) runIndex(j job) error {
	h, err := s.handle(j.user)
	if err != nil {
		return err
	}
	defer s.release(h)
	tStart := time.Now()
	checksum := s.opts.Chain.SettingsChecksum()

	// Snapshot the folder (outside the lock): its UIDVALIDITY is the
	// authoritative current value - the Index/autoindex path often sends
	// MailboxRef.UIDValidity=0, so the checkpoint compare must use the folder's
	// own value, not the job's.
	folder, err := h.mailboxOf().Folder(j.mbox.Name, j.mbox.UIDValidity)
	if err != nil {
		// Nothing indexed yet means nothing to index - see presentCopies.
		if errors.Is(err, os.ErrNotExist) {
			slog.Debug("ftsservice: folder has no index yet, skipping",
				"user", j.user, "folder", j.mbox.Name)
			s.retract.take(j.key())
			s.excess.clear(j.key())
			return nil
		}
		return fmt.Errorf("ftsservice: open folder: %w", err)
	}
	curUIDV := folder.UIDValidity
	// A folder piling up mail nobody reads is not autoindexed; the same \Recent
	// mark as IMAP's, read without a sync (fts_autoindex_max_recent_msgs).
	if j.maxRecent > 0 && folder.Recent > uint32(j.maxRecent) {
		metricAutoindexSkippedRecent.Inc()
		slog.Debug("fts: autoindex skipped, too many recent", "user", j.user, "folder", j.mbox.Name,
			"recent", folder.Recent, "max_recent", j.maxRecent)
		return nil
	}
	// The indexer's answer moves a checkpoint, which is a write - but a
	// monotonic one: indexing fewer messages than exist means the next pass
	// catches up, and the checkpoint only ever moves forward. So a snapshot one
	// delivery behind costs a later index, never a lost document, and the read
	// can skip the cross-process lock (#1249).
	msgs, err := h.mailboxOf().Messages(folder.ID, mailbox.SeqSet{})
	if err != nil {
		// Deleted before its pass: nothing to index, DROPFOLDER takes its documents (#3105).
		if errors.Is(err, mailbox.ErrFolderGone) {
			slog.Debug("ftsservice: folder deleted before its pass, skipping",
				"user", j.user, "folder", j.mbox.Name)
			s.retract.take(j.key())
			s.excess.clear(j.key())
			return nil
		}
		return fmt.Errorf("ftsservice: list messages: %w", err)
	}

	indexedCount, skippedCount := 0, 0
	// What the last commit covered: a try that ends without one wrote nothing.
	committed, committedSkips := 0, 0
	// Everything from the checkpoint read through the checkpoint write runs
	// under the per-mailbox lock: concurrent index jobs for the SAME mailbox
	// must not race the read-modify-write of last_indexed_uid and clobber each
	// other's progress. Different mailboxes/users are keyed separately and
	// index in parallel.
	defer s.startWrite(h)()
	err = s.opts.lockIndex(j.user, func() error {
		indexedCount, skippedCount = committed, committedSkips // lockIndex may run this again
		last, storedUIDV, storedSum, cerr := h.ui.Checkpoint(j.mbox)
		if cerr != nil {
			return cerr
		}
		// Decide whether the checkpoint is stale and the index must rebuild:
		//  - settings changed: query-time tokenization no longer matches;
		//  - UIDVALIDITY changed: the mailbox was recreated, so the stale
		//    last_indexed_uid can sit above the new low UIDs and silently
		//    suppress indexing of every new message.
		reset := ""
		if last > 0 && storedSum != checksum {
			reset = "settings"
		} else if last > 0 && curUIDV != 0 && storedUIDV != curUIDV {
			reset = "uidvalidity"
		}
		slog.Debug("fts: index run start", "job_id", j.id, "user", j.user, "folder", j.mbox.Name,
			"checkpoint_uid", last, "target_max_uid", j.maxUID,
			"stored_checksum", storedSum, "current_checksum", checksum,
			"stored_uidvalidity", storedUIDV, "current_uidvalidity", curUIDV, "reset", reset)
		if reset != "" {
			slog.Info("fts: resetting mailbox index", "job_id", j.id, "user", j.user, "folder", j.mbox.Name, "reason", reset)
			// Never nil: with one index per user an empty live set reads as
			// "every document is stale" and takes the account with it (#2019).
			live, _, _, perr := s.presentCopies(h, j.mbox)
			if perr != nil {
				return perr
			}
			if _, rerr := h.ui.Rescan(j.mbox, live); rerr != nil {
				return rerr
			}
			last = 0
		} else if rerr := s.reconcileIfStale(h, j, msgs, last); rerr != nil {
			return rerr
		}
		if j.maxUID <= last {
			slog.Debug("fts: index run skipped, already current",
				"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "checkpoint_uid", last, "target_max_uid", j.maxUID)
			return nil
		}

		// Under user_key: password no key of the folder opens without the
		// owner's session: nothing is opened, each message waits for the
		// key, counted once, and the checkpoint stays where it is, so the
		// pass after the key opens (a password cleared, say) indexes them
		// (docs-internal#402).
		if locked, lerr := folderKeyLocked(h, j.mbox.Name); lerr != nil {
			return lerr
		} else if locked {
			n := s.countLockedOnce(j.user, j.mbox.Name, msgs, last, j.maxUID)
			slog.Debug("fts: folder key locked, nothing opened",
				"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "checkpoint_uid", last, "newly_skipped", n)
			return nil
		}

		upd, err := h.ui.BeginUpdate(j.mbox)
		if err != nil {
			return err
		}
		indexed := last
		batch := 0
		marked := false // folder flagged for heal this scan; gate repeat marks

		// Only the messages this pass will index are read: prefetching the
		// ones it skips would waste the window on work already done.
		todo := make([]*mailbox.MessageMeta, 0, len(msgs))
		for _, m := range msgs {
			if m.UID <= last || m.UID > j.maxUID {
				continue
			}
			todo = append(todo, m)
		}

		if s.opts.afterList != nil {
			s.opts.afterList()
		}
		fetchCtx, cancelFetch := context.WithCancel(context.Background())
		defer cancelFetch()
		fetch := newFetcher(h, j.mbox.Name, s.prefetchOptions())
		src := fetch.run(fetchCtx, todo)

		for item := range src {
			m := item.meta
			err := s.indexOne(j.mbox, item, upd)
			// The window frees as soon as the bytes are consumed, whatever the
			// outcome: holding a failed message's reservation would shrink the
			// window for every message after it.
			fetch.release(int64(m.Size))
			// A body sealed to a key this process cannot open (user_key:
			// password) is neither a hole nor corruption: the run stops before
			// it, the checkpoint stays, and the messages from here on wait for
			// the key (MAILCRYPT §14.4).
			if errors.Is(err, mailcrypt.ErrUserKeyLocked) {
				mailcrypt.CountLocked("fts")
				slog.Debug("fts: message key locked, indexing stops before it",
					"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "uid", m.UID)
				// The read failed before any document was begun: nothing to
				// roll back.
				cancelFetch()
				break
			}
			// The index failed, not m: the document it could not write is the one
			// before m, and the engine dropped all since the last commit. So none
			// of them counts and the pass runs again (#3133).
			if isWriteError(err) {
				if rerr := upd.Rollback(); rerr != nil {
					slog.Error("fts: rollback after a failed index write also failed",
						"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "uid", m.UID, "err", rerr)
				}
				return err
			}
			// A read that failed because the message was expunged meanwhile is
			// an expunge, not a hole or corruption (#2257); the box decides it.
			gone := errors.Is(err, mailbox.ErrExpunged)
			if err != nil && !gone {
				var buildErr *buildError
				if errors.As(err, &buildErr) {
					// A partially built document must not flush into the shard
					// on the next message's first SetBuildKey.
					if rerr := upd.Rollback(); rerr != nil {
						slog.Error("fts: rollback after a build failure also failed",
							"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "uid", m.UID, "err", rerr)
					}
				}
				skippedCount++
				metricIndexSkipped.WithLabelValues(skipReason(err)).Inc()
				// The run continues and the checkpoint moves past it. Halting
				// here meant a message that can never succeed stopped its
				// folder forever, and a search spanning folders turned that
				// into no search at all for the account (#1219). What is lost
				// is a hole in the index, so it is counted and logged loudly:
				// a rescan is how a hole is filled, and the counter is what
				// says one is needed.
				slog.Warn("fts: message skipped, its content will not be searchable until a rescan",
					"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "uid", m.UID,
					"reason", skipReason(err), "err", err)
				// Flag the folder for a reactive heal once per scan, not per
				// message: a mailbox full of vanished files must not pay an
				// OpenFolder+mark for each one.
				if !marked && h.mailboxOf().MarkCorruptOnFetchErr(j.mbox.Name, err) {
					marked = true
				}
			} else if gone || s.expungedMidJob(h, folder.ID, m) {
				// Expunged mid-job: where the body outlives the record the
				// fetch still succeeds, and so would the document (#2026).
				if rerr := upd.Rollback(); rerr != nil {
					slog.Error("fts: rollback of a document for an expunged message failed",
						"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "uid", m.UID, "err", rerr)
				}
				metricIndexExpungedMidJob.Inc()
				slog.Debug("fts: message expunged while indexing, document not written",
					"job_id", j.id, "user", j.user, "folder", j.mbox.Name, "uid", m.UID)
			} else {
				indexedCount++
			}
			indexed = m.UID
			s.queue.progressed(j.key(), m.UID)
			batch++
			if batch >= s.opts.CommitLimit {
				if err := s.commitPass(j.key(), func() error {
					if err := upd.Commit(); err != nil {
						return err
					}
					return h.ui.SetCheckpoint(j.mbox, indexed, curUIDV, checksum)
				}); err != nil {
					return err
				}
				committed, committedSkips = indexedCount, skippedCount
				batch = 0
			}
		}
		if err := s.commitPass(j.key(), func() error {
			if err := upd.Commit(); err != nil {
				return err
			}
			// Recorded from the list this pass already read: whatever is left above
			// the checkpoint is what search will not find. Costs no extra reads.
			s.lag.observe(j.key(), msgs, indexed)
			if indexed != last {
				return h.ui.SetCheckpoint(j.mbox, indexed, curUIDV, checksum)
			}
			return nil
		}); err != nil {
			return err
		}
		committed, committedSkips = indexedCount, skippedCount
		return nil
	})
	metricIndexMessages.Add(float64(committed))
	slog.Debug("fts: index run done", "job_id", j.id, "user", j.user, "folder", j.mbox.Name,
		"messages_in_folder", len(msgs), "indexed", committed, "skipped", committedSkips,
		"dur_ms", time.Since(tStart).Milliseconds(), "err", err)
	return err
}

// prefetchOptions renders the configured window. Prefetching is advisory: with
// a depth below two the fetcher reads one message at a time, which is the
// previous behaviour and the whole of it - there is no second code path for a
// deployment that turns it off.
func (s *Service) prefetchOptions() prefetchOptions {
	return prefetchOptions{Depth: s.opts.PrefetchDepth, MaxBytes: s.opts.PrefetchMaxBytes}
}

// indexOne feeds one already-read message to the engine. Reading happens in the
// fetcher, so what is timed here is tokenisation alone - the split the earlier
// metrics could not make, because the body used to be read from inside Build.
func (s *Service) indexOne(mbox fts.MailboxRef, item fetched, upd fts.Update) error {
	m := item.meta
	if item.err != nil {
		// The read failed for THIS uid. Surfacing it against the right message
		// is what keeps the checkpoint honest: the caller skips this uid and
		// moves past it deliberately, rather than halting on a message it
		// cannot name.
		return item.err
	}

	tBuild := time.Now()
	report, err := s.builder.BuildMessage(m.UID, m.GUID, bytes.NewReader(item.body), upd)
	metricBuild.Observe(time.Since(tBuild).Seconds())
	if err != nil {
		return &buildError{err: err}
	}
	if report.Repaired {
		// Reported here because this is where the message can be found again:
		// the mailbox, its GUID and the file are what an operator opens to see
		// for themselves why it was damaged.
		slog.Warn("fts: message MIME was damaged, indexed after repair",
			"folder", mbox.Name, "mailbox_guid", mbox.GUID,
			"uid", m.UID, "guid", mailbox.FormatObjectID(m.GUID),
			"dropped_header_lines", report.DroppedHeaderLines, "err", report.Cause)
	}
	// Per-message breadcrumb: which UID/file was fed to the engine. Metadata
	// only (size is the index-time signal for "was there anything to
	// tokenize").
	slog.Debug("fts: message indexed", "folder", mbox.Name, "guid", mbox.GUID,
		"uid", m.UID, "size", m.Size, "alt_tier", m.AltTier)
	return nil
}

// buildError tags an indexOne failure as coming from buildmail's Build (a
// content/config problem) rather than Fetch (a storage/read problem). What it
// buys is the rollback above: a partially built document must not flush into
// the shard on the next message's first SetBuildKey.
//
// It no longer decides whether the run continues. It once halted the run
// without advancing the checkpoint, so that a fixed decoder config would
// retry the message -- until #1219, where a message that could never build
// stopped its folder for ever and a search spanning folders became no search
// at all. Both kinds are skipped, counted and logged now.
type buildError struct{ err error }

func (e *buildError) Error() string { return e.err.Error() }
func (e *buildError) Unwrap() error { return e.err }

// skipReason classifies why a message could not be indexed, for the counter.
// Coarse on purpose: an operator needs to know whether the holes are storage
// (a disk or a mount) or content, not the exact error string, which is in the
// log line beside it.
func skipReason(err error) string {
	switch {
	case errors.Is(err, mailbox.ErrCorruptStorage), errors.Is(err, os.ErrNotExist),
		errors.Is(err, os.ErrPermission):
		// A body the process may not open is a body it did not read, and an
		// operator watching reason=read is watching for exactly that.
		return "read"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "read"
	default:
		return "other"
	}
}

// resolveHits turns the messages an engine answered with into the folder's
// uids: the engine knows none, the per-user GUID store does (#1711, #1986).
func (h *userHandle) resolveHits(res *fts.Result, mbox fts.MailboxRef) error {
	if len(res.DefiniteGUIDs) == 0 && len(res.MaybeGUIDs) == 0 {
		return nil
	}
	resolver, ok := h.idx.(mailbox.GUIDResolver)
	if !ok {
		return fmt.Errorf("ftsservice: this index resolves no GUID, so a hit names no message")
	}
	uids, err := resolveToUIDs(resolver, res.DefiniteGUIDs, mbox.GUID)
	if err != nil {
		return err
	}
	res.Definite = append(res.Definite, uids...)
	uids, err = resolveToUIDs(resolver, res.MaybeGUIDs, mbox.GUID)
	if err != nil {
		return err
	}
	res.Maybe = append(res.Maybe, uids...)
	res.DefiniteGUIDs, res.MaybeGUIDs = nil, nil
	return nil
}

// resolveToUIDs asks the store once for every hit, not once per hit.
func resolveToUIDs(res mailbox.GUIDResolver, guids [][16]byte, folder string) ([]uint32, error) {
	if len(guids) == 0 {
		return nil, nil
	}
	copies, err := res.GUIDCopies(guids)
	if err != nil {
		return nil, err
	}
	out := make([]uint32, 0, len(guids))
	for _, c := range copies {
		if hex.EncodeToString(c.FolderGUID[:]) == folder {
			out = append(out, c.UID)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// lockIndex takes the user's index for one batch and waits out a lock the
// database itself refuses: two passes meeting is a wait, not an error (#1986).
func (o *Options) lockIndex(user string, fn func() error) error {
	var err error
	for attempt := 0; attempt < o.DBLockAttempts; attempt++ {
		err = o.LockMailbox(user, "", fn)
		if err == nil || !isDatabaseLocked(err) || attempt+1 == o.DBLockAttempts {
			return err
		}
		metricIndexLockRetry.Inc()
		time.Sleep(o.DBLockRetryDelay)
	}
	return err
}

// tryLockIndex runs fn under the user's index lock if it is free now, once:
// a held lock or a locked database comes back to the caller at once.
func (o *Options) tryLockIndex(user string, fn func() error) error {
	if o.TryLockMailbox == nil {
		return o.LockMailbox(user, "", fn)
	}
	return o.TryLockMailbox(user, "", fn)
}

func isWriteError(err error) bool {
	var w *fts.WriteError
	return errors.As(err, &w)
}

// isDatabaseLocked says the write was refused by the search database's own
// lock rather than by anything this service decided.
func isDatabaseLocked(err error) bool {
	return err != nil && strings.Contains(err.Error(), "DatabaseLockError")
}

// optimize compacts the user's index, holding the lock only for the switch
// when the engine can separate it from the merge (#1986).
func (s *Service) optimize(h *userHandle, user string, mbox fts.MailboxRef) error {
	if split, ok := h.ui.(fts.SplitOptimizer); ok {
		return split.OptimizeUnderLock(mbox, func(fn func() error) error {
			return s.opts.lockIndex(user, fn)
		})
	}
	return s.opts.lockIndex(user, func() error { return h.ui.OptimizeMailbox(mbox) })
}

// sweep runs once per compaction, not once per folder: the index is the
// user's, and so is what the sweep drops (#2026).
func (s *Service) sweep(h *userHandle, user string) error {
	return s.opts.lockIndex(user, func() error { return s.sweepLocked(h, user) })
}

// sweepLocked drops folder terms naming a mailbox that is gone, and documents
// whose message the GUID store no longer has.
func (s *Service) sweepLocked(h *userHandle, user string) error {
	folders, err := h.box.ListFolders()
	if err != nil {
		// No folder list, no sweep: it decides what is orphaned, and a
		// compaction that did its own work is not failed for this.
		slog.Debug("fts: compaction swept nothing, the folders could not be listed", "user", user, "err", err)
		return nil
	}
	live := make([]string, 0, len(folders))
	recorded := make(map[[16]byte]struct{})
	for _, name := range mailbox.SelectableNames(folders) {
		ref, rerr := h.mailboxRef(name)
		if rerr != nil {
			return rerr
		}
		live = append(live, ref.GUID)
		copies, _, _, cerr := s.presentCopies(h, ref)
		if cerr != nil {
			return cerr
		}
		for _, c := range copies {
			recorded[c.GUID] = struct{}{}
		}
	}
	orphans, err := h.ui.DropOrphanFolders(live)
	if err != nil {
		return err
	}
	dead, err := s.deadDocuments(h, recorded)
	if err != nil {
		return err
	}
	dropped, err := h.ui.DropDocuments(dead)
	if err != nil {
		return err
	}
	if orphans > 0 || dropped > 0 {
		slog.Info("fts: compaction swept the index",
			"user", user, "orphan_folders", orphans, "dead_documents", dropped)
	}
	return nil
}

// deadDocuments: indexed messages neither the records nor the store knows. The
// store cannot decide alone, being derived and rebuildable (#2030).
func (s *Service) deadDocuments(h *userHandle, recorded map[[16]byte]struct{}) ([][16]byte, error) {
	indexed, err := h.ui.DocGUIDs()
	if err != nil || len(indexed) == 0 {
		return nil, err
	}
	alive := make(map[[16]byte]struct{}, len(recorded))
	for g := range recorded {
		alive[g] = struct{}{}
	}
	if resolver, ok := h.idx.(mailbox.GUIDResolver); ok {
		recs, rerr := resolver.GUIDCopies(indexed)
		if rerr != nil {
			return nil, fmt.Errorf("ftsservice: guid copies: %w", rerr)
		}
		for _, r := range recs {
			alive[r.GUID] = struct{}{}
		}
	}
	var dead [][16]byte
	for _, g := range indexed {
		if _, ok := alive[g]; !ok {
			dead = append(dead, g)
		}
	}
	return dead, nil
}

// lookupThrough scopes the search to the folder and resolves what it answers.
func (s *Service) lookupThrough(h *userHandle, mbox fts.MailboxRef, q fts.Query) (fts.Result, error) {
	res, err := h.ui.Lookup([]string{mbox.GUID}, q)
	if err != nil {
		return res, err
	}
	return res, h.resolveHits(&res, mbox)
}

// folderKeyLocked reports whether no key of folder opens on h's store
// without a session (mailcrypt.Layer.KeyLocked); a driver that seals nothing
// answers false.
func folderKeyLocked(h *userHandle, folder string) (bool, error) {
	d, ok := mailbox.Driver(h.box).(interface {
		CryptKeyLocked(string) (bool, error)
	})
	if !ok {
		return false, nil
	}
	return d.CryptKeyLocked(folder)
}

// countLockedOnce counts the messages above the checkpoint up to maxUID that
// wait for a locked key, each once in this process however many passes find
// it waiting; it answers how many it counted now.
func (s *Service) countLockedOnce(user, folder string, msgs []*mailbox.MessageMeta, last, maxUID uint32) int {
	key := user + "\x00" + folder
	s.lockedMu.Lock()
	defer s.lockedMu.Unlock()
	if s.lockedSeen == nil {
		s.lockedSeen = map[string]uint32{}
	}
	seen := s.lockedSeen[key]
	n := 0
	for _, m := range msgs {
		if m.UID <= last || m.UID > maxUID || m.UID <= seen {
			continue
		}
		metricIndexSkipped.WithLabelValues("locked").Inc()
		n++
		if m.UID > s.lockedSeen[key] {
			s.lockedSeen[key] = m.UID
		}
	}
	return n
}
