// Package subs persists the set of mailbox names a user has SUBSCRIBE'd.
//
// One folder name per line, lexicographically sorted on write so two
// processes writing the same set produce byte-identical files.
//
// Cross-process correctness comes from locks.SubscriptionsKey - every
// read-modify-write goes through the locker. When no Locker is wired
// (dev CLI), the file is still consistent because each write uses
// tmp+rename (atomic at the OS layer).
//
// Shared between the IMAP session path (internal/imap) and the
// backend-plane admin API (internal/backendapi) so on-disk format and
// locking stay identical.
package subs

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// Store is a per-user subscription file. Construct one per (home,
// filename) pair - NS-1b assigns each namespace its own subscription
// file: personal keeps the pre-v1.21 "subscriptions" filename so
// upgrades preserve existing state, shared/public use
// "subscriptions-<ns>" siblings in the same home.
type Store struct {
	path string
	// separator is the hierarchy separator a client sees. Only used to join the
	// levels of another implementation's file, which stores them apart.
	separator string
	username  string
	lockName  string
	owner     string
	locker    locks.Locker
}

// New constructs a Store rooted at home/<filename>.
func New(home, filename, username, owner string, locker locks.Locker) *Store {
	return &Store{
		path:      filepath.Join(home, filename),
		separator: "/",
		username:  username,
		owner:     owner,
		locker:    locker,
	}
}

// moved announces a write once the lock is released.
func (s *Store) moved(err error, wrote bool) error {
	if err != nil || !wrote {
		return err
	}
	locks.EmitBest(s.locker, locks.SubscriptionsKey(s.username), locks.EventSubscriptions, "")
	return nil
}

// Add records folder as subscribed. Idempotent.
func (s *Store) Add(folder string) error {
	wrote := false
	err := s.withLock(func() error {
		subs, err := s.load()
		if err != nil {
			return err
		}
		if _, ok := subs[folder]; ok {
			return nil
		}
		subs[folder] = struct{}{}
		wrote = true
		return s.writeAtomic(subs)
	})
	return s.moved(err, wrote)
}

// AddOwn is Add that leaves another implementation's file as it is, answering
// false: a subscription the server adds on its own must not convert their file.
func (s *Store) AddOwn(folder string) (bool, error) {
	added, wrote := false, false
	err := s.withLock(func() error {
		raw, err := os.ReadFile(s.path)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("userstate/subs: open: %w", err)
		}
		if looksForeign(raw) {
			return nil
		}
		subs, err := s.load()
		if err != nil {
			return err
		}
		added = true
		if _, ok := subs[folder]; ok {
			return nil
		}
		subs[folder] = struct{}{}
		wrote = true
		return s.writeAtomic(subs)
	})
	return added, s.moved(err, wrote)
}

// Remove drops folder from the subscription set. Idempotent.
func (s *Store) Remove(folder string) error {
	wrote := false
	err := s.withLock(func() error {
		subs, err := s.load()
		if err != nil {
			return err
		}
		if _, ok := subs[folder]; !ok {
			return nil
		}
		delete(subs, folder)
		wrote = true
		return s.writeAtomic(subs)
	})
	return s.moved(err, wrote)
}

// Snapshot returns the current set. No distributed lock is acquired:
// writeAtomic uses tmp+rename so any read sees either the complete old
// or the complete new file - never a torn write.
// Callers MUST NOT mutate the returned map.
func (s *Store) Snapshot() (map[string]struct{}, error) {
	return s.load()
}

// load reads the file into a set.
//
// It may find another implementation's file rather than ours: the two share a
// filename, and on any deployment that does not move the control root they
// share a directory as well. Read as ours, theirs answers LIST with its version
// header as a subscribed folder and with tab-joined, modified-UTF-7 names --
// which is what a store nobody has converted yet used to show (#1583). So the
// format is checked, not assumed.
func (s *Store) load() (map[string]struct{}, error) {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]struct{}), nil
		}
		return nil, fmt.Errorf("userstate/subs: open: %w", err)
	}
	if looksForeign(raw) {
		names, ferr := ReadForeign(s.path, s.separator)
		if ferr != nil {
			return nil, ferr
		}
		out := make(map[string]struct{}, len(names))
		for _, n := range names {
			out[n] = struct{}{}
		}
		return out, nil
	}
	subs := make(map[string]struct{})
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		name := strings.TrimSpace(sc.Text())
		if name == "" {
			continue
		}
		subs[name] = struct{}{}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("userstate/subs: scan: %w", err)
	}
	return subs, nil
}

func (s *Store) writeAtomic(subs map[string]struct{}) error {
	names := make([]string, 0, len(subs))
	for name := range subs {
		names = append(names, name)
	}
	sort.Strings(names)
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("userstate/subs: mkdir: %w", err)
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("userstate/subs: create tmp: %w", err)
	}
	bw := bufio.NewWriter(f)
	for _, name := range names {
		if _, err := fmt.Fprintln(bw, name); err != nil {
			f.Close()
			os.Remove(tmp) //nolint:errcheck
			return fmt.Errorf("userstate/subs: write: %w", err)
		}
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("userstate/subs: flush: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("userstate/subs: close: %w", err)
	}
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		os.Remove(tmp) //nolint:errcheck
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("userstate/subs: rename: %w", err)
	}
	return nil
}

func (s *Store) withLock(fn func() error) error {
	if s.locker == nil {
		return fn()
	}
	key := locks.SubscriptionsKey(s.lockUser())
	// Renewed for as long as fn runs (#2835).
	return locks.Hold(locks.WithSite(context.Background(), "subs-write"), s.locker, key, s.owner,
		locktimes.Get().MailTTL, locktimes.Get().MailWait, "userstate/subs: lock", func(context.Context) error { return fn() })
}

// SetLockName keys this store's write locks by name instead of the user: a
// shared store with no owner is one store for every user (#2598). Events
// stay the user's, whose sessions listen for them.
func (s *Store) SetLockName(name string) *Store {
	if name != "" {
		s.lockName = name
	}
	return s
}

func (s *Store) lockUser() string {
	if s.lockName != "" {
		return s.lockName
	}
	return s.username
}
