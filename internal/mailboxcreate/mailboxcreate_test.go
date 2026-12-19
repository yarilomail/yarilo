package mailboxcreate_test

import (
	"errors"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailboxcreate"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func target(t *testing.T, limit int64) (mailboxcreate.Target, *[]string) {
	t.Helper()
	info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir()}
	store := maildir.New().OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	idx := file.New().OpenUser(info)
	t.Cleanup(func() { _ = idx.Close() })
	var subscribed []string
	return mailboxcreate.Target{Store: store, Box: mailboxbase.Open(store, idx), Limit: limit,
		Subscribe: func(rel string) error { subscribed = append(subscribed, rel); return nil }}, &subscribed
}

var boxes = map[string]mailbox.AutoMailbox{
	"Trash": {Auto: mailbox.AutoSubscribe},
	"Old":   {Auto: mailbox.AutoNo},
}

// OneErr makes a configured mailbox and subscribes it for subscribe; one not
// configured, or configured off, is not made and is no error; the mailbox
// count limit is answered as ErrLimit.
func TestOneErr(t *testing.T) {
	tg, subscribed := target(t, 0)
	if made, err := mailboxcreate.OneErr(tg, boxes, "Trash"); !made || err != nil {
		t.Fatalf("Trash: made %v, %v", made, err)
	}
	if ok, _ := tg.Store.FolderExists("Trash"); !ok || len(*subscribed) != 1 {
		t.Errorf("Trash there %v, subscribed %v", ok, *subscribed)
	}
	if made, err := mailboxcreate.OneErr(tg, boxes, "Trash"); made || err != nil {
		t.Errorf("Trash again: made %v, %v, want nothing to do", made, err)
	}
	for _, name := range []string{"Old", "Elsewhere"} {
		if made, err := mailboxcreate.OneErr(tg, boxes, name); made || err != nil {
			t.Errorf("%s: made %v, %v, want not made and no error", name, made, err)
		}
	}

	full, _ := target(t, 1)
	if err := full.Store.Create("INBOX"); err != nil {
		t.Fatal(err)
	}
	if made, err := mailboxcreate.OneErr(full, boxes, "Trash"); made || !errors.Is(err, mailboxcreate.ErrLimit) {
		t.Errorf("at the limit: made %v, %v, want ErrLimit", made, err)
	}
	if !mailboxcreate.One(tg, map[string]mailbox.AutoMailbox{"Sent": {Auto: mailbox.AutoCreate}}, "Sent") {
		t.Error("One did not make a configured mailbox")
	}
}
