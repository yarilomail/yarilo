package login

import (
	"bufio"
	"io"
	"net"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
)

// A reply that comes after a command's literal and before its line end is
// that command's: the next backend gets only what is still unanswered, and
// the client gets one reply per command (#3082).
func TestAReplyBeforeTheLineEndTakesItsCommand(t *testing.T) {
	answeredPut, answeredNoop := make(chan struct{}), make(chan struct{})
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		sieveGreet(t, c)
		// The line and the literal's bytes, not the line end after them.
		if _, err := rd.ReadString('\n'); err != nil {
			t.Errorf("PUTSCRIPT line: %v", err)
			return
		}
		if _, err := io.ReadFull(rd, make([]byte, 5)); err != nil {
			t.Errorf("PUTSCRIPT literal: %v", err)
			return
		}
		sieveAnswer(t, c, "OK\r\n")
		close(answeredPut)
		for {
			if cmd := readSieveCmd(t, rd); cmd == "NOOP\r\n" || cmd == "" {
				break
			}
		}
		sieveAnswer(t, c, "OK \"noop\"\r\n")
		close(answeredNoop)
	}
	got := make(chan string, 2)
	backend, _ := scriptedBackends(t, first, secondLeg(got, "OK \"list\"\r\n", 1))
	c := sieveLogin(t, sieveServer(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
	io.WriteString(c.conn, "PUTSCRIPT \"a\" {5+}\r\nkeep;") //nolint:errcheck
	wait(t, answeredPut, "the backend's answer to PUTSCRIPT")
	if r := c.reply(); len(r) != 1 || r[0] != "OK" {
		t.Fatalf("PUTSCRIPT: %q", r)
	}
	io.WriteString(c.conn, "\r\n") //nolint:errcheck
	c.send("NOOP")
	wait(t, answeredNoop, "the backend's answer to NOOP")
	if r := c.reply(); len(r) != 1 || r[0] != `OK "noop"` {
		t.Fatalf("NOOP: %q", r)
	}
	c.send("LISTSCRIPTS")
	if r := c.reply(); len(r) != 1 || r[0] != `OK "list"` {
		t.Errorf("LISTSCRIPTS got %q, want the new backend's reply to it", r)
	}
	select {
	case g := <-got:
		if g != "LISTSCRIPTS\r\n" {
			t.Errorf("new backend got %q first, want LISTSCRIPTS", g)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("new backend got nothing")
	}
}

func wait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s", what)
	}
}
