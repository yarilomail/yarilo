package mailops

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// memKeys is the METADATA dict under user_key: none, for user keys.
type memKeys struct {
	mu sync.Mutex
	m  map[string]string
}

func (k *memKeys) Get(user string) (string, bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.m[user]
	return v, ok, nil
}
func (k *memKeys) Set(user, id string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[user] = id
	return nil
}

func (k *memKeys) Delete(user string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.m, user)
	return nil
}

// shareRig is one driver under one user_key mode: the users' homes, their
// keys under password, and a ring whose first keys learn their readers from
// the ACL files, as every process's does.
type shareRig struct {
	t      *testing.T
	drv    keyedDriver
	mode   string
	server *age.X25519Identity
	layer  *mailcrypt.Layer
	rig    *keyedRig
	homes  map[string]string
	keys   map[string]age.Identity
	// ro builds another process's ring: the same keys, empty caches.
	ro mailcrypt.RingOptions
	// fromInbox is acl.defaults_from_inbox.
	fromInbox bool
}

func newShareRig(t *testing.T, d keyedDriver, mode string) *shareRig {
	t.Helper()
	server, _ := age.GenerateX25519Identity()
	s := &shareRig{t: t, drv: d, mode: mode, server: server,
		homes: map[string]string{}, keys: map[string]age.Identity{}}
	ro := mailcrypt.RingOptions{KeyType: keyfile.X25519, UserKey: mode, PasswordDerivations: 2,
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server},
		Readers: s.readers}
	if mode == "none" {
		ro.Store = &memKeys{m: map[string]string{}}
	}
	s.ro = ro
	s.layer = mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(ro)})
	s.rig = newKeyedRig(t, d)
	s.rig.layer = s.layer
	return s
}

// readers is the process's source of a folder's readers, as mailboxbuild's:
// the ACL files, past any cache.
func (s *shareRig) readers(ref mailcrypt.FolderRef) ([]mailcrypt.Grantee, error) {
	p := ref.ACL
	st := acl.New(p.Home, p.MailPath, p.Driver, p.Separator, p.EscapeChar, ref.User, "", acl.Policy{DefaultsFromInbox: s.fromInbox}, nil)
	rs, err := st.ReadersOf(ref.Folder, '/')
	if err != nil {
		return nil, err
	}
	return Grantees(rs, s.roots), nil
}

func (s *shareRig) info(user string) *mailbox.UserInfo {
	if s.homes[user] == "" {
		s.homes[user] = s.t.TempDir()
	}
	return &mailbox.UserInfo{Username: user, Home: s.homes[user], Driver: s.drv.name, SessionID: "s-" + user,
		Separator: "/", QuotaRules: []string{"*:storage=1G"}}
}

func (s *shareRig) handle(owner string) (mailbox.UserMailbox, mailbox.Box, *mailbox.UserInfo) {
	s.t.Helper()
	info := s.info(owner)
	store := mailbox.Validating(s.drv.make(s.layer), mailbox.NameRules{}).OpenUser(info)
	if err := store.Init(); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = store.Close() })
	return store, mailboxbase.Open(store, file.New().OpenUser(info)), info
}

// open is user's handle on owner's store.
func (s *shareRig) open(owner, user string) (mailbox.Box, *Ops) {
	s.t.Helper()
	store, box, info := s.handle(owner)
	o := New(Config{Protocol: "test", Locker: s.rig.dial()}, box, info)
	if owner == user {
		if s.mode == "password" {
			if _, err := o.UnlockUserKey(box, []byte("pw-"+user)); err != nil {
				s.t.Fatal(err)
			}
		}
		return box, o
	}
	key := s.keys[user]
	a := &mailcrypt.Accessor{User: user, Root: s.roots(user), Key: func() age.Identity { return key }}
	mailbox.Driver(store).(interface{ SetCryptAccessor(*mailcrypt.Accessor) }).SetCryptAccessor(a)
	return box, o
}

