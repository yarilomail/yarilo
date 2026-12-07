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

// A reset password (MAILCRYPT §14.3, §14.12): the old password is gone and
// user-key generate with the new one makes a new key without
// --rewrap-folders. In every driver, mail saved by a session and mail
// delivered by LMTP into folders that already had a key read with the new
// password; mail sealed before stays locked; a reader the folder is shared
// with reads the new mail; two saves at once make one new key; and a save
// after it reads no key file.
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

			// Two deliveries at once into INBOX make one new key.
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
				n := 0
				if f != nil {
					n = len(f.Keys)
				}
				t.Fatalf("%d INBOX keys after two deliveries, want the old and one new", n)
			}

			// A session that logs in with the new password saves into Team.
			store, nbox, info := s.handle("alice")
			_ = store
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

			for i, m := range metas {
				if got, err := readErr(nbox, "INBOX", m); err != nil || !strings.Contains(got, fmt.Sprintf("new inbox %d", i)) {
					t.Fatalf("delivered mail %d with the new password: %q %v", i, got, err)
				}
			}
			if got, err := readErr(nbox, "Team", newTeam); err != nil || !strings.Contains(got, "new team") {
				t.Fatalf("saved mail with the new password: %q %v", got, err)
			}
			for folder, m := range map[string]*mailbox.MessageMeta{"INBOX": oldInbox, "Team": oldTeam} {
				if _, err := readErr(nbox, folder, m); !errors.Is(err, mailcrypt.ErrUserKeyLocked) {
					t.Fatalf("%s mail sealed before the reset: %v, want the locked answer", folder, err)
				}
			}
			bob, _ := s.open("alice", "bob")
			if got, err := readErr(bob, "Team", newTeam); err != nil || !strings.Contains(got, "new team") {
				t.Fatalf("bob reads the shared folder after the reset: %q %v", got, err)
			}
		})
	}
}

// user-key generate --rewrap-folders under password (MAILCRYPT §14.8): the
// reader's copies in another owner's folder are re-wrapped under that
// owner's lock, so the reader keeps reading the shared folder, old mail
// included, with the new key; the owner's copies list is unchanged.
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
			shared := []mailbox.KeyDir{{Dir: cryptDir(t, alice, "Team"), Hold: ao.HoldKeys(alice)}}
			folders, copies, err := bo.GenerateUserKey(bobOwn, []byte("pw-bob"), true, shared)
			if err != nil || copies != 1 || folders != 1 {
				t.Fatalf("generate --rewrap-folders: %d folders, %d copies, %v", folders, copies, err)
			}
			s.withKey("bob") // the new key, opened with the same password
			bob, _ := s.open("alice", "bob")
			if got, err := readErr(bob, "Team", m); err != nil || !strings.Contains(got, "shared before") {
				t.Fatalf("bob reads the shared folder with the new key: %q %v", got, err)
			}
			bobAgain, _ := s.open("bob", "bob")
			if got, err := readErr(bobAgain, "INBOX", own); err != nil || !strings.Contains(got, "bob's own") {
				t.Fatalf("bob reads his own old mail with the new key: %q %v", got, err)
			}
			if n := s.copies(alice, "Team", "bob"); n != 1 {
				t.Fatalf("%d copies for bob after the re-wrap, want 1", n)
			}
		})
	}
}
