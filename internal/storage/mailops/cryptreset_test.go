package mailops

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Every read-back below goes through another process (shareRig.elsewhere): a
// ring with empty caches, which opens the key files as they are on disk.

func mustRead(t *testing.T, box mailbox.Box, folder string, m *mailbox.MessageMeta, want string) {
	t.Helper()
	got, err := readErr(box, folder, m)
	if err != nil || !strings.Contains(got, want) {
		t.Fatalf("%s: %q read as %q, %v", folder, want, got, err)
	}
}

// activeUserKey is the public half of user's active key on disk.
func (s *shareRig) activeUserKey(user string) string {
	s.t.Helper()
	pub, err := s.layer.KeyRing().ActiveUserKey(mailcrypt.FolderRef{User: user, Root: s.roots(user)})
	if err != nil || pub == "" {
		s.t.Fatalf("%s's active user key: %q %v", user, pub, err)
	}
	return pub
}

// folderKeyUsers are the user keys folder's keys are wrapped to, the active
// folder key's first.
func folderKeyUsers(t *testing.T, box mailbox.Box, folder string) []string {
	t.Helper()
	f, err := keyfile.ReadFolder(cryptDir(t, box, folder))
	if err != nil || f == nil {
		t.Fatalf("%s keys: %v", folder, err)
	}
	out := []string{f.ActiveKey().User}
	for _, k := range f.Keys {
		if k.ID != f.Active {
			out = append(out, k.User)
		}
	}
	return out
}

// A reset password (MAILCRYPT §14.3, §14.12): the old password is gone and
// user-key generate with the new one adds a key without --rewrap-folders. In
// every driver, mail saved by a session and mail delivered by LMTP into
// folders that already had a key read in another process with the new
// password; mail sealed before stays locked there; a reader the folder is
// shared with reads the new mail; two deliveries at once make one new folder
// key; and a save after it reads no key file.
func TestAResetPasswordKeysTheFoldersAgain(t *testing.T) {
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
			oldInbox := s.save(alice, ao, "INBOX", "Subject: o\r\n\r\nold inbox\r\n")
			oldTeam := s.save(alice, ao, "Team", "Subject: o\r\n\r\nold team\r\n")

			if _, _, err := ao.GenerateUserKey(alice, []byte("reset"), false, nil); err != nil {
				t.Fatalf("user-key generate: %v", err)
			}

			var wg sync.WaitGroup
			start := make(chan struct{})
			metas := make([]*mailbox.MessageMeta, 2)
			for i := range metas {
				dbox, dops := s.delivery("alice")
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					body := fmt.Sprintf("Subject: n%d\r\n\r\nnew inbox %d\r\n", i, i)
					sv, err := dops.Save(dbox, "INBOX", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))})
					if err != nil {
						t.Errorf("delivery %d: %v", i, err)
						return
					}
					metas[i] = sv.Meta
				}(i)
			}
			close(start)
			wg.Wait()
			if f, _ := keyfile.ReadFolder(cryptDir(t, alice, "INBOX")); f == nil || len(f.Keys) != 2 {
				t.Fatalf("INBOX keys after two deliveries: want the old and one new")
			}

			_, nbox, info := s.handle("alice")
			nops := New(Config{Protocol: "test", Locker: s.rig.dial()}, nbox, info)
			if _, err := nops.UnlockUserKey(nbox, []byte("reset")); err != nil {
				t.Fatalf("login with the new password: %v", err)
			}
			newTeam := s.save(nbox, nops, "Team", "Subject: n\r\n\r\nnew team\r\n")
			before := keyfile.Reads()
			s.save(nbox, nops, "Team", "Subject: n2\r\n\r\nagain\r\n")
			if n := keyfile.Reads() - before; n != 0 {
				t.Fatalf("a save into a re-keyed folder read %d key files", n)
			}
			dbox, dops := s.delivery("alice")
			before = keyfile.Reads()
			s.save(dbox, dops, "INBOX", "Subject: n3\r\n\r\nlater\r\n")
			if n := keyfile.Reads() - before; n != 0 {
				t.Fatalf("a delivery into a re-keyed folder read %d key files", n)
			}

			there := s.elsewhere("alice", "alice", "reset", nil)
			for i, m := range metas {
				mustRead(t, there, "INBOX", m, fmt.Sprintf("new inbox %d", i))
			}
			mustRead(t, there, "Team", newTeam, "new team")
			for folder, m := range map[string]*mailbox.MessageMeta{"INBOX": oldInbox, "Team": oldTeam} {
				if _, err := readErr(there, folder, m); !errors.Is(err, mailcrypt.ErrUserKeyLocked) {
					t.Fatalf("%s mail sealed before the reset: %v, want the locked answer", folder, err)
				}
			}
			bobThere := s.elsewhere("alice", "bob", "", s.coldKey("bob", "pw-bob"))
			mustRead(t, bobThere, "Team", newTeam, "new team")
		})
	}
}

