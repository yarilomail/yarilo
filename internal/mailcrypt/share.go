package mailcrypt

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
)

// Copies of folder keys decide who reads another user's folder only under
// user_key: password (owner, 2026-12-06). Under server and none the server
// opens any user key, so a copy would protect nothing: the owner's key opens
// the folder and the ACL alone decides.

// Accessor is who opens a folder of another user's (§14.7). Under password
// the folder's keys open for them only through their own copy.
type Accessor struct {
	User string
	// Root is the accessor's own store root, where their user key lives.
	Root string
	// Key is the accessor's user key the session holds; asked at each use,
	// the session opening it after its stores.
	Key func() age.Identity
}

// Grantee is an ACL identifier that holds the read right, with the store
// root of a user (where their key lives); "" for anyone, authenticated and
// groups.
type Grantee struct {
	ID   string
	Root string
	// Renew makes the grantee's copies afresh, those already there too.
	Renew bool
}

// Grantee kinds, the closed set of the share metric's kind label.
const (
	KindUser    = "user"
	KindKeyless = "keyless"
	KindAnyone  = "anyone"
	KindGroup   = "group"
)

// GranteeKind classifies an ACL identifier; a user's kind is KindUser until
// their key is looked up.
func GranteeKind(id string) string {
	switch {
	case id == "anyone" || id == "authenticated":
		return KindAnyone
	case strings.HasPrefix(id, "$"):
		return KindGroup
	}
	return KindUser
}

// ShareRefusedError is a grant under user_key: password whose copy cannot be
// made: anyone, authenticated, a group, a user without a mail key. The ACL is
// left as it was, whether or not the folder has a key yet.
type ShareRefusedError struct {
	Grantee string
	Kind    string
}

func (e *ShareRefusedError) Error() string {
	return fmt.Sprintf("mailcrypt: %s cannot be given the folder's key: under user_key: password only a named user with a mail key can read another user's folder", e.Grantee)
}

// ErrNoShareCopy is a folder of another user's that the reader has the right
// to but no copy of the key for, under user_key: password.
var ErrNoShareCopy = errors.New("mailcrypt: no copy of this folder's key for you: ask the owner to share the folder again")

// ReadersFunc lists who holds the read right on ref's folder, by the ACL that
// decides it (the folder's, inherited, the root default, the global one), read
// past any cache and without the ACL lock. A process that opens mail sets it
// once (RingOptions.Readers), so every writer that makes a folder's first
// key, a delivery included, makes the copies.
type ReadersFunc func(ref FolderRef) ([]Grantee, error)

// Sharing reports whether copies decide access: user_key: password.
func (r *Ring) Sharing() bool { return r.o.UserKey == "password" }

// refusal is why g cannot get a copy, nil when it can; rcpt is their key.
func (r *Ring) refusal(g Grantee) (age.Recipient, error) {
	kind := GranteeKind(g.ID)
	if kind == KindUser {
		rcpt, err := r.userRecipient(g)
		if err != nil {
			return nil, err
		}
		if rcpt != nil {
			return rcpt, nil
		}
		kind = KindKeyless
	}
	return nil, &ShareRefusedError{Grantee: g.ID, Kind: kind}
}

// userRecipient is a user's key's public half, nil when they have none.
func (r *Ring) userRecipient(g Grantee) (age.Recipient, error) {
	if g.Root == "" {
		return nil, nil
	}
	u, err := r.readUsers(FolderRef{User: g.ID, Root: g.Root})
	if err != nil || u.ActiveKey() == nil {
		return nil, err
	}
	return u.ActiveKey().Recipient()
}

// ShareLoss is a reader of a folder who will lose it at the move to
// user_key: password: anyone, a group, or a user without a mail key, none of
// whom can hold a copy (§14.7).
type ShareLoss struct {
	Grantee string `json:"grantee"`
	Kind    string `json:"kind"`
}

// errNoReaderList is a sync in a process that lists no folder readers.
var errNoReaderList = errors.New("mailcrypt: this process lists no folder readers")

