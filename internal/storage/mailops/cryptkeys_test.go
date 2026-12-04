package mailops

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// keyLocks counts the lock pairs the crypt key site took: acquisitions that
// succeeded, not the retries of a wait.
type keyLocks struct {
	locks.Locker
	n *atomic.Int32
}

func (k keyLocks) Lock(ctx context.Context, resource, owner string, ttl time.Duration) (locks.Lock, error) {
	l, err := k.Locker.Lock(ctx, resource, owner, ttl)
	if err == nil && locks.SiteFrom(ctx) == "test-crypt-key" {
		k.n.Add(1)
	}
	return l, err
}

// Two first saves into a keyless folder at once make one key, and both bodies
// open; a save into a folder with its key takes no lock pair of its own
// (MAILCRYPT §14.3, §14.12).
func TestTwoFirstSavesMakeOneFolderKey(t *testing.T) {
	server, _ := age.GenerateX25519Identity()
	layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})
	dial := lockstest.Server(t)
	var keyLockN atomic.Int32
	home := t.TempDir()
	info := &mailbox.UserInfo{Username: "keys@example.com", Home: home, Driver: "maildir", SessionID: "s",
		QuotaRules: []string{"*:storage=1G"}}
	session := func() (mailbox.Box, *Ops) {
		store := mailbox.Validating(maildir.New(maildir.WithCrypt(layer)), mailbox.NameRules{}).OpenUser(info)
		if err := store.Init(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		box := mailboxbase.Open(store, file.New().OpenUser(info))
		cfg := Config{Protocol: "test", Locker: keyLocks{dial(), &keyLockN}}
		return box, New(cfg, box, info)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	boxes := make([]mailbox.Box, 2)
	metas := make([]*mailbox.MessageMeta, 2)
	for i := range boxes {
		box, o := session()
		boxes[i] = box
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			body := fmt.Sprintf("Subject: %d\r\n\r\nbody %d\r\n", i, i)
			s, err := o.Save(box, "INBOX", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))})
			if err != nil {
				t.Errorf("save %d: %v", i, err)
				return
			}
			metas[i] = s.Meta
		}(i)
	}
	close(start)
	wg.Wait()

	f, err := keyfile.ReadFolder(cryptDir(t, boxes[0], "INBOX"))
	if err != nil || f == nil || len(f.Keys) != 1 {
		t.Fatalf("INBOX keys %+v (%v), want exactly one", f, err)
	}
	for i, m := range metas {
		rc, err := boxes[0].(*mailboxbase.Box).OpenMessage("INBOX", m)
		if err != nil {
			t.Fatalf("fetch %d: %v", i, err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if !strings.Contains(string(got), fmt.Sprintf("body %d", i)) {
			t.Fatalf("message %d reads %q", i, got)
		}
	}
	first := keyLockN.Load()
	if first < 1 || first > 2 {
		t.Fatalf("%d key lock requests for two first saves, want one or two", first)
	}

	box, o := session()
	body := "Subject: later\r\n\r\nlater\r\n"
	if _, err := o.Save(box, "INBOX", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if n := keyLockN.Load(); n != first {
		t.Fatalf("a save into a folder with its key took a key lock (%d → %d)", first, n)
	}
}

func cryptDir(t *testing.T, box mailbox.Box, folder string) string {
	t.Helper()
	d, ok := box.(interface{ CryptFolderDir(string) string })
	if !ok {
		t.Fatal("the box does not name its folders' key directory")
	}
	return d.CryptFolderDir(folder)
}