// Under server and none user-key generate without --rewrap-folders keeps the
// old key (reviewer, 2026-12-07): old mail reads in another process, and new
// mail is sealed to a folder key wrapped to the new user key, the old folder
// key staying in the file.
func TestGenerateUnderServerAndNoneKeepsOldMail(t *testing.T) {
	for _, d := range keyedDrivers {
		for _, mode := range []string{"server", "none"} {
			t.Run(d.name+"/"+mode, func(t *testing.T) {
				s := newShareRig(t, d, mode)
				alice, ao := s.open("alice", "alice")
				old := s.save(alice, ao, "INBOX", "Subject: o\r\n\r\nbefore generate\r\n")
				oldUser := s.activeUserKey("alice")
				if _, _, err := ao.GenerateUserKey(alice, nil, false, nil); err != nil {
					t.Fatalf("user-key generate: %v", err)
				}
				newUser := s.activeUserKey("alice")
				if newUser == oldUser {
					t.Fatal("generate did not make a new active key")
				}
				dbox, dops := s.delivery("alice")
				m := s.save(dbox, dops, "INBOX", "Subject: n\r\n\r\nafter generate\r\n")
				if got := folderKeyUsers(t, alice, "INBOX"); len(got) != 2 || got[0] != newUser || got[1] != oldUser {
					t.Fatalf("INBOX's keys are wrapped to %v, want the new user key active and the old kept", got)
				}
				there := s.elsewhere("alice", "alice", "", nil)
				mustRead(t, there, "INBOX", old, "before generate")
				mustRead(t, there, "INBOX", m, "after generate")
			})
		}
	}
}

// --rewrap-folders while the account is written (reviewer, 2026-12-07): a
// first save into a new folder, and a grant to the user on another owner's
// folder, made in the middle of the run, both read afterwards in another
// process, and every key ends on the active user key.
func TestRewrapFoldersWhileTheAccountIsWritten(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			s := newShareRig(t, d, "password")
			s.withKey("bob")
			bob, bo := s.open("bob", "bob")
			own := s.save(bob, bo, "INBOX", "Subject: b\r\n\r\nbob's own\r\n")
			alice, ao := s.open("alice", "alice")
			if err := alice.Store().Create("Late"); err != nil {
				t.Fatal(err)
			}
			shared := s.save(alice, ao, "Late", "Subject: l\r\n\r\nshared late\r\n")
			var fresh *mailbox.MessageMeta
			once := false
			mailcrypt.SetRewrapSeamForTest(func(string) error {
				if once {
					return nil
				}
				once = true
				if err := bob.Store().Create("New"); err != nil {
					return err
				}
				dbox, dops := s.delivery("bob")
				fresh = s.save(dbox, dops, "New", "Subject: f\r\n\r\nfirst in new\r\n")
				return setACL(t, s.acl(alice, ao), "Late", "user=bob lr\n")
			})
			t.Cleanup(func() { mailcrypt.SetRewrapSeamForTest(nil) })
			if _, _, err := bo.GenerateUserKey(bob, []byte("pw-bob"), true, nil); err != nil {
				t.Fatalf("generate --rewrap-folders: %v", err)
			}
			if !once || fresh == nil {
				t.Fatal("the seam did not run")
			}
			active := s.activeUserKey("bob")
			for _, folder := range []string{"INBOX", "New"} {
				for _, u := range folderKeyUsers(t, bob, folder) {
					if u != active {
						t.Fatalf("%s has a key on %s, not the active %s", folder, u, active)
					}
				}
			}
			there := s.elsewhere("bob", "bob", "pw-bob", nil)
			mustRead(t, there, "INBOX", own, "bob's own")
			mustRead(t, there, "New", fresh, "first in new")
			bobThere := s.elsewhere("alice", "bob", "", s.coldKey("bob", "pw-bob"))
			mustRead(t, bobThere, "Late", shared, "shared late")
		})
	}
}