// SyncSharesForMove gives every named reader of ref's folder with a mail key
// a copy of each of its keys, under the old mode, before a move to
// user_key: password (crypt shares sync, §14.7, §14.8): after the move only
// the owner's password could wrap one. The readers it cannot give one are
// returned. The caller holds the owner's thread lock; the owner's key opens
// as its protection says, which under server needs the server key.
func (r *Ring) SyncSharesForMove(ref FolderRef) ([]ShareLoss, error) {
	if r.o.Readers == nil {
		return nil, errNoReaderList
	}
	grantees, err := r.o.Readers(ref)
	if err != nil {
		return nil, err
	}
	var losses []ShareLoss
	for _, g := range grantees {
		_, err := r.refusal(g)
		var refused *ShareRefusedError
		switch {
		case errors.As(err, &refused):
			losses = append(losses, ShareLoss{Grantee: g.ID, Kind: refused.Kind})
		case err != nil:
			return nil, err
		}
	}
	return losses, r.SyncShares(ref, grantees, nil)
}

// SyncShares makes the folder's copies match grantees, those holding the
// read right, under user_key: password (the caller attaches it only then). A grantee
// in require whose copy cannot be made refuses the call before anything is
// read or written, key or no key; any other such grantee is skipped and
// counted. A grantee marked Renew gets its copies made afresh from the
// folder keys, so an ACL write by the owner repairs a copy its reader cannot
// open (§14.4). The caller holds the owner's thread lock; the keys are unwrapped
// through ref (the owner's key, or the accessor's copy when one grants on a
// folder shared with them).
func (r *Ring) SyncShares(ref FolderRef, grantees []Grantee, require map[string]bool) error {
	if ref.Public {
		return nil
	}
	for _, g := range grantees {
		if !require[g.ID] {
			continue
		}
		if _, err := r.refusal(g); err != nil {
			var refused *ShareRefusedError
			if errors.As(err, &refused) {
				metricShares.WithLabelValues("refused", refused.Kind).Inc()
			}
			return err
		}
	}
	f, err := keyfile.ReadFolder(ref.Dir)
	if err != nil || f == nil || len(f.Keys) == 0 {
		return err
	}
	if p := syncPause.Load(); p != nil {
		(*p)(ref.Folder)
	}
	if !renews(grantees) && r.inStep(f, grantees) {
		// The copies already match: nothing to unwrap or write, which is the
		// usual case for the folders an ACL write reaches.
		return nil
	}
	ids, err := r.keyIdentities(ref, f)
	if err != nil {
		return err
	}
	_, err = r.syncShares(ref, f, ids, grantees)
	return err
}

// renews reports whether a grantee's copies are to be made afresh.
func renews(grantees []Grantee) bool {
	for _, g := range grantees {
		if g.Renew {
			return true
		}
	}
	return false
}

// syncPause runs between a sync's read of the key file and its write, for a
// test that holds a sync in that window.
var syncPause atomic.Pointer[func(folder string)]

// PauseSyncsForTest makes every sync of the key copies call f between its
// read of the key file and its write; nil stops it. Tests only.
func PauseSyncsForTest(f func(folder string)) {
	if f == nil {
		syncPause.Store(nil)
		return
	}
	syncPause.Store(&f)
}

// inStep reports whether f's copies are exactly one per key for each grantee
// that can have one, and none for anyone else.
func (r *Ring) inStep(f *keyfile.Folder, grantees []Grantee) bool {
	want := map[string]bool{}
	for _, g := range grantees {
		if rcpt, err := r.refusal(g); err == nil && rcpt != nil {
			want[g.ID] = true
		}
	}
	have := map[[2]string]bool{}
	refShares := 0
	for _, sh := range f.Shares {
		if sh.Format == keyfile.FormatReference {
			// The reference's copies are kept as imported (§14.2).
			refShares++
			continue
		}
		if !want[sh.Grantee] || sh.Wrap != keyfile.WrapUser {
			return false
		}
		have[[2]string{sh.Grantee, sh.Key}] = true
	}
	for g := range want {
		for _, k := range f.Keys {
			if !k.IsReference() && !have[[2]string{g, k.ID}] {
				return false
			}
		}
	}
	return len(have)+refShares == len(f.Shares)
}

