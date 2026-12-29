package managesieve

import (
	"testing"
	"time"
)

// A command whose last argument is a literal is answered only after its line
// end: the pipe has no buffer, so a reply written before the CRLF is read
// blocks the client's write of it until the deadline (#3082).
func TestALastLiteralIsAnsweredAfterItsLineEnd(t *testing.T) {
	for _, tc := range []struct {
		name, setup, cmd string
	}{
		{"PUTSCRIPT", "", "PUTSCRIPT \"a\" {5+}\r\nkeep;"},
		{"CHECKSCRIPT", "", "CHECKSCRIPT {5+}\r\nkeep;"},
		{"GETSCRIPT", "PUTSCRIPT \"a\" {5+}\r\nkeep;\r\n", "GETSCRIPT {1+}\r\na"},
		{"DELETESCRIPT", "PUTSCRIPT \"a\" {5+}\r\nkeep;\r\n", "DELETESCRIPT {1+}\r\na"},
		{"SETACTIVE", "PUTSCRIPT \"a\" {5+}\r\nkeep;\r\n", "SETACTIVE {1+}\r\na"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := runSession(t, newTestStore(), t.TempDir())
			if tc.setup != "" {
				c.send(tc.setup)
				if lines, ok := c.readUntilResult(); !ok {
					t.Fatalf("setup: %q", lines)
				}
			}
			c.send(tc.cmd)
			c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second)) //nolint:errcheck
			if _, err := c.conn.Write([]byte("\r\n")); err != nil {
				t.Fatalf("the line end was not read: the server answered before it (%v)", err)
			}
			c.conn.SetWriteDeadline(time.Time{}) //nolint:errcheck
			if lines, ok := c.readUntilResult(); !ok {
				t.Fatalf("%s: %q", tc.name, lines)
			}
			c.send("NOOP \"after\"\r\n")
			if lines, ok := c.readUntilResult(); !ok || lines[len(lines)-1] != `OK "after"` {
				t.Fatalf("NOOP got %q, want its own reply", lines)
			}
		})
	}
}