// elsewhere is user's handle on owner's store in another process: a ring with
// empty caches, so a read there opens the key files as they are on disk.
// Under password the user logs in there with password (owner's store) or
// brings key (another's store).
func (s *shareRig) elsewhere(owner, user string, password string, key age.Identity) mailbox.Box {
	s.t.Helper()
	cold := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(s.ro)})
	info := s.info(owner)
	store := mailbox.Validating(s.drv.make(cold), mailbox.NameRules{}).OpenUser(info)
	if err := store.Init(); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = store.Close() })
	box := mailboxbase.Open(store, file.New().OpenUser(info))
	if owner == user {
		if s.mode == "password" {
			o := New(Config{Protocol: "test", Locker: s.rig.dial()}, box, info)
			if _, err := o.UnlockUserKey(box, []byte(password)); err != nil {
				s.t.Fatalf("login elsewhere: %v", err)
			}
		}
		return box
	}
	a := &mailcrypt.Accessor{User: user, Root: s.roots(user), Key: func() age.Identity { return key }}
	mailbox.Driver(store).(interface{ SetCryptAccessor(*mailcrypt.Accessor) }).SetCryptAccessor(a)
	return box
}

// coldKey is user's key as a login in another process opens it.
func (s *shareRig) coldKey(user, password string) age.Identity {
	s.t.Helper()
	if s.mode != "password" {
		return nil
	}
	cold := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(s.ro)})
	id, err := cold.UnlockUser(mailcrypt.FolderRef{User: user, Root: s.roots(user)}, []byte(password), false)
	if err != nil {
		s.t.Fatalf("%s logs in elsewhere: %v", user, err)
	}
	return id
}

// delivery is a delivery's handle on owner's store: no session, no
// callback, as LMTP and Sieve fileinto write.
func (s *shareRig) delivery(owner string) (mailbox.Box, *Ops) {
	s.t.Helper()
	_, box, info := s.handle(owner)
	return box, NewDelivery(Config{Protocol: "lmtp", Locker: s.rig.dial()}, box, info)
}

// withKey gives user a mail key, as their first login or save would.
func (s *shareRig) withKey(user string) {
	s.t.Helper()
	box, o := s.open(user, user)
	if s.mode == "password" {
		ref := mailcrypt.FolderRef{User: user, Root: box.(interface{ StoreRoot() string }).StoreRoot()}
		id, err := s.layer.UnlockUser(ref, []byte("pw-"+user), false)
		if err != nil {
			s.t.Fatal(err)
		}
		s.keys[user] = id
		return
	}
	if err := o.EnsureUserKey(box); err != nil {
		s.t.Fatal(err)
	}
}

func (s *shareRig) roots(user string) string {
	if _, ok := s.homes[user]; !ok {
		return ""
	}
	u := s.drv.make(s.layer).OpenUser(s.info(user))
	defer u.Close() //nolint:errcheck
	return mailbox.Driver(u).(interface{ StoreRoot() string }).StoreRoot()
}

func (s *shareRig) acl(box mailbox.Box, o *Ops) *acl.Store { return s.aclAs(box, o, "acl") }

// aclAs is the ACL store of one session, lockID naming it in the locks.
func (s *shareRig) aclAs(box mailbox.Box, o *Ops, lockID string) *acl.Store {
	info := s.info(box.Username())
	st := acl.New(info.Home, "", s.drv.name, "/", "", box.Username(), locks.Owner(box.Username(), lockID), acl.Policy{DefaultsFromInbox: s.fromInbox}, s.rig.dial())
	if k := o.KeyShares(box, s.roots); k != nil {
		st.SetKeyShares(k)
	}
	return st
}

func (s *shareRig) save(box mailbox.Box, o *Ops, folder, body string) *mailbox.MessageMeta {
	s.t.Helper()
	sv, err := o.Save(box, folder, nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))})
	if err != nil {
		s.t.Fatalf("save: %v", err)
	}
	return sv.Meta
}