// syncShares is SyncShares on f as read, with its keys unwrapped; it reports
// whether it wrote the file.
func (r *Ring) syncShares(ref FolderRef, f *keyfile.Folder, ids map[string]age.Identity, grantees []Grantee) (bool, error) {
	renew := map[string]bool{}
	for _, g := range grantees {
		if g.Renew {
			renew[g.ID] = true
		}
	}
	targets := make(map[string]age.Recipient, len(grantees))
	for _, g := range grantees {
		rcpt, err := r.refusal(g)
		var refused *ShareRefusedError
		if errors.As(err, &refused) {
			metricShares.WithLabelValues("missing", refused.Kind).Inc()
			continue
		}
		if err != nil {
			return false, err
		}
		targets[g.ID] = rcpt
	}
	var keep, drop []keyfile.Share
	have := map[[2]string]bool{}
	renewed := false
	for _, sh := range f.Shares {
		if sh.Format == keyfile.FormatReference {
			keep = append(keep, sh)
			continue
		}
		if _, ok := targets[sh.Grantee]; ok && renew[sh.Grantee] {
			// Made again from the folder key below: an ACL write by the
			// owner repairs a copy the reader cannot open (§14.4).
			renewed = true
			continue
		}
		if _, ok := targets[sh.Grantee]; ok && sh.Wrap == keyfile.WrapUser && ids[sh.Key] != nil {
			keep = append(keep, sh)
			have[[2]string{sh.Grantee, sh.Key}] = true
			continue
		}
		drop = append(drop, sh)
	}
	changed := len(drop) > 0 || renewed
	for _, g := range grantees {
		to, ok := targets[g.ID]
		if !ok {
			continue
		}
		added := false
		for _, k := range f.Keys {
			if k.IsReference() || have[[2]string{g.ID, k.ID}] {
				// No copy of ours is made of a reference key.
				continue
			}
			w, err := keyfile.WrapIdentity(ids[k.ID], to)
			if err != nil {
				return false, err
			}
			keep = append(keep, keyfile.Share{Grantee: g.ID, Key: k.ID, Wrap: keyfile.WrapUser, Private: w, User: keyfile.RecipientString(to)})
			added = true
		}
		if added {
			changed = true
			metricShares.WithLabelValues("grant", KindUser).Inc()
		}
	}
	if !changed {
		return false, nil
	}
	f.Shares = keep
	if err := keyfile.WriteFolder(ref.Dir, f); err != nil {
		return false, err
	}
	revoked := map[string]bool{}
	for _, sh := range drop {
		if !revoked[sh.Grantee] {
			revoked[sh.Grantee] = true
			metricShares.WithLabelValues("revoke", KindUser).Inc()
		}
	}
	return true, nil
}

// readsThroughCopy reports whether ref's keys open only through the
// accessor's copy: another user's personal folder under password.
func (r *Ring) readsThroughCopy(ref FolderRef) bool {
	return ref.Accessor != nil && !ref.Public && r.Sharing()
}

// keyIdentities are the folder's keys, unwrapped, by key id: each with the
// user key it names, or through the accessor's copy.
func (r *Ring) keyIdentities(ref FolderRef, f *keyfile.Folder) (map[string]age.Identity, error) {
	out := make(map[string]age.Identity, len(f.Keys))
	for i := range f.Keys {
		if f.Keys[i].IsReference() {
			continue
		}
		var id age.Identity
		var err error
		if r.readsThroughCopy(ref) {
			id, err = r.accessorKey(ref, f, f.Keys[i].ID)
		} else {
			var user age.Identity
			if user, err = r.userIdentityFor(ref, f.Keys[i].User); err == nil {
				id, err = f.Keys[i].Identity(user)
			}
		}
		if err != nil {
			return nil, err
		}
		out[f.Keys[i].ID] = id
	}
	return out, nil
}

