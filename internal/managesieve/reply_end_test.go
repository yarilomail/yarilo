package managesieve

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// markConn stands for the multiplexed stream: a frame is a marker line in
// the data, so a test sees exactly where it falls between reply lines.
type markConn struct{ c net.Conn }

func (m markConn) Control(msg string) error {
	_, err := fmt.Fprintf(m.c, "<%s>\r\n", msg)
	return err
}

func (m markConn) WriteControl(p []byte, msgs ...string) error {
	b := append([]byte(nil), p...)
	for _, msg := range msgs {
		b = fmt.Appendf(b, "<%s>\r\n", msg)
	}
	_, err := m.c.Write(b)
	return err
}

// writesConn keeps each write, so a test sees what one write carried.
type writesConn struct {
	net.Conn
	mu     sync.Mutex
	writes []string
}

func (w *writesConn) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes = append(w.writes, string(p))
	w.mu.Unlock()
	return w.Conn.Write(p)
}

// Each reply ends with one DONE frame after its last line, the greeting
// included; the OK before a synchronizing literal's body is not a reply end
// (docs-internal#652 §3). The last line and DONE go in one write (#3078).
func TestEachReplyEndsWithOneDoneFrame(t *testing.T) {
	client, pipe := net.Pipe()
	server := &writesConn{Conn: pipe}
	sess := &session{conn: server, r: bufio.NewReader(server), username: "u1@example.com",
		homeDir: t.TempDir(), store: newTestStore(), maxSize: 65536, maxLine: 65536}
	sess.useMux(markConn{server})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go sess.serve(ctx)
	defer client.Close()
	rd := bufio.NewReader(client)
	client.SetDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck

	// untilDone reads the lines of one reply and its DONE.
	untilDone := func() []string {
		t.Helper()
		var lines []string
		for {
			l, err := rd.ReadString('\n')
			if err != nil {
				t.Fatalf("read after %q: %v", lines, err)
			}
			l = strings.TrimRight(l, "\r\n")
			if l == "<DONE>" {
				return lines
			}
			if strings.HasPrefix(l, "<") {
				t.Fatalf("frame %q inside a reply, after %q", l, lines)
			}
			lines = append(lines, l)
		}
	}
	last := func(lines []string) string { return lines[len(lines)-1] }

	if g := untilDone(); !strings.HasPrefix(last(g), "OK") || len(g) < 2 {
		t.Fatalf("greeting %q, want capability lines and OK, then DONE", g)
	}
	script := "keep;\r\n"
	fmt.Fprintf(client, "PUTSCRIPT \"a\" {%d}\r\n", len(script)) //nolint:errcheck
	if l, err := rd.ReadString('\n'); err != nil || strings.TrimRight(l, "\r\n") != "OK" {
		t.Fatalf("continuation %q, %v; want OK with no frame before it", l, err)
	}
	fmt.Fprint(client, script+"\r\n") //nolint:errcheck
	if r := untilDone(); len(r) != 1 || !strings.HasPrefix(r[0], "OK") {
		t.Fatalf("PUTSCRIPT reply %q, want one OK, then DONE", r)
	}
	for _, tc := range []struct{ cmd, want string }{
		{"LISTSCRIPTS", "OK"},
		{`GETSCRIPT "missing"`, "NO"},
		{"NOOP", "OK"},
		{"LOGOUT", "BYE"},
	} {
		fmt.Fprint(client, tc.cmd+"\r\n") //nolint:errcheck
		if r := untilDone(); !strings.HasPrefix(last(r), tc.want) {
			t.Errorf("%s: reply %q, want it to end with %s, then DONE", tc.cmd, r, tc.want)
		}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	dones := 0
	for _, w := range server.writes {
		if strings.Contains(w, "<DONE>") {
			dones++
			if !strings.HasSuffix(w, "\r\n<DONE>\r\n") || w == "<DONE>\r\n" {
				t.Errorf("a write %q: want the reply's last line and DONE in it", w)
			}
		}
	}
	if dones != 6 {
		t.Errorf("%d writes carried DONE, want 6", dones)
	}
}