func (s *shareRig) copies(box mailbox.Box, folder, user string) int {
	s.t.Helper()
	f, err := keyfile.ReadFolder(cryptDir(s.t, box, folder))
	if err != nil {
		s.t.Fatal(err)
	}
	return len(f.SharesOf(user))
}

func readErr(box mailbox.Box, folder string, m *mailbox.MessageMeta) (string, error) {
	rc, err := box.(*mailboxbase.Box).OpenMessage(folder, m)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	var b bytes.Buffer
	_, err = b.ReadFrom(rc)
	return b.String(), err
}

func setACL(t *testing.T, st *acl.Store, folder, text string) error {
	t.Helper()
	a, err := mailbox.ParseACLString(text)
	if err != nil {
		t.Fatal(err)
	}
	if a == nil {
		a = mailbox.ACL{}
	}
	return st.Set(folder, a)
}

var userKeyModes = []string{"server", "none", "password"}

// Under server and none the owner's key opens another user's folder and the
// ACL alone decides (owner, 2026-12-06): a reader opens it with no copy, a
// grant to anyone or a group is not refused, a delivery's first key makes
// none, and no key file carries one.
func TestUnderServerAndNoneTheACLAloneDecides(t *testing.T) {
	for _, d := range keyedDrivers {
		for _, mode := range []string{"server", "none"} {
			t.Run(d.name+"/"+mode, func(t *testing.T) {
				s := newShareRig(t, d, mode)
				s.withKey("bob")
				alice, ao := s.open("alice", "alice")
				st := s.acl(alice, ao)
				if err := alice.Store().Create("Team"); err != nil {
					t.Fatal(err)
				}
				for _, who := range []string{"user=bob lr", "anyone lr", "group=staff lr", "user=carol lr"} {
					if err := setACL(t, st, "Team", who+"\n"); err != nil {
						t.Fatalf("%s refused: %v", who, err)
					}
				}
				dbox, dops := s.delivery("alice")
				m := s.save(dbox, dops, "Team", "Subject: d\r\n\r\ndelivered\r\n")
				for _, reader := range []string{"bob", "dave"} {
					b, _ := s.open("alice", reader)
					if got, err := readErr(b, "Team", m); err != nil || !strings.Contains(got, "delivered") {
						t.Fatalf("%s reads %q, %v", reader, got, err)
					}
				}
				f, _ := keyfile.ReadFolder(cryptDir(t, alice, "Team"))
				if f == nil || len(f.Shares) != 0 {
					t.Fatalf("copies under %s: %+v", mode, f)
				}
			})
		}
	}
}

// Under password a named user with a key gets a copy and reads; without r the
// copy goes and they read nothing; the owner still reads (§14.7).
func TestUnderPasswordAShareFollowsTheReadRight(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			s.withKey("bob")
			alice, ao := s.open("alice", "alice")
			m := s.save(alice, ao, "INBOX", "Subject: s\r\n\r\nfor bob\r\n")
			st := s.acl(alice, ao)
			bob, _ := s.open("alice", "bob")
			if _, err := readErr(bob, "INBOX", m); !errors.Is(err, mailcrypt.ErrNoShareCopy) {
				t.Fatalf("before the grant bob reads: %v", err)
			}
			if err := setACL(t, st, "INBOX", "user=bob lr\n"); err != nil {
				t.Fatalf("grant: %v", err)
			}
			if got, err := readErr(bob, "INBOX", m); err != nil || !strings.Contains(got, "for bob") {
				t.Fatalf("granted, bob reads %q, %v", got, err)
			}
			if err := setACL(t, st, "INBOX", "user=bob l\n"); err != nil {
				t.Fatalf("revoke: %v", err)
			}
			if _, err := readErr(bob, "INBOX", m); !errors.Is(err, mailcrypt.ErrNoShareCopy) {
				t.Fatalf("without r bob reads: %v", err)
			}
			if n := s.copies(alice, "INBOX", "bob"); n != 0 {
				t.Fatalf("bob's copy stays after r went: %d", n)
			}
			if got, err := readErr(alice, "INBOX", m); err != nil || !strings.Contains(got, "for bob") {
				t.Fatalf("the owner reads %q, %v", got, err)
			}
			noClearKeys(t, s)
		})
	}
}