// accessorKey opens one folder key through the accessor's own copy.
func (r *Ring) accessorKey(ref FolderRef, f *keyfile.Folder, keyID string) (age.Identity, error) {
	a := ref.Accessor
	if id, ok, err := r.referenceCopy(f, a, keyID); ok || err != nil {
		return id, err
	}
	for _, sh := range f.SharesOf(a.User) {
		if sh.Key != keyID || sh.Wrap != keyfile.WrapUser || sh.Format == keyfile.FormatReference {
			continue
		}
		var key age.Identity
		if a.Key != nil {
			key = a.Key()
		}
		with, err := r.userIdentityFor(FolderRef{User: a.User, Root: a.Root, Key: key}, sh.User)
		if err != nil {
			return nil, err
		}
		id, err := f.UnwrapShare(sh, with)
		if mismatched(id, err) == nil {
			return id, err
		}
		// The copy is not of the folder key: made again from the key itself.
		metricKeyUnwrap.WithLabelValues("copy", "public_mismatch").Inc()
		rcpt := recipientOf(with)
		if sh.User != "" {
			if r2, perr := keyfile.ParseRecipient(sh.User); perr == nil {
				rcpt = r2
			}
		}
		fid, rerr := r.recreateCopy(ref, a.User, keyID, rcpt)
		if rerr != nil {
			return nil, errors.Join(keyfile.ErrPublicMismatch, rerr)
		}
		return fid, nil
	}
	return nil, ErrNoShareCopy
}

// SessionShares is what one session's or request's store handle brings to
// its folder refs: who is reading, when the store is another user's.
type SessionShares struct {
	accessor atomic.Pointer[Accessor]
	ownKey   atomic.Pointer[func() age.Identity]
}

// SetAccessor marks the handle as another user's store opened by a.
func (s *SessionShares) SetAccessor(a *Accessor) { s.accessor.Store(a) }

// SetOwnKey gives a second handle on the session user's own store (another
// namespace over it) the key the session holds, under password.
func (s *SessionShares) SetOwnKey(f func() age.Identity) {
	if f == nil {
		s.ownKey.Store(nil)
		return
	}
	s.ownKey.Store(&f)
}

// Apply fills ref's sharing fields, and its key when the handle holds none.
func (s *SessionShares) Apply(ref *FolderRef) {
	ref.Accessor = s.accessor.Load()
	if f := s.ownKey.Load(); f != nil && ref.Key == nil {
		ref.Key = (*f)()
	}
}

// SyncShares is Ring.SyncShares while a ring reads folder keys, under
// either keys setting (§14.6); nothing otherwise.
func (l *Layer) SyncShares(ref FolderRef, grantees []Grantee, require map[string]bool) error {
	if l.readRing() == nil {
		return nil
	}
	return l.o.Ring.SyncShares(ref, grantees, require)
}

// Sharing reports whether copies decide access to another user's folder:
// folder keys under user_key: password.
func (l *Layer) Sharing() bool {
	return l.readRing() != nil && l.o.Ring.Sharing()
}

// KindFolder is the share metric's kind for a count of folders.
const KindFolder = "folder"

// CountShareSyncFailed counts a folder whose copies could not be synced after
// an ACL write: its readers may lack a copy until the next key-file write.
func CountShareSyncFailed() { metricShares.WithLabelValues("failed", KindFolder).Inc() }

// WrapNone is a reference copy for anyone, which the reference keeps
// unwrapped (§14.2).
const WrapNone = "none"

// referenceCopy opens the reference's copy of keyID for a: the reader's own,
// wrapped to their reference user key, else one for anyone; false when the
// folder has neither.
func (r *Ring) referenceCopy(f *keyfile.Folder, a *Accessor, keyID string) (age.Identity, bool, error) {
	var anyone *keyfile.Share
	for i := range f.Shares {
		sh := &f.Shares[i]
		if sh.Key != keyID || sh.Format != keyfile.FormatReference {
			continue
		}
		switch {
		case sh.Grantee == a.User && sh.Wrap == keyfile.WrapUser:
			user, err := r.refUserKey(FolderRef{User: a.User, Root: a.Root}, sh.User)
			if err != nil {
				return nil, true, err
			}
			attr, err := refstream.ParseKeyAttr(sh.Private)
			if err != nil {
				return nil, true, err
			}
			key, err := attr.Open(nil, user)
			if err != nil {
				return nil, true, err
			}
			return refIdentity{key: key}, true, nil
		case sh.Grantee == "anyone" && sh.Wrap == WrapNone:
			anyone = sh
		}
	}
	if anyone == nil {
		return nil, false, nil
	}
	attr, err := refstream.ParseKeyAttr(anyone.Private)
	if err != nil {
		return nil, true, err
	}
	key, err := attr.Open(nil, nil)
	if err != nil {
		return nil, true, err
	}
	return refIdentity{key: key}, true, nil
}
