package mailops

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// plainRig is one driver without encryption, with a real lock service.
func plainRig(t *testing.T, d keyedDriver) *keyedRig {
	return &keyedRig{dial: lockstest.Server(t), drv: d}
}

// fillFolder saves n messages into folder, the way a client's APPEND and
// COPY do.
func fillFolder(t *testing.T, box mailbox.Box, o *Ops, folder string, n int) {
	t.Helper()
	for i := range n {
		body := fmt.Sprintf("Subject: %d\r\n\r\n%s\r\n", i, strings.Repeat("x", 200))
		if _, err := o.Save(box, folder, nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
	}
}

// Deleting a folder in mdbox releases its messages' records, so the next
// purge drops them: before, the folder's directory went and the records
// stayed referenced in the map for good (#2838).
func TestDeletingAFolderReleasesItsMdboxRecords(t *testing.T) {
	d := keyedDrivers[2]
	if d.name != "mdbox" {
		t.Fatalf("driver %s, want mdbox", d.name)
	}
	r := plainRig(t, d)
	box, o := r.open(t, "alice@example.com")
	if err := o.CreateFolder(box, "Gone", "Gone"); err != nil {
		t.Fatal(err)
	}
	fillFolder(t, box, o, "Gone", 3)
	fillFolder(t, box, o, "INBOX", 1)
	if err := o.DeleteFolder(box, nil, "Gone", "Gone"); err != nil {
		t.Fatal(err)
	}
	stats, err := mailbox.Driver(box.Store()).(interface {
		Purge() (mdbox.PurgeStats, error)
	}).Purge()
	if err != nil {
		t.Fatal(err)
	}
	if stats.RecordsExpunged != 3 || stats.RecordsKept != 1 {
		t.Fatalf("purge after deleting a folder of 3: %+v, want 3 dropped and INBOX's 1 kept", stats)
	}
}

// Deleting a non-empty folder moves the quota usage as removing its messages
// does, on every driver: the usage a session holds drops at once (#2838).
func TestDeletingAFolderMovesTheQuota(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := plainRig(t, d)
			box, o := r.open(t, "alice@example.com")
			if err := o.CreateFolder(box, "Gone", "Gone"); err != nil {
				t.Fatal(err)
			}
			fillFolder(t, box, o, "INBOX", 1)
			fillFolder(t, box, o, "Gone", 4)
			before, err := o.Quota.Usage("test", true)
			if err != nil {
				t.Fatal(err)
			}
			if err := o.DeleteFolder(box, nil, "Gone", "Gone"); err != nil {
				t.Fatal(err)
			}
			after, err := o.Quota.Usage("test", true)
			if err != nil {
				t.Fatal(err)
			}
			if before.Messages-after.Messages != 4 || after.StorageBytes >= before.StorageBytes {
				t.Fatalf("usage %+v after deleting a folder of 4, %+v before", after, before)
			}
		})
	}
}

// expungeRecorder counts the expunges that reach the full-text index: one
// per message removed the ordinary way.
type expungeRecorder struct {
	dropRecorder
	n atomic.Int64
}

func (e *expungeRecorder) Expunge(string, fts.MailboxRef, uint32, [16]byte) error {
	e.n.Add(1)
	return nil
}

// waitExpunged waits for want expunges; the notices go off the command path.
func (e *expungeRecorder) waitExpunged(t *testing.T, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for e.n.Load() < want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := e.n.Load(); got != want {
		t.Fatalf("%d messages removed the ordinary way, want %d", got, want)
	}
}