// Under password anyone, authenticated, a group and a user without a key are
// refused at the grant, key or no key in the folder, and the ACL stays; a
// right without r is not refused (finding 3; owner, 2026-12-06).
func TestUnderPasswordTheGrantIsRefusedKeyOrNoKey(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			alice, ao := s.open("alice", "alice")
			s.save(alice, ao, "INBOX", "Subject: k\r\n\r\nkeyed\r\n")
			if err := alice.Store().Create("New"); err != nil {
				t.Fatal(err)
			}
			st := s.acl(alice, ao)
			for _, folder := range []string{"INBOX", "New"} {
				if err := setACL(t, st, folder, "anyone p\n"); err != nil {
					t.Fatalf("%s: a grant without r refused: %v", folder, err)
				}
				for _, who := range []string{"anyone", "authenticated", "group=staff", "user=carol"} {
					var re *mailcrypt.ShareRefusedError
					if err := setACL(t, st, folder, who+" lr\n"); !errors.As(err, &re) {
						t.Fatalf("%s %s: %v, want a refusal", folder, who, err)
					}
					if got, _ := st.Get(folder); len(acl.Readers(got)) != 0 {
						t.Fatalf("%s %s refused, yet the ACL reads %v", folder, who, got)
					}
				}
			}
		})
	}
}

// Under password the usual order of a shared folder: created, shared, then
// mail arrives by delivery, which makes the folder's first key with no
// session and no callback. The reader reads (finding 1).
func TestUnderPasswordADeliveryMakesTheCopies(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			s.withKey("bob")
			alice, ao := s.open("alice", "alice")
			if err := alice.Store().Create("Team"); err != nil {
				t.Fatal(err)
			}
			if err := setACL(t, s.acl(alice, ao), "Team", "user=bob lr\n"); err != nil {
				t.Fatal(err)
			}
			dbox, dops := s.delivery("alice")
			m := s.save(dbox, dops, "Team", "Subject: d\r\n\r\nby lmtp\r\n")
			bob, _ := s.open("alice", "bob")
			if got, err := readErr(bob, "Team", m); err != nil || !strings.Contains(got, "by lmtp") {
				t.Fatalf("bob reads %q, %v", got, err)
			}
		})
	}
}

// Sharing again restores a lost copy: an ACL write syncs whenever the folder
// has readers, not only when they change (finding 2).
func TestSharingAgainRestoresTheCopy(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			s.withKey("bob")
			alice, ao := s.open("alice", "alice")
			m := s.save(alice, ao, "INBOX", "Subject: a\r\n\r\nagain\r\n")
			st := s.acl(alice, ao)
			if err := setACL(t, st, "INBOX", "user=bob lr\n"); err != nil {
				t.Fatal(err)
			}
			dir := cryptDir(t, alice, "INBOX")
			f, _ := keyfile.ReadFolder(dir)
			f.Shares = nil
			if err := keyfile.WriteFolder(dir, f); err != nil {
				t.Fatal(err)
			}
			if err := setACL(t, st, "INBOX", "user=bob lr\n"); err != nil {
				t.Fatal(err)
			}
			bob, _ := s.open("alice", "bob")
			if got, err := readErr(bob, "INBOX", m); err != nil || !strings.Contains(got, "again") {
				t.Fatalf("shared again, bob reads %q, %v", got, err)
			}
		})
	}
}

