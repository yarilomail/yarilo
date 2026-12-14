package pop3

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// After QUIT the server closes the connection at once, in both states: a
// client that waits for the close is not left waiting.
func TestQUITClosesTheConnection(t *testing.T) {
	for _, loggedIn := range []bool{false, true} {
		name := map[bool]string{false: "authorization state", true: "transaction state"}[loggedIn]
		t.Run(name, func(t *testing.T) {
			opts := newTestOpts(t, &mockAuth{users: map[string]string{"u": "p"}}, &mockMailbox{}, &mockIndex{})
			c, r := newPOP3Session(t, opts)
			if loggedIn {
				login(t, c, r, "u", "p")
			}
			send(t, c, "QUIT")
			if resp := readline(t, r); !strings.HasPrefix(resp, "+OK") {
				t.Fatalf("QUIT: want +OK, got %q", resp)
			}
			c.SetReadDeadline(time.Now().Add(time.Second)) //nolint:errcheck
			if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
				t.Fatalf("after QUIT the connection is still open a second later: %v", err)
			}
		})
	}
}
