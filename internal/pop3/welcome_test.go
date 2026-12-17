package pop3

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/file" // the file driver
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
)

// The first POP3 login of a new user finds the welcome message; the next
// login finds still one.
func TestTheFirstPOP3LoginFindsTheWelcomeMessage(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "default.eml"), []byte("Subject: Welcome %u\n\nHello.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	md, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": "%h/yarilo-metadata.json"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	w, err := welcome.New(config.WelcomeConfig{MessageFile: filepath.Join(dir, "%d.eml"), LockTTL: 30, LockWait: 35}, md, lockstest.Server(t)())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		o := newTestOpts(t, &mockAuth{users: map[string]string{"u@x": "p"}, home: home}, maildir.New(), fileindex.New())
		o.Welcome = w
		c, r := newPOP3Session(t, o)
		login(t, c, r, "u@x", "p")
		send(t, c, "STAT")
		if got := readline(t, r); !strings.HasPrefix(got, "+OK 1 ") {
			t.Errorf("login %d: STAT %q, want one message", i+1, got)
		}
		send(t, c, "TOP 1 0")
		if top := readline(t, r); strings.HasPrefix(top, "+OK") {
			if h := strings.Join(readUntilDot(t, r), "|"); !strings.Contains(h, "Subject: Welcome u@x") {
				t.Errorf("login %d: message 1 is not the welcome: %s", i+1, h)
			}
		}
		send(t, c, "QUIT")
		readline(t, r)
	}
}