// Copies follow the ACL that decides the right (finding 4): a grant on a
// parent reaches the subfolder that inherits it, keyed or keyed later; a
// subfolder's own ACL taking over drops the copy; its removal brings back
// the parent's.
func TestCopiesFollowTheInheritedACL(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			s.withKey("bob")
			alice, ao := s.open("alice", "alice")
			for _, f := range []string{"Team", "Team/Old", "Team/New"} {
				if err := alice.Store().Create(f); err != nil {
					t.Fatal(err)
				}
			}
			old := s.save(alice, ao, "Team/Old", "Subject: o\r\n\r\nolder\r\n")
			st := s.acl(alice, ao)
			if err := setACL(t, st, "Team", "user=bob lr\n"); err != nil {
				t.Fatal(err)
			}
			bob, _ := s.open("alice", "bob")
			if got, err := readErr(bob, "Team/Old", old); err != nil || !strings.Contains(got, "older") {
				t.Fatalf("the inheriting folder with a key: bob reads %q, %v", got, err)
			}
			dbox, dops := s.delivery("alice")
			m := s.save(dbox, dops, "Team/New", "Subject: n\r\n\r\nnewer\r\n")
			if got, err := readErr(bob, "Team/New", m); err != nil || !strings.Contains(got, "newer") {
				t.Fatalf("the inheriting folder keyed later: bob reads %q, %v", got, err)
			}
			if err := setACL(t, st, "Team/Old", "user=alice lrswipkxtea\n"); err != nil {
				t.Fatal(err)
			}
			if n := s.copies(alice, "Team/Old", "bob"); n != 0 {
				t.Fatalf("an own ACL without bob, and bob keeps %d copies", n)
			}
			if err := st.Remove("Team/Old"); err != nil {
				t.Fatal(err)
			}
			if got, err := readErr(bob, "Team/Old", old); err != nil || !strings.Contains(got, "older") {
				t.Fatalf("back to the parent's ACL: bob reads %q, %v", got, err)
			}
		})
	}
}

// noClearKeys reads every key file under every home: no private key in the
// clear, every copy wrapped to a user's key.
func noClearKeys(t *testing.T, s *shareRig) {
	t.Helper()
	for _, h := range s.homes {
		_ = filepath.WalkDir(h, func(p string, de fs.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return nil
			}
			raw, _ := os.ReadFile(p)
			if bytes.Contains(raw, []byte("AGE-SECRET-KEY")) {
				t.Errorf("%s holds a private key in the clear", p)
			}
			if de.Name() != keyfile.FolderFile {
				return nil
			}
			f, err := keyfile.ReadFolder(filepath.Dir(p))
			if err != nil {
				t.Fatal(err)
			}
			for _, sh := range f.Shares {
				if sh.Wrap != keyfile.WrapUser || sh.Private == "" {
					t.Errorf("%s: the copy for %s is %q", p, sh.Grantee, sh.Wrap)
				}
			}
			return nil
		})
	}
}

