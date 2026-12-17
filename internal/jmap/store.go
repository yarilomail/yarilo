package jmap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/welcome"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/storage/nsopen"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/internal/userstate/specialuse"
	"github.com/yarilomail/yarilo/v2/internal/userstate/subs"
	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// Storage wires everything a request needs to reach one user's mail. It mirrors
// the session protocols: userdb resolves the storage identity, then the backends
// hand out per-user handles.
type Storage struct {
	// folderIDs maps a folder's GUID to its name, per user: a handle lives for
	// one request, and the id lookup needs the identity across them (#1711).
	folderIDsMu sync.Mutex
	folderIDs   map[string]*folderIdentities

	Mailbox mailbox.MailboxBackend
	Index   mailbox.IndexBackend
	// ResolveUser maps a username to its storage identity (userdb).
	ResolveUser func(username string) (*mailbox.UserInfo, error)
	// MailboxByDriver returns the backend for a per-user storage driver when it
	// differs from the global one, as the other services do.
	MailboxByDriver func(driver string) mailbox.MailboxBackend
	Locker          locks.Locker
	// Welcome puts the welcome message into a new mailbox; nil is off.
	Welcome *welcome.Welcome
	// Threads is the shared fold cache for the account threading sidecars.
	// Nil disables threading, and the account reads as it did before the
	// feature: every message its own conversation (#1425).
	Threads *threads.Cache
	// SpecialUseDefaults maps folder name to its attribute, from
	// protocol.imap.imap_special_use_defaults. Per-user overrides win.
	SpecialUseDefaults map[string]string
	// Mailboxes are the personal namespace's configured ones; the Box makes
	// them on any open, as for every other server (#2005).
	Mailboxes map[string]mailbox.AutoMailbox
	// MailboxLimit is quota_mailbox_count, zero for none.
	MailboxLimit int64
	// Ops is the mutation layer's wiring: FTS and the quota services. Its
	// Locker and Protocol are this Storage's.
	Ops mailops.Config
	// Crypt seals uploaded blobs at rest as message bodies are (MAILCRYPT).
	Crypt *mailcrypt.Layer
}

// userHandle is one request's view of a user's mail. JMAP has no session, so a
// handle lives for one request and is closed with it: a cache would need an
// invalidation story that nothing here can supply.
type userHandle struct {
	// user is the login the request carries; the account id only encodes it.
	user       string
	info       *mailbox.UserInfo
	threads    *threads.Cache
	box        mailbox.UserMailbox
	mbox       mailbox.Box
	subs       *subs.Store
	specialUse *specialuse.Store

	// ops runs this request's mutations and what follows them (#2207).
	ops *mailops.Ops
	// acl is the personal namespace's ACL store, the one IMAP writes.
	acl *acl.Store
	// quotaUsage is the last count and when it was taken: four methods answer
	// from one count, and a request asking several of them counted the whole
	// account once per method (#1875).
	quotaUsage quota.Usage
	quotaAt    time.Time

	// folders is the process-wide map of folder identities: a handle lives for
	// one request, and the folder list carries no GUIDs (#1711).
	folders *folderIdentities

	// keyRelease lets go of the user key this request holds under user_key:
	// password; nil otherwise.
	keyRelease func()
}

func (h *userHandle) close() {
	if h.keyRelease != nil {
		h.keyRelease()
	}
	if h.mbox != nil {
		h.mbox.Close()
	}
}

// open resolves the user and opens their handles.
func (s *Storage) open(username, sessionID string, password []byte) (*userHandle, error) {
	if s == nil || s.ResolveUser == nil || s.Mailbox == nil || s.Index == nil {
		return nil, fmt.Errorf("jmap: storage is not wired")
	}
	// A nil locker degrades the control-file reads to unlocked ones rather than
	// failing, so a torn read against a concurrent IMAP SUBSCRIBE or
	// CREATE (USE ...) would look like a correct answer. Refuse instead.
	if s.Locker == nil {
		return nil, fmt.Errorf("jmap: no locks client - subscription and special-use reads would not be consistent against a live IMAP session")
	}
	info, err := s.ResolveUser(username)
	if err != nil {
		return nil, fmt.Errorf("jmap: userdb %s: %w", username, err)
	}
	if sessionID != "" {
		info.SessionID = sessionID
	}
	// The session's own name on every lock this request takes. It used to pass
	// the bare username as the owner: one segment, no process, no request
	// (#1670).
	owner := locks.Owner(username, info.LockID())
	h := &userHandle{
		user: username,
		info: info,
		box:  s.mailboxFor(info).OpenUser(info),
	}
	// The user's INBOX is made on any open, as IMAP's login makes it: a fresh
	// account's first Mailbox/get otherwise found no store at all.
	if err := h.box.Init(); err != nil {
		h.box.Close() //nolint:errcheck
		return nil, fmt.Errorf("jmap: init %s: %w", username, err)
	}
	h.folders = s.folderIdentitiesFor(username)
	h.threads = s.Threads
	h.subs = subs.New(controlRoot(info), subsFile, username, owner, s.Locker)
	h.mbox = mailboxbase.Open(h.box, s.Index.OpenUser(info), mailboxbase.WithAuto(s.boxAuto(h)))
	h.ops = mailops.New(s.mailopsConfig(), h.mbox, info)
	h.unlockUserKey(password)
	s.Welcome.Ensure(context.Background(), s.mailopsConfig(), h.mbox, info)
	h.specialUse = specialuse.New(info.Home, username, owner, s.Locker, s.SpecialUseDefaults)
	h.acl = acl.New(info.Home, info.MailPath, info.Driver, info.Separator, info.StorageEscapeChar, username, owner, acl.Policy{}, s.Locker)
	s.wireKeyShares(h)
	return h, nil
}

