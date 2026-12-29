package pop3

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// pop3_max_bad_commands ends the session at its own count, not at a fixed one.
func TestTheBadCommandLimitIsTheSetting(t *testing.T) {
	for _, limit := range []int{3, 5} {
		opts := newTestOpts(t, &mockAuth{}, &mockMailbox{}, &mockIndex{})
		opts.MaxBadCommands = limit
		c, r := newPOP3Session(t, opts)
		for i := 1; i <= limit; i++ {
			send(t, c, "XYZZY")
			if got := readline(t, r); !strings.HasPrefix(got, "-ERR unknown command") {
				t.Fatalf("limit %d, bad command %d: %q", limit, i, got)
			}
		}
		// The limit's reply follows the last bad command's.
		if got := readline(t, r); !strings.Contains(got, "too many errors") {
			t.Errorf("limit %d: after the last bad command %q, want too many errors", limit, got)
		}
	}
}

// A session lock is stale once it is older than pop3_idle_timeout: a lock of
// two hours is taken over under a one-hour timeout and refuses the login under
// a three-hour one.
func TestAStaleSessionLockFollowsTheIdleTimeout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		idle  time.Duration
		login string
	}{
		{"older than the timeout", time.Hour, "+OK"},
		{"younger than the timeout", 3 * time.Hour, "-ERR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			opts := Options{
				AuthRelay:   authtest.RelayTo(t, &mockAuth{users: map[string]string{"u": "p"}}),
				Mailbox:     &mockMailbox{},
				Index:       &mockIndex{},
				Resolver:    &mailbox.Resolver{Root: home},
				LockSession: true,
				IdleTimeout: tc.idle, MaxBadCommands: testMaxBadCommands,
			}
			c, r := newPOP3Session(t, opts)
			login(t, c, r, "u", "p")
			lock := ""
			filepath.WalkDir(home, func(p string, d fs.DirEntry, _ error) error { //nolint:errcheck
				if d != nil && d.Name() == "yarilo-pop3-session.lock" {
					lock = p
				}
				return nil
			})
			send(t, c, "QUIT")
			readline(t, r)
			if lock == "" {
				t.Fatal("the session took no lock")
			}
			if err := os.WriteFile(lock, []byte("1 other-session\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-2 * time.Hour)
			if err := os.Chtimes(lock, old, old); err != nil {
				t.Fatal(err)
			}
			c2, r2 := newPOP3Session(t, opts)
			send(t, c2, "USER u")
			readline(t, r2)
			send(t, c2, "PASS p")
			if got := readline(t, r2); !strings.HasPrefix(got, tc.login) {
				t.Errorf("PASS: %q, want %s", got, tc.login)
			}
		})
	}
}
