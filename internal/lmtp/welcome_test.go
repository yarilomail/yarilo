package lmtp

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/file" // the file driver
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The first delivery to a new mailbox lands after its welcome message: the
// welcome is UID 1, the delivery UID 2, and a second delivery sends no second
// welcome.
func TestTheFirstDeliveryFollowsTheWelcome(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "default.eml"), []byte("Subject: Welcome %u\n\nHello.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	md, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": "%h/yarilo-metadata.json"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	locker := lockstest.Server(t)()
	w, err := welcome.New(config.WelcomeConfig{MessageFile: filepath.Join(dir, "%d.eml"), LockTTL: 30, LockWait: 35}, md, locker)
	if err != nil {
		t.Fatal(err)
	}
	resolver := &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n", DefaultQuotaRules: []string{"*:storage=10G"}}
	info, err := resolver.UserInfo("new@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	info.Driver = "maildir"
	opts := testOpts(Options{Mailbox: maildir.New(), Index: fileindex.New(), Resolver: resolver, Locker: locker, Welcome: w})
	for i := range 2 {
		s := &session{opts: opts, from: "s@x", rcpts: []string{info.Username},
			rcptUserInfo: map[string]*mailbox.UserInfo{info.Username: info}}
		sink := &statusSink{}
		raw := "Subject: delivery " + string(rune('A'+i)) + "\r\n\r\nbody\r\n"
		if err := s.LMTPData(strings.NewReader(raw), sink); err != nil || sink.errs[info.Username] != nil {
			t.Fatalf("deliver %d: %v %v", i, err, sink.errs[info.Username])
		}
	}
	box := opts.Mailbox.OpenUser(info)
	defer box.Close() //nolint:errcheck
	idx := opts.Index.OpenUser(info)
	defer idx.Close() //nolint:errcheck
	mbox := mailboxbase.Open(box, idx)
	f, err := mbox.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := mbox.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Subject: Welcome new@example.com", "Subject: delivery A", "Subject: delivery B"}
	if len(msgs) != len(want) {
		t.Fatalf("%d messages, want %d", len(msgs), len(want))
	}
	for i, m := range msgs {
		r, err := mbox.OpenMessage("INBOX", m)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r)
		r.Close() //nolint:errcheck
		if m.UID != uint32(i+1) || !strings.Contains(string(b), want[i]) {
			t.Errorf("UID %d: %q..., want UID %d with %q", m.UID, firstLine(string(b), want[i]), i+1, want[i])
		}
	}
}

func firstLine(s, near string) string {
	if i := strings.Index(s, "Subject:"); i >= 0 {
		s = s[i:]
	}
	if i := strings.IndexByte(s, '\r'); i >= 0 {
		return s[:i]
	}
	return s
}