// twoSessions opens one account twice, as two processes on its storage do:
// separate store and index handles over one home.
func twoSessions(t *testing.T, r *keyedRig, user string, second ...mailboxbase.BoxOption) (mailbox.Box, *Ops, mailbox.Box, *Ops, *expungeRecorder) {
	t.Helper()
	home := t.TempDir()
	rec := &expungeRecorder{}
	open := func(session string, opts ...mailboxbase.BoxOption) (mailbox.Box, *Ops) {
		info := &mailbox.UserInfo{Username: user, Home: home, Driver: r.drv.name, SessionID: session,
			QuotaRules: []string{"*:storage=1G"}}
		store := mailbox.Validating(r.drv.make(r.layer), mailbox.NameRules{}).OpenUser(info)
		if err := store.Init(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		box := mailboxbase.Open(store, file.New().OpenUser(info), opts...)
		return box, New(Config{Protocol: "test", Locker: r.dial(), FTS: rec}, box, info)
	}
	box, o := open("s-1")
	box2, o2 := open("s-2", second...)
	return box, o, box2, o2, rec
}

// purgeOf compacts an mdbox account's storage files.
func purgeOf(t *testing.T, box interface{ Store() mailbox.UserMailbox }) mdbox.PurgeStats {
	t.Helper()
	stats, err := mailbox.Driver(box.Store()).(interface {
		Purge() (mdbox.PurgeStats, error)
	}).Purge()
	if err != nil {
		t.Fatal(err)
	}
	return stats
}

// usageOf is the account's message count as the quota keeps it.
func usageOf(t *testing.T, o *Ops) int64 {
	t.Helper()
	u, err := o.Quota.Usage("test", true)
	if err != nil {
		t.Fatal(err)
	}
	return u.Messages
}

// A message saved after the delete's last listing and before its delete is
// counted under the hold, so the delete empties the folder again and removes
// it the ordinary way: nothing is lost unseen and nothing stays on disk
// (#2838).
func TestASaveBeforeTheDeleteLooksIsRemovedTheOrdinaryWay(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := plainRig(t, d)
			box, o, box2, o2, rec := twoSessions(t, r, "alice@example.com")
			if err := o.CreateFolder(box, "Gone", "Gone"); err != nil {
				t.Fatal(err)
			}
			fillFolder(t, box, o, "INBOX", 1)
			fillFolder(t, box, o, "Gone", 3)
			saved := 0
			PauseDeleteForTest(func(string) {
				if saved == 0 {
					saved++
					fillFolder(t, box2, o2, "Gone", 1)
				}
			})
			t.Cleanup(func() { PauseDeleteForTest(nil) })
			if err := o.DeleteFolder(box, nil, "Gone", "Gone"); err != nil {
				t.Fatalf("delete with a message saved before it looked: %v", err)
			}
			if saved != 1 {
				t.Fatal("the seam did not save")
			}
			if ok, _ := box.Store().FolderExists("Gone"); ok {
				t.Fatal("the folder is still there")
			}
			if n := usageOf(t, o); n != 1 {
				t.Fatalf("usage %d messages after the delete, want INBOX's 1", n)
			}
			// The folder's 3 and the one saved before the delete looked.
			rec.waitExpunged(t, 4)
			if d.name == "mdbox" {
				if st := purgeOf(t, box); st.RecordsExpunged != 4 || st.RecordsKept != 1 {
					t.Fatalf("purge: %+v, want the folder's 4 dropped and INBOX's 1 kept", st)
				}
			}
		})
	}
}

// A save that reaches the folder while the delete holds it waits, and then
// fails: the folder is gone, and the sender is not told the message was
// kept. Its body does not stay on disk (#2838).
func TestASaveDuringTheDeleteIsRefused(t *testing.T) {
	configured := mailboxbase.WithAuto(mailboxbase.Auto{Mailboxes: map[string]mailbox.AutoMailbox{"Gone": {Auto: mailbox.AutoCreate}}})
	for _, kind := range []struct {
		name string
		opts []mailboxbase.BoxOption
	}{{"plain", nil}, {"configured", []mailboxbase.BoxOption{configured}}} {
		for _, d := range keyedDrivers {
			t.Run(kind.name+"/"+d.name, func(t *testing.T) {
				r := plainRig(t, d)
				box, o, box2, o2, rec := twoSessions(t, r, "alice@example.com", kind.opts...)
				if err := o.CreateFolder(box, "Gone", "Gone"); err != nil {
					t.Fatal(err)
				}
				fillFolder(t, box, o, "INBOX", 1)
				fillFolder(t, box, o, "Gone", 2)
				f2, err := box2.Folder("Gone", 0)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				started := false
				file.PauseDeleteHeldForTest(func(string) {
					if started {
						return
					}
					started = true
					go func() {
						body := "Subject: late\r\n\r\nlate\r\n"
						_, err := o2.Save(box2, "Gone", f2, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))})
						done <- err
					}()
					time.Sleep(300 * time.Millisecond)
				})
				t.Cleanup(func() { file.PauseDeleteHeldForTest(nil) })
				if err := o.DeleteFolder(box, nil, "Gone", "Gone"); err != nil {
					t.Fatalf("delete: %v", err)
				}
				if !started {
					t.Fatal("the seam did not run")
				}
				select {
				case err := <-done:
					if !errors.Is(err, mailbox.ErrFolderGone) {
						t.Fatalf("a save into the folder being deleted answered %v, want the folder gone", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the save never answered")
				}
				if ok, _ := box.Store().FolderExists("Gone"); ok {
					t.Fatal("the save brought the folder back")
				}
				if n := usageOf(t, o); n != 1 {
					t.Fatalf("usage %d messages, want INBOX's 1", n)
				}
				rec.waitExpunged(t, 2)
				if d.name == "mdbox" {
					if st := purgeOf(t, box); st.RecordsKept != 1 {
						t.Fatalf("purge: %+v, want only INBOX's record kept", st)
					}
				}
			})
		}
	}
}

