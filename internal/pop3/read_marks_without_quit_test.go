package pop3

import (
	"bufio"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// runWithoutQuit logs in, runs the commands, drops the connection and returns
// once the session has ended, so the row reads the store after the session.
func runWithoutQuit(t *testing.T, opts Options, cmds []string) {
	t.Helper()
	c, s := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	c.SetDeadline(deadline) //nolint:errcheck
	s.SetDeadline(deadline) //nolint:errcheck
	done := make(chan struct{})
	go func() {
		defer close(done)
		New(opts).newSession(s).serve()
	}()
	br := bufio.NewReader(c)
	if g := readline(t, br); !strings.HasPrefix(g, "+OK") {
		t.Fatalf("greeting: %q", g)
	}
	login(t, c, br, "u@x", "p")
	for _, cmd := range cmds {
		send(t, c, cmd)
		line := readline(t, br)
		if !strings.HasPrefix(line, "+OK") {
			t.Fatalf("%s: %q", cmd, line)
		}
		if strings.HasPrefix(cmd, "RETR") {
			for {
				if strings.TrimRight(readline(t, br), "\r\n") == "." {
					break
				}
			}
		}
	}
	c.Close() //nolint:errcheck
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end after the client went away")
	}
}

// A session that ends without QUIT keeps what it read and drops what it
// deleted (#3055).
func TestASessionWithoutQuitKeepsItsReadMarks(t *testing.T) {
	flagDelete := func(o *Options) { o.DeleteType = "flag"; o.DeletedFlag = `\Deleted` }
	cases := []struct {
		name   string
		opts   func(*Options)
		cmds   []string
		want   map[string]string // subject -> letters the trailer must carry
		absent map[string]string // subject -> letters it must not
	}{
		{
			name:   "a read message is marked seen",
			cmds:   []string{"RETR 1"},
			want:   map[string]string{"msg 1": "S"},
			absent: map[string]string{"msg 2": "S"},
		},
		{
			name: "a read and deleted message stays and is marked seen",
			cmds: []string{"RETR 1", "DELE 1"},
			want: map[string]string{"msg 1": "S"},
		},
		{
			name:   "with delete_type flag the deletion is not applied",
			opts:   flagDelete,
			cmds:   []string{"RETR 1", "DELE 1", "DELE 2"},
			want:   map[string]string{"msg 1": "S"},
			absent: map[string]string{"msg 1": "T", "msg 2": "ST"},
		},
		{
			name:   "pop3_no_flag_updates sets nothing",
			opts:   func(o *Options) { o.NoFlagUpdates = true },
			cmds:   []string{"RETR 1"},
			absent: map[string]string{"msg 1": "S"},
		},
		{
			name:   "RSET drops the reads before the end",
			cmds:   []string{"RETR 1", "RSET"},
			absent: map[string]string{"msg 1": "S"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			opts, cur := maildirStandN(t, c.opts, 2)
			runWithoutQuit(t, opts, c.cmds)

			trailers := trailersBySubject(t, cur)
			if len(trailers) != 2 {
				entries, _ := os.ReadDir(cur)
				t.Fatalf("cur holds %d messages after a session without QUIT, want 2: %v", len(trailers), entries)
			}
			for subject, letters := range c.want {
				for _, r := range letters {
					if !strings.ContainsRune(trailers[subject], r) {
						t.Errorf("%s trailer is %q, want %q in it", subject, trailers[subject], string(r))
					}
				}
			}
			for subject, letters := range c.absent {
				for _, r := range letters {
					if strings.ContainsRune(trailers[subject], r) {
						t.Errorf("%s trailer is %q and carries %q", subject, trailers[subject], string(r))
					}
				}
			}
		})
	}
}