// Under user_key: password a public namespace's folders are the server key's:
// one user saves, another reads with no copy and no password of the store's,
// and its key file does not open without the server key (owner, 2026-12-06).
func TestPublicFoldersUnderPasswordAreTheServerKeys(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			root := t.TempDir()
			open := func(user string, layer *mailcrypt.Layer) (mailbox.Box, *Ops) {
				base := s.info(user)
				ui, err := mailbox.NamespaceUserInfo(base, mailbox.Location{Path: root, Driver: d.name}, ".", mailbox.SharedByAll)
				if err != nil {
					t.Fatal(err)
				}
				store := mailbox.Validating(d.make(layer), mailbox.NameRules{}).OpenUser(ui)
				if err := store.Init(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				box := mailboxbase.Open(store, file.New().OpenUser(ui))
				return box, New(Config{Protocol: "test", Locker: s.rig.dial()}, box, ui)
			}
			alice, ao := open("alice", s.layer)
			m := s.save(alice, ao, "INBOX", "Subject: p\r\n\r\npublic\r\n")
			bob, _ := open("bob", s.layer)
			if got, err := readErr(bob, "INBOX", m); err != nil || !strings.Contains(got, "public") {
				t.Fatalf("another user reads %q, %v", got, err)
			}
			u, err := keyfile.ReadUser(alice.(interface{ StoreRoot() string }).StoreRoot())
			if err != nil || u.ActiveKey() == nil || u.ActiveKey().Protection != "server" {
				t.Fatalf("the public store's key: %+v %v", u, err)
			}
			other, _ := age.GenerateX25519Identity()
			if _, err := u.ActiveKey().Identity([]age.Identity{other}); err == nil {
				t.Fatal("the public store's key opens without the server key")
			}
			if _, err := u.ActiveKey().Identity([]age.Identity{s.server}); err != nil {
				t.Fatalf("the server key does not open it: %v", err)
			}
			noClearKeys(t, &shareRig{homes: map[string]string{"public": root}})
		})
	}
}

// slowGrant holds a grant between its copies and its ACL write, the window a
// first save must not fall into, until release is closed.
type slowGrant struct {
	*KeyShares
	synced  chan struct{}
	once    sync.Once
	release chan struct{}
}

func (g *slowGrant) Sync(folder string, readers, require, renew []string) error {
	err := g.KeyShares.Sync(folder, readers, require, renew)
	if len(require) > 0 {
		g.once.Do(func() { close(g.synced) })
		select {
		case <-g.release:
		case <-time.After(5 * time.Second): // a safety net, not a bound the row checks
		}
	}
	return err
}

// The seam: a folder's first key made while a grant is between its two steps
// waits for the ACL, and is made with bob's copy (reviewer, 2026-12-06).
func TestAFirstSaveInsideAGrantWaitsForIt(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			s.withKey("bob")
			alice, ao := s.open("alice", "alice")
			st := s.acl(alice, ao)
			slow := &slowGrant{KeyShares: ao.KeyShares(alice, s.roots), synced: make(chan struct{}), release: make(chan struct{})}
			spy := &waitCounter{Locker: ao.cfg.Locker, reached: make(chan struct{})}
			ao.cfg.Locker = spy
			// The window stays open until the key maker waits for the thread lock.
			go func() { <-spy.reached; close(slow.release) }()
			st.SetKeyShares(slow)
			if err := alice.Store().Create("Team"); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- setACL(t, st, "Team", "user=bob lr\n") }()
			<-slow.synced
			// The key made inside the window by a path that takes the owner's
			// thread lock and no folder lock (a copy's re-wrap does).
			if err := ao.EnsureFolderKey(alice, "Team"); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			m := s.save(alice, ao, "Team", "Subject: r\r\n\r\ninside\r\n")
			bob, _ := s.open("alice", "bob")
			if got, err := readErr(bob, "Team", m); err != nil || !strings.Contains(got, "inside") {
				t.Fatalf("bob reads %q, %v", got, err)
			}
		})
	}
}

// The owner reads their own mail in every driver and user_key mode: sdbox
// under password built its read view without the session's key and opened
// nothing, even for the owner (found in this change).
func TestTheOwnerReadsInEveryDriverAndMode(t *testing.T) {
	for _, d := range keyedDrivers {
		for _, mode := range userKeyModes {
			t.Run(d.name+"/"+mode, func(t *testing.T) {
				s := newShareRig(t, d, mode)
				alice, ao := s.open("alice", "alice")
				m := s.save(alice, ao, "INBOX", "Subject: o\r\n\r\nmine\r\n")
				if got, err := readErr(alice, "INBOX", m); err != nil || !strings.Contains(got, "mine") {
					t.Fatalf("the owner reads %q, %v", got, err)
				}
			})
		}
	}
}

