package jmap

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/file" // the file driver
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The first JMAP request of a new user finds the welcome message; the next
// request finds still one.
func TestTheFirstJMAPRequestFindsTheWelcomeMessage(t *testing.T) {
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
	info := &mailbox.UserInfo{Username: testUser, Home: t.TempDir(), Separator: "/"}
	s := &Storage{
		Mailbox: maildir.New(), Index: file.New(file.WithLocker(locker)),
		ResolveUser: func(string) (*mailbox.UserInfo, error) { c := *info; return &c, nil },
		Locker:      locker, Welcome: w,
	}
	for i := range 2 {
		h, err := s.open(testUser, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		f, err := h.mbox.Folder("INBOX", 0)
		if err != nil {
			t.Fatal(err)
		}
		if f.Messages != 1 {
			t.Errorf("request %d: %d messages, want 1", i+1, f.Messages)
		}
		h.close()
	}
}
