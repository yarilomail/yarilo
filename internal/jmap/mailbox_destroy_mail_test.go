package jmap

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Mailbox/set destroy with onDestroyRemoveEmails on mdbox: every message of
// the mailbox is removed the ordinary way first, so the store releases their
// records and the purge drops them (#2838).
func TestDestroyingAMailboxReleasesItsMdboxRecords(t *testing.T) {
	home := t.TempDir()
	info := &mailbox.UserInfo{Username: testUser, Home: home, Separator: "/"}
	locker := &testLocker{}
	store := mdbox.New().OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, file.New(file.WithLocker(locker)).OpenUser(info))
	o := mailops.New(mailops.Config{Protocol: "test", Locker: locker}, box, info)
	if err := o.CreateFolder(box, "Gone", "Gone"); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		body := fmt.Sprintf("Subject: %d\r\nMessage-ID: <d%d@x>\r\n\r\n%s\r\n", i, i, strings.Repeat("z", 300))
		if _, err := o.Save(box, "Gone", nil, mailops.SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
	}
	box.Close()

	s := New(Options{
		Trust:  ResolveTrust(false, true, []*net.IPNet{mustCIDR(t, "192.0.2.0/24")}),
		Limits: testLimits(),
		Storage: &Storage{
			Mailbox:     mdbox.New(),
			Index:       file.New(file.WithLocker(locker)),
			ResolveUser: func(string) (*mailbox.UserInfo, error) { return info, nil },
			Locker:      locker,
		},
	})
	id := mailboxIDs(t, s)["Gone"]
	out := mailboxSetCall(t, s, fmt.Sprintf(`{"accountId":%q,"destroy":[%q],"onDestroyRemoveEmails":true}`, testAccount, id))
	if d, _ := out["destroyed"].([]any); len(d) != 1 {
		t.Fatalf("destroy: %v", out)
	}
	stats, err := mdbox.New().OpenUser(info).(interface {
		Purge() (mdbox.PurgeStats, error)
	}).Purge()
	if err != nil {
		t.Fatal(err)
	}
	if stats.RecordsExpunged != 3 {
		t.Fatalf("purge after destroying a mailbox of 3: %+v", stats)
	}
}

// A mailbox that mail keeps reaching while it is destroyed is not destroyed:
// mailboxHasEmail, and it stays (#2838).
func TestDestroyingAMailboxMailKeepsReachingIsRefused(t *testing.T) {
	home := t.TempDir()
	info := &mailbox.UserInfo{Username: testUser, Home: home, Separator: "/"}
	locker := &testLocker{}
	store := mdbox.New().OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, file.New(file.WithLocker(locker)).OpenUser(info))
	t.Cleanup(box.Close)
	o := mailops.New(mailops.Config{Protocol: "test", Locker: locker}, box, info)
	if err := o.CreateFolder(box, "Busy", "Busy"); err != nil {
		t.Fatal(err)
	}
	mailops.PauseDeleteForTest(func(string) {
		body := "Subject: more\r\n\r\nmore\r\n"
		if _, err := o.Save(box, "Busy", nil, mailops.SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
			t.Errorf("save during the destroy: %v", err)
		}
	})
	t.Cleanup(func() { mailops.PauseDeleteForTest(nil) })

	s := New(Options{
		Trust:  ResolveTrust(false, true, []*net.IPNet{mustCIDR(t, "192.0.2.0/24")}),
		Limits: testLimits(),
		Storage: &Storage{
			Mailbox:     mdbox.New(),
			Index:       file.New(file.WithLocker(locker)),
			ResolveUser: func(string) (*mailbox.UserInfo, error) { return info, nil },
			Locker:      locker,
		},
	})
	id := mailboxIDs(t, s)["Busy"]
	out := mailboxSetCall(t, s, fmt.Sprintf(`{"accountId":%q,"destroy":[%q],"onDestroyRemoveEmails":true}`, testAccount, id))
	nd, _ := out["notDestroyed"].(map[string]any)
	e, _ := nd[id].(map[string]any)
	if e["type"] != "mailboxHasEmail" {
		t.Fatalf("destroy of a mailbox mail keeps reaching: %v, want notDestroyed mailboxHasEmail", out)
	}
	if ok, _ := store.FolderExists("Busy"); !ok {
		t.Fatal("the mailbox went with mail in it")
	}
}
