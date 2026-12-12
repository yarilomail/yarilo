package acl

import (
	"log/slog"
	"slices"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// KeyShares keeps a folder's copies of its mail keys in step with its ACL
// under user_key: password (MAILCRYPT §14.7): whoever holds the read right by
// the ACL that decides it has a copy, nobody else.
type KeyShares interface {
	// Hold runs fn under the folder owner's thread lock.
	Hold(folder string, fn func() error) error
	// Sync makes folder's copies match readers; a reader in require whose
	// copy cannot be made refuses the call before anything is written, key
	// or no key. A reader in renew gets its copies made afresh.
	Sync(folder string, readers, require, renew []string) error
	// Folders are the store's folders, for those inheriting an ACL.
	Folders() ([]string, error)
}

// SetKeyShares attaches the folder-key copies to every ACL write of this
// store. Call before the first write; nil detaches.
func (s *Store) SetKeyShares(k KeyShares) *Store {
	s.keyShares = k
	return s
}

// Readers are the identifiers an ACL gives the read right to: a user's name,
// "anyone", "authenticated", or "$group". The owner needs no copy.
func Readers(a mailbox.ACL) []string { return ReadersWithGlobal(a, nil) }

// ReadersWithGlobal are the identifiers holding the read right once the
// global ACL is merged, as EffectiveFor decides it.
func ReadersWithGlobal(local, global mailbox.ACL) []string {
	var out []string
	add := func(id string, r mailbox.Rights) {
		if id != "" && strings.ContainsRune(string(r), 'r') && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	// nobody matches no user entry and no group: what anyone holds.
	const nobody = "\x00"
	for _, a := range []mailbox.ACL{local, global} {
		for _, e := range a {
			if e.Negative {
				continue
			}
			switch e.Identifier.Type {
			case mailbox.IDUser:
				add(e.Identifier.Name, mailbox.EffectiveWithGlobal(local, global, e.Identifier.Name, nil, false))
			case mailbox.IDGroup, mailbox.IDGroupOverride:
				add("$"+e.Identifier.Name, mailbox.EffectiveWithGlobal(local, global, nobody, []string{e.Identifier.Name}, false))
			case mailbox.IDAnyone:
				add("anyone", mailbox.EffectiveWithGlobal(local, global, nobody, nil, false))
			case mailbox.IDAuthenticated:
				add("authenticated", mailbox.EffectiveWithGlobal(local, global, nobody, nil, false))
			}
		}
	}
	slices.Sort(out)
	return out
}

// ReadersOf are the readers of folder by the ACL that decides its rights:
// its own file, else the nearest ancestor's, else the root default, with the
// global ACL merged. It reads the files, never the cache: a grant made by
// another process a moment ago counts.
func (s *Store) ReadersOf(folder string, sep byte) ([]string, error) {
	var local mailbox.ACL
	if !s.globalsOnly {
		a, err := s.localUncached(folder, sep)
		if err != nil {
			return nil, err
		}
		local = a
	}
	return ReadersWithGlobal(local, s.global.For(folder)), nil
}

// localUncached is localACLFor reading the files, past the cache and without
// the ACL lock: the caller holds the owner's thread lock, and an ACL lock taken
// under it would invert the order of a write that holds an ACL lock and waits
// for the thread lock. A file is replaced by a rename, so a read without the
// lock sees the old one or the new one, never a torn one.
func (s *Store) localUncached(folder string, sep byte) (mailbox.ACL, error) {
	for cur := folder; cur != ""; {
		a, err := s.loadLocked(cur)
		if err != nil || a != nil {
			return a, err
		}
		if sep == 0 {
			return nil, nil
		}
		i := lastSepIndex(cur, sep)
		if i < 0 {
			break
		}
		cur = cur[:i]
	}
	def := ""
	if s.defaultsFromInbox {
		def = "INBOX"
	}
	return s.loadLocked(def)
}

// sepByte is the store's hierarchy separator.
func (s *Store) sepByte() byte {
	if s.separator == "" {
		return '/'
	}
	return s.separator[0]
}

func minus(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, x := range b {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	slices.Sort(out)
	return out
}

// writeWithKeys runs write between the copies' two steps, under the owner's
// thread lock. Before the write, a new reader's copy, so a copy that cannot be
// made leaves the ACL as it was. After it, the folder's own copies follow the
// readers as they now are, still under the same hold. It returns what remains:
// the other folders whose rights this ACL decided before the write or decides
// after it, to be synced once the ACL lock is released, each under its own
// short hold, which reads its readers afresh. A failure there is healed by
// the next write.
func (s *Store) writeWithKeys(folder string, next mailbox.ACL, write func() error) (func(), error) {
	if s.keyShares == nil {
		return nil, write()
	}
	sep := s.sepByte()
	var others []string
	err := s.keyShares.Hold(folder, func() error {
		before, err := s.ReadersOf(folder, sep)
		if err != nil {
			return err
		}
		if next != nil {
			named := ReadersWithGlobal(next, s.global.For(folder))
			if added := minus(named, before); len(added) > 0 {
				if err := s.keyShares.Sync(folder, union(before, named), added, nil); err != nil {
					return err
				}
			}
		}
		all, lerr := s.keyShares.Folders()
		if lerr != nil {
			all = nil
		}
		decided := s.decidedBy(folder, all, sep)
		if err := write(); err != nil {
			return err
		}
		others = minus(union(decided, s.decidedBy(folder, all, sep)), []string{folder})
		// The readers this write names get their copies made afresh: the
		// owner's write repairs a copy its reader cannot open (MAILCRYPT §14.4).
		var named []string
		if next != nil {
			named = ReadersWithGlobal(next, s.global.For(folder))
		}
		s.syncOne(folder, sep, named)
		return nil
	})
	if err != nil || len(others) == 0 {
		return nil, err
	}
	return func() {
		for _, f := range others {
			if herr := s.keyShares.Hold(f, func() error { s.syncOne(f, sep, nil); return nil }); herr != nil {
				mailcrypt.CountShareSyncFailed()
				slog.Debug("userstate/acl: key copies stay as they were until the next key-file write",
					"user", s.username, "folder", f, "err", herr)
			}
		}
	}, nil
}

// syncOne makes f's copies follow its readers, those in renew made afresh;
// the caller holds the owner's thread lock. A failure leaves them to the next
// key-file write.
func (s *Store) syncOne(f string, sep byte, renew []string) {
	readers, err := s.ReadersOf(f, sep)
	if err == nil {
		err = s.keyShares.Sync(f, readers, nil, renew)
	}
	if err != nil {
		mailcrypt.CountShareSyncFailed()
		slog.Debug("userstate/acl: key copies stay as they were until the next key-file write",
			"user", s.username, "folder", f, "err", err)
	}
}

// decidedBy is folder and every folder of all whose rights folder's ACL
// decides: no ACL of their own on the way up to it, or, when folder is where
// the default rights come from (INBOX under defaults_from_inbox, else the
// root), no ACL anywhere on their path.
func (s *Store) decidedBy(folder string, all []string, sep byte) []string {
	out := []string{folder}
	for _, f := range all {
		if f != folder && s.source(f, sep) == folder {
			out = append(out, f)
		}
	}
	return out
}

// source is the folder whose ACL decides f's rights, as localACLFor finds it,
// read from the files.
func (s *Store) source(f string, sep byte) string {
	for cur := f; cur != ""; {
		if a, _ := s.loadLocked(cur); a != nil {
			return cur
		}
		if sep == 0 {
			break
		}
		i := lastSepIndex(cur, sep)
		if i < 0 {
			break
		}
		cur = cur[:i]
	}
	if s.defaultsFromInbox {
		return "INBOX"
	}
	return ""
}