// wireKeyShares ties the account's folders' key copies to its ACL writes
// under user_key: password (MAILCRYPT §14.7).
func (s *Storage) wireKeyShares(h *userHandle) {
	if ks := h.ops.KeyShares(h.mbox, s.CryptRoot); ks != nil {
		h.acl.SetKeyShares(ks)
	}
}

// CryptRoot is user's own store root, where their user key lives.
func (s *Storage) CryptRoot(user string) string {
	info, err := s.ResolveUser(user)
	if err != nil || info == nil {
		return ""
	}
	return nsopen.StoreRoot(s.mailboxFor(info), info)
}

// subsFile is the personal namespace's subscription list. JMAP exposes the
// personal namespace only until the namespace phase, and this is the same file
// IMAP reads, so a folder subscribed over one protocol is subscribed over both.
const subsFile = "subscriptions"

// controlRoot is where per-user control files live: ControlDir when set, else
// MailPath, falling back to Home. IMAP resolves it the same way, and reading a
// different root would show a user a different subscription list per protocol.
func controlRoot(info *mailbox.UserInfo) string {
	return mailbox.ControlRoot(info)
}

// mailboxFor selects the backend matching the user's storage driver, falling
// back to the global one - the same resolution the other services use.
func (s *Storage) mailboxFor(info *mailbox.UserInfo) mailbox.MailboxBackend {
	if info.Driver != "" && s.MailboxByDriver != nil {
		if mb := s.MailboxByDriver(info.Driver); mb != nil {
			return mb
		}
	}
	return s.Mailbox
}

// lazyStore defers opening the user's mail until a method asks for it. A batch
// of methods that never touch storage must not fail because storage is down,
// and Core/echo - whose whole purpose is to answer when other things do not -
// must never be the first thing a broken dependency takes out.
type lazyStore struct {
	// password opens the user key under user_key: password; see identity.
	password []byte
	// sessionID is the login hop's id for this request, and what its locks
	// announce (#1670).
	sessionID string
	// clientIP is the client's address as the login hop saw it.
	clientIP string

	storage *Storage
	user    string
	handle  *userHandle
	err     error
	done    bool
}

// get opens the handle once per request. A failure is remembered, so a batch of
// several storage-backed calls reports it once per call without retrying a
// dependency that is already known to be down.
func (l *lazyStore) get() (*userHandle, error) {
	if l.done {
		return l.handle, l.err
	}
	l.done = true
	if l.storage == nil {
		l.err = fmt.Errorf("jmap: no mail store configured")
		return nil, l.err
	}
	l.handle, l.err = l.storage.open(l.user, l.sessionID, l.password)
	return l.handle, l.err
}

func (l *lazyStore) close() {
	if l.handle != nil {
		// The count summary rows the request's writes marked, once (#2812).
		if l.handle.ops != nil {
			l.handle.ops.FlushCounts()
		}
		l.handle.close()
	}
}

// boxAuto is the personal namespace's configured mailboxes with the list event
// and the subscription file a made one gets, as IMAP gives them.
func (s *Storage) boxAuto(h *userHandle) mailboxbase.Auto {
	return mailboxbase.Auto{
		Mailboxes: s.Mailboxes,
		Limit:     s.MailboxLimit,
		Created: func(rel string) {
			mailops.New(s.mailopsConfig(), nil, h.info).EmitList(locks.EventMailboxCreate, rel)
		},
		Subscribe: func(rel string) error {
			_, err := h.subs.AddOwn(rel)
			return err
		},
	}
}

// mailopsConfig is the layer's wiring for this backend.
func (s *Storage) mailopsConfig() mailops.Config {
	cfg := s.Ops
	cfg.Protocol, cfg.Locker = "jmap", s.Locker
	if s.Threads != nil {
		cfg.Threads = threads.NewRecorder(s.Threads)
	}
	return cfg
}

// unlockUserKey opens the user's key with the request's password under
// user_key: password, for this request (MAILCRYPT §14.4). The 60 s cache
// spares the next request the derivation. A password that does not open the
// key leaves the request going: writes work, reading answers locked.
func (h *userHandle) unlockUserKey(password []byte) {
	if len(password) == 0 || h.ops == nil {
		return
	}
	release, err := h.ops.UnlockUserKey(h.mbox, password)
	h.keyRelease = release
	switch {
	case errors.Is(err, keyfile.ErrWrongPassword):
		slog.Info("jmap: the login password does not open the user's mail key; reading stays locked", "user", h.user)
	case err != nil:
		slog.Warn("jmap: the user's mail key was not opened", "user", h.user, "err", err)
	}
}
