package pop3

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/autoexpunge"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The end of a POP3 session runs the personal namespace's rules, after QUIT
// was answered, on a box it opens again.
func TestAPOP3SessionsEndRunsTheFolderRules(t *testing.T) {
	root := t.TempDir()
	res := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	opts := newTestOpts(t, &mockAuth{users: map[string]string{"u@test.com": "p"}}, maildir.New(), file.New())
	opts.Resolver = res
	opts.Autoexpunge = []autoexpunge.Rule{{Name: "Junk", MaxMails: 1}}
	opts.AutoexpungeBatch = 1000

	ui, err := res.UserInfo("u@test.com", "")
	if err != nil {
		t.Fatal(err)
	}
	store := maildir.New().OpenUser(ui)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	if err := store.Create("Junk"); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, file.New().OpenUser(ui))
	f, err := box.Folder("Junk", 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		body := fmt.Sprintf("From: a@b\r\nSubject: %d\r\n\r\nx\r\n", i)
		name, vsize, guid, err := box.Save("Junk", strings.NewReader(body), 0, int64(len(body)), nil, nil, [16]byte{})
		if err != nil {
			t.Fatal(err)
		}
		if err := box.RecordSaved(f, "Junk", name, &mailbox.MessageMeta{GUID: guid, Size: uint32(len(body)), VSize: vsize}); err != nil {
			t.Fatal(err)
		}
	}
	box.Close()

	c, r := newPOP3Session(t, opts)
	login(t, c, r, "u@test.com", "p")
	send(t, c, "QUIT")
	if resp := readline(t, r); !strings.HasPrefix(resp, "+OK") {
		t.Fatalf("QUIT: want +OK, got %q", resp)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		check := mailboxbase.Open(maildir.New().OpenUser(ui), file.New().OpenUser(ui))
		jf, err := check.Folder("Junk", 0)
		n := uint32(0)
		if err == nil {
			n = jf.Messages
		}
		check.Close()
		if n == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Junk holds %d after the session ended, want 1 (%v)", n, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