// Two ACL writes under different ACL locks rewrite one key file: the parent's
// syncs the folder inheriting it, while that folder's own first ACL is
// written. The parent's sync is held between its read of the key file and its
// write until the folder's own write is over, or 500 ms. Under the owner's
// thread lock the folder's write waits for the parent's; without it the
// parent's stale write would drop carol's copy, whose right the folder's own
// ACL gives (reviewer, 2026-12-06).
func TestTwoACLWritesOnOneKeyFileTakeTurns(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			s.withKey("bob")
			s.withKey("carol")
			alice, ao := s.open("alice", "alice")
			for _, f := range []string{"Team", "Team/Sub"} {
				if err := alice.Store().Create(f); err != nil {
					t.Fatal(err)
				}
			}
			m := s.save(alice, ao, "Team/Sub", "Subject: t\r\n\r\nturns\r\n")
			// Two sessions: one writes the parent's ACL, the other the folder's.
			_, ao2 := s.open("alice", "alice")
			parent, child := s.aclAs(alice, ao, "one"), s.aclAs(alice, ao2, "two")
			held, childDone := make(chan struct{}), make(chan struct{})
			// The first sync of the folder is held; the others pass at once (a
			// sync.Once would make them wait for it, and hide the lock).
			var first atomic.Bool
			mailcrypt.PauseSyncsForTest(func(folder string) {
				if folder != "Team/Sub" || !first.CompareAndSwap(false, true) {
					return
				}
				close(held)
				select {
				case <-childDone:
				case <-time.After(500 * time.Millisecond):
				}
			})
			t.Cleanup(func() { mailcrypt.PauseSyncsForTest(nil) })
			done := make(chan error, 1)
			go func() { done <- setACL(t, parent, "Team", "user=bob lr\n") }()
			<-held
			if err := setACL(t, child, "Team/Sub", "user=carol lr\n"); err != nil {
				t.Fatal(err)
			}
			close(childDone)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			carol, _ := s.open("alice", "carol")
			if got, err := readErr(carol, "Team/Sub", m); err != nil || !strings.Contains(got, "turns") {
				t.Fatalf("carol reads %q, %v", got, err)
			}
		})
	}
}

// With acl.defaults_from_inbox INBOX's rights hold for every folder with no
// ACL of its own on its path, not only for INBOX's subfolders: a grant on
// INBOX reaches a keyed folder outside it, and one keyed later by a delivery
// (reviewer, 2026-12-06).
func TestUnderDefaultsFromInboxAGrantOnInboxReachesEveryFolder(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			s.fromInbox = true
			s.withKey("bob")
			alice, ao := s.open("alice", "alice")
			for _, f := range []string{"Archive", "Projects", "Projects/Old"} {
				if err := alice.Store().Create(f); err != nil {
					t.Fatal(err)
				}
			}
			arch := s.save(alice, ao, "Archive", "Subject: a\r\n\r\narchived\r\n")
			if err := setACL(t, s.acl(alice, ao), "INBOX", "user=bob lr\n"); err != nil {
				t.Fatal(err)
			}
			bob, _ := s.open("alice", "bob")
			if got, err := readErr(bob, "Archive", arch); err != nil || !strings.Contains(got, "archived") {
				t.Fatalf("a keyed folder outside INBOX: bob reads %q, %v", got, err)
			}
			dbox, dops := s.delivery("alice")
			m := s.save(dbox, dops, "Projects/Old", "Subject: p\r\n\r\nlater\r\n")
			if got, err := readErr(bob, "Projects/Old", m); err != nil || !strings.Contains(got, "later") {
				t.Fatalf("a folder keyed later outside INBOX: bob reads %q, %v", got, err)
			}
		})
	}
}

// failingSync fails the syncs after an ACL write (those requiring nobody),
// or the hold of one folder.
type failingSync struct {
	*KeyShares
	holdFails string
}

func (f *failingSync) Hold(folder string, fn func() error) error {
	if folder == f.holdFails {
		return errors.New("hold refused")
	}
	return f.KeyShares.Hold(folder, fn)
}

