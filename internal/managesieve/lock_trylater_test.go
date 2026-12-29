package managesieve

import (
	"context"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// A write while another session holds the user's scripts lock waits for it;
// held past sieve_scripts_lock_wait, the client gets NO (TRYLATER), not a
// server error (#3081).
func TestAScriptWriteOnAHeldLockWaitsThenSaysTryLater(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release time.Duration // 0: held to the test's end
		cmd     string
		want    string
	}{
		{"PUTSCRIPT, released in the wait", 300 * time.Millisecond, "PUTSCRIPT \"b\" {5+}\r\nkeep;\r\n", "OK"},
		{"PUTSCRIPT, held past the wait", 0, "PUTSCRIPT \"b\" {5+}\r\nkeep;\r\n", "NO (TRYLATER)"},
		{"SETACTIVE, held past the wait", 0, "SETACTIVE \"a\"\r\n", "NO (TRYLATER)"},
		{"RENAMESCRIPT, held past the wait", 0, "RENAMESCRIPT \"a\" \"c\"\r\n", "NO (TRYLATER)"},
		{"DELETESCRIPT, held past the wait", 0, "DELETESCRIPT \"a\"\r\n", "NO (TRYLATER)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lt := locktimes.Defaults()
			lt.SieveScriptsWait = time.Second
			locktimes.Set(lt)
			t.Cleanup(func() { locktimes.Set(locktimes.Defaults()) })
			dial := lockstest.Server(t)
			home := t.TempDir()
			store := &sieve.FsScriptStore{DefaultName: sieve.FallbackDefaultName, Locker: dial()}
			c := runSession(t, store, home)
			c.send("PUTSCRIPT \"a\" {5+}\r\nkeep;\r\n")
			if lines, ok := c.readUntilResult(); !ok {
				t.Fatalf("setup: %q", lines)
			}
			other := dial()
			held, done := make(chan struct{}), make(chan struct{})
			go func() {
				_ = locks.WithLock(locks.WithSite(context.Background(), "test-other-session"), other, "sieve-scripts:"+home, locks.Owner("u1@example.com", locks.NewID()),
					lt.SieveScriptsTTL, locktimes.Renew(lt.SieveScriptsTTL), func(context.Context) error {
						close(held)
						if tc.release > 0 {
							<-time.After(tc.release)
							return nil
						}
						<-done
						return nil
					})
			}()
			<-held
			defer close(done)
			c.send(tc.cmd)
			lines, _ := c.readUntilResult()
			if got := lines[len(lines)-1]; len(got) < len(tc.want) || got[:len(tc.want)] != tc.want {
				t.Errorf("%s: %q, want %s", tc.name, got, tc.want)
			}
		})
	}
}