// A --rewrap-folders run stopped after any folder and run again ends with
// every key on the active user key, and all mail reads in another process
// at every point (reviewer, 2026-12-07).
func TestAStoppedRewrapRunsAgain(t *testing.T) {
	for _, d := range keyedDrivers {
		for _, stopAfter := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/after-%d", d.name, stopAfter), func(t *testing.T) {
				s := newShareRig(t, d, "server")
				alice, ao := s.open("alice", "alice")
				msgs := map[string]*mailbox.MessageMeta{}
				for _, folder := range []string{"INBOX", "A", "B"} {
					if folder != "INBOX" {
						if err := alice.Store().Create(folder); err != nil {
							t.Fatal(err)
						}
					}
					msgs[folder] = s.save(alice, ao, folder, "Subject: x\r\n\r\nin "+folder+"\r\n")
				}
				n := 0
				stop := errors.New("stopped")
				mailcrypt.SetRewrapSeamForTest(func(string) error {
					n++
					if n == stopAfter {
						return stop
					}
					return nil
				})
				t.Cleanup(func() { mailcrypt.SetRewrapSeamForTest(nil) })
				if _, _, err := ao.GenerateUserKey(alice, nil, true, nil); !errors.Is(err, stop) {
					t.Fatalf("the run was not stopped: %v", err)
				}
				mailcrypt.SetRewrapSeamForTest(nil)
				there := s.elsewhere("alice", "alice", "", nil)
				for folder, m := range msgs {
					mustRead(t, there, folder, m, "in "+folder)
				}
				if _, _, err := ao.RewrapFolders(alice, nil, nil); err != nil {
					t.Fatalf("run again: %v", err)
				}
				active := s.activeUserKey("alice")
				for folder, m := range msgs {
					for _, u := range folderKeyUsers(t, alice, folder) {
						if u != active {
							t.Fatalf("%s keeps a key on %s after the second run", folder, u)
						}
					}
					mustRead(t, s.elsewhere("alice", "alice", "", nil), folder, m, "in "+folder)
				}
			})
		}
	}
}

// user-key generate --rewrap-folders under password (MAILCRYPT §14.8): the
// reader's copies in another owner's folder are re-wrapped under that
// owner's lock to the reader's new key, which reads them in another process,
// old mail included.
func TestRewrapFoldersKeepsTheReadersCopies(t *testing.T) {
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
			m := s.save(alice, ao, "Team", "Subject: t\r\n\r\nshared before\r\n")
			bobOwn, bo := s.open("bob", "bob")
			own := s.save(bobOwn, bo, "INBOX", "Subject: b\r\n\r\nbob's own\r\n")
			shared := func() ([]mailbox.KeyDir, error) {
				return []mailbox.KeyDir{{Dir: cryptDir(t, alice, "Team"), Hold: ao.HoldKeys(alice)}}, nil
			}
			folders, copies, err := bo.GenerateUserKey(bobOwn, []byte("pw-bob"), true, shared)
			if err != nil || copies != 1 || folders != 1 {
				t.Fatalf("generate --rewrap-folders: %d folders, %d copies, %v", folders, copies, err)
			}
			f, _ := keyfile.ReadFolder(cryptDir(t, alice, "Team"))
			active := s.activeUserKey("bob")
			for _, sh := range f.SharesOf("bob") {
				if sh.User != active {
					t.Fatalf("bob's copy is on %s, not the active %s", sh.User, active)
				}
			}
			mustRead(t, s.elsewhere("alice", "bob", "", s.coldKey("bob", "pw-bob")), "Team", m, "shared before")
			mustRead(t, s.elsewhere("bob", "bob", "pw-bob", nil), "INBOX", own, "bob's own")
		})
	}
}