func (f *failingSync) Sync(folder string, readers, require, renew []string) error {
	if len(require) == 0 {
		return errors.New("sync failed")
	}
	return f.KeyShares.Sync(folder, readers, require, renew)
}

func sharesFailed(t *testing.T) float64 {
	t.Helper()
	mfs, _ := prometheus.DefaultGatherer.Gather()
	for _, mf := range mfs {
		if mf.GetName() != "mailbox_crypt_shares_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "op" && l.GetValue() == "failed" {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// A sync that fails after an ACL write is counted, for the folder written and
// for each folder inheriting it, whether the sync or its hold failed: the
// reader without a copy shows somewhere other than in a Debug line
// (reviewer, 2026-12-06).
func TestAFailedSyncAfterAnACLWriteIsCounted(t *testing.T) {
	for _, tc := range []struct {
		name, holdFails string
	}{{"sync fails", ""}, {"hold fails", "Team/Sub"}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newShareRig(t, keyedDrivers[0], "password")
			s.withKey("bob")
			alice, ao := s.open("alice", "alice")
			for _, f := range []string{"Team", "Team/Sub"} {
				if err := alice.Store().Create(f); err != nil {
					t.Fatal(err)
				}
				s.save(alice, ao, f, "Subject: f\r\n\r\nx\r\n")
			}
			st := s.acl(alice, ao)
			st.SetKeyShares(&failingSync{KeyShares: ao.KeyShares(alice, s.roots), holdFails: tc.holdFails})
			before := sharesFailed(t)
			if err := setACL(t, st, "Team", "user=bob lr\n"); err != nil {
				t.Fatal(err)
			}
			if d := sharesFailed(t) - before; d != 2 {
				t.Fatalf("%v failed syncs counted, want 2: Team and Team/Sub", d)
			}
		})
	}
}

// Under password a reader's copy that is not of the folder key: the reader is
// refused; the owner, in their own session, repeats the same ACL write, which
// makes the copy afresh from the folder key, and the reader reads (MAILCRYPT
// §14.4, reviewer 2026-12-08).
func TestTheOwnersACLWriteMakesABadCopyAgain(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			s.withKey("bob")
			alice, ao := s.open("alice", "alice")
			m := s.save(alice, ao, "INBOX", "Subject: a\r\n\r\nfor bob\r\n")
			st := s.acl(alice, ao)
			if err := setACL(t, st, "INBOX", "user=bob lr\n"); err != nil {
				t.Fatal(err)
			}
			dir := cryptDir(t, alice, "INBOX")
			f, _ := keyfile.ReadFolder(dir)
			stranger, _ := age.GenerateX25519Identity()
			for i := range f.Shares {
				f.Shares[i].Private, _ = keyfile.WrapIdentity(stranger, recipientOf(t, s.keys["bob"]))
			}
			if err := keyfile.WriteFolder(dir, f); err != nil {
				t.Fatal(err)
			}
			if _, err := readErr(s.elsewhere("alice", "bob", "", s.keys["bob"]), "INBOX", m); err == nil {
				t.Fatal("bob read through a copy that is not of the folder key")
			}
			if err := setACL(t, st, "INBOX", "user=bob lr\n"); err != nil {
				t.Fatal(err)
			}
			if got, err := readErr(s.elsewhere("alice", "bob", "", s.keys["bob"]), "INBOX", m); err != nil || !strings.Contains(got, "for bob") {
				t.Fatalf("after the owner's ACL write bob reads %q, %v", got, err)
			}
		})
	}
}

// recipientOf is an identity's public half.
func recipientOf(t *testing.T, id age.Identity) age.Recipient {
	t.Helper()
	r, err := keyfile.ParseRecipient(keyfile.PublicOf(id))
	if err != nil {
		t.Fatal(err)
	}
	return r
}