// A folder that mail keeps reaching is refused after deleteRounds rounds,
// with the folder and what arrived last kept: the delete does not chase it
// for ever (#2838).
func TestAFolderMailKeepsReachingIsRefused(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := plainRig(t, d)
			box, o, box2, o2, rec := twoSessions(t, r, "alice@example.com")
			if err := o.CreateFolder(box, "Busy", "Busy"); err != nil {
				t.Fatal(err)
			}
			fillFolder(t, box, o, "Busy", 2)
			saves := 0
			PauseDeleteForTest(func(string) {
				saves++
				fillFolder(t, box2, o2, "Busy", 1)
			})
			t.Cleanup(func() { PauseDeleteForTest(nil) })
			err := o.DeleteFolder(box, nil, "Busy", "Busy")
			var busy *FolderBusyError
			if !errors.As(err, &busy) || !errors.Is(err, mailbox.ErrFolderNotEmpty) {
				t.Fatalf("delete of a folder mail keeps reaching: %v", err)
			}
			if saves != deleteRounds {
				t.Fatalf("%d rounds, want %d", saves, deleteRounds)
			}
			if ok, _ := box.Store().FolderExists("Busy"); !ok {
				t.Fatal("the folder went with mail in it")
			}
			if n := usageOf(t, o); n != 1 {
				t.Fatalf("usage %d messages, want the last arrival's 1", n)
			}
			// The 2 there and each round's arrival but the last.
			rec.waitExpunged(t, int64(2+deleteRounds-1))
		})
	}
}

// DeleteEmptyFolder removes a folder that holds no message, with what a
// delete does after it, and keeps one a message reached before its delete,
// that message too, answering false with no error. A box without the save
// hold is refused, never deleted unheld.
func TestDeleteEmptyFolderKeepsAFolderAMessageReached(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := plainRig(t, d)
			box, o, box2, o2, _ := twoSessions(t, r, "alice@example.com")
			for _, name := range []string{"Empty", "Reached"} {
				if err := o.CreateFolder(box, name, name); err != nil {
					t.Fatal(err)
				}
			}
			deleted, err := o.DeleteEmptyFolder(box, nil, "Empty", "Empty")
			if err != nil || !deleted {
				t.Fatalf("empty folder: deleted %v, %v", deleted, err)
			}
			if ok, _ := box.Store().FolderExists("Empty"); ok {
				t.Fatal("the empty folder is still there")
			}
			PauseDeleteForTest(func(string) { fillFolder(t, box2, o2, "Reached", 1) })
			t.Cleanup(func() { PauseDeleteForTest(nil) })
			deleted, err = o.DeleteEmptyFolder(box, nil, "Reached", "Reached")
			PauseDeleteForTest(nil)
			if err != nil || deleted {
				t.Fatalf("folder a message reached: deleted %v, %v, want kept with no error", deleted, err)
			}
			f, err := box.Folder("Reached", 0)
			if err != nil {
				t.Fatal(err)
			}
			if msgs, err := box.Messages(f.ID, mailbox.SeqSet{}); err != nil || len(msgs) != 1 {
				t.Fatalf("Reached holds %d messages (%v), want the one saved", len(msgs), err)
			}
		})
	}
	t.Run("no save hold", func(t *testing.T) {
		r := plainRig(t, keyedDrivers[0])
		box, o := r.open(t, "alice@example.com")
		if err := o.CreateFolder(box, "Unheld", "Unheld"); err != nil {
			t.Fatal(err)
		}
		deleted, err := o.DeleteEmptyFolder(noEmptyDelete{box}, nil, "Unheld", "Unheld")
		if err == nil || deleted {
			t.Fatalf("deleted %v, %v, want refused", deleted, err)
		}
		if ok, _ := box.Store().FolderExists("Unheld"); !ok {
			t.Fatal("the folder went")
		}
	})
}

// noEmptyDelete is a box that cannot delete a folder under the save hold.
type noEmptyDelete struct{ mailbox.Box }
