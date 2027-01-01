package login

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
)

// nextBackend answers the resume: it keeps the preamble, reads the commands
// it expects in order, answers each, then drains.
func nextBackend(pres chan<- loginproto.Preamble, cmds ...string) legScript {
	return func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		pres <- pre
		greetResumable(t, c)
		for _, want := range cmds {
			l := readCmd(t, rd)
			if l != want {
				t.Errorf("next backend got %q, want %q", l, want)
			}
			tag, _, _ := strings.Cut(l, " ")
			legAnswer(t, c, tag, "done")
		}
		io.Copy(io.Discard, rd) //nolint:errcheck
	}
}

// A SELECT or EXAMINE in flight at the break gets NO [UNAVAILABLE]; a failed
// SELECT leaves no folder selected (RFC 9051 §6.3.2), so the next backend is
// not given the folder of the one before.
func TestASelectInFlightLeavesNoFolderSelected(t *testing.T) {
	for _, cmd := range []string{"s2 SELECT Other", "s2 EXAMINE Other"} {
		t.Run(cmd, func(t *testing.T) {
			auth := &resumeAuth{ticket: "tkt1"}
			pres := make(chan loginproto.Preamble, 1)
			backend, _ := scriptedBackends(t, selectThenBreak(nil), nextBackend(pres, "n2 NOOP"))
			c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
			c.send(cmd)
			if r := c.readReply("s2"); !strings.HasPrefix(r, "s2 NO [UNAVAILABLE]") {
				t.Fatalf("%s in flight answered %q", cmd, r)
			}
			c.send("n2 NOOP")
			if r := c.readReply("n2"); r != "n2 OK done\r\n" {
				t.Fatalf("next command answered %q", r)
			}
			snap, err := loginproto.DecodeSnapshot((<-pres).Resume)
			if err != nil || snap.Selected != "" {
				t.Fatalf("the next backend got a snapshot with %q selected (%v), want none", snap.Selected, err)
			}
		})
	}
}

// A pipeline in flight at the break is answered in the client's order: the
// replayable commands by the next backend, the others NO [UNAVAILABLE] from
// the pod, each at its place.
func TestAPipelineInFlightIsAnsweredInOrder(t *testing.T) {
	auth := &resumeAuth{ticket: "tkt1"}
	pres := make(chan loginproto.Preamble, 1)
	backendA := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		selectThenBreak(nil)(t, pre, c, rd) // reads f1
		readCmd(t, rd)                      // w1
		readCmd(t, rd)                      // q1, then the leg breaks
	}
	backend, _ := scriptedBackends(t, backendA, nextBackend(pres, "f1 FETCH 1 (UID)", "q1 SEARCH ALL"))
	c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
	c.send("f1 FETCH 1 (UID)\r\nw1 STORE 1 +FLAGS (\\Seen)\r\nq1 SEARCH ALL")
	var got []string
	for range 3 {
		l := c.readLine()
		got = append(got, l)
	}
	if !strings.HasPrefix(got[0], "f1 OK") || !strings.HasPrefix(got[1], "w1 NO [UNAVAILABLE]") || !strings.HasPrefix(got[2], "q1 OK") {
		t.Fatalf("replies %q, want f1 OK, w1 NO [UNAVAILABLE], q1 OK in that order", got)
	}
}

// goneConn is a backend leg whose node went with no FIN: once gone, a read
// ends with the kernel's ETIMEDOUT, as after TCP_USER_TIMEOUT.
type goneConn struct {
	net.Conn
	gone atomic.Bool
}

func (g *goneConn) Read(p []byte) (int, error) {
	n, err := g.Conn.Read(p)
	if g.gone.Load() {
		return 0, &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ETIMEDOUT)}
	}
	return n, err
}

func (g *goneConn) SetReadDeadline(t time.Time) error {
	if g.gone.Load() {
		return nil
	}
	return g.Conn.SetReadDeadline(t)
}

// A command written to a node gone with no FIN: the read of the leg ends with
// ETIMEDOUT, which is a break and not the pod's own read deadline, and the
// session resumes on the next backend with the command sent again.
func TestALegTheKernelTimedOutIsResumed(t *testing.T) {
	auth := &resumeAuth{ticket: "tkt1"}
	pres := make(chan loginproto.Preamble, 1)
	read := make(chan struct{})
	var first atomic.Pointer[goneConn]
	real := dialBackendFn
	t.Cleanup(func() { dialBackendFn = real })
	dialBackendFn = func(addr string, tlsCfg *tls.Config, deadline time.Time, ut time.Duration) (net.Conn, error) {
		c, err := real(addr, tlsCfg, deadline, ut)
		if err != nil {
			return nil, err
		}
		g := &goneConn{Conn: c}
		first.CompareAndSwap(nil, g)
		return g, nil
	}
	backendA := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		greetResumable(t, c)
		readCmd(t, rd)
		ctl(t, c, loginproto.ControlView)
		data(t, c, "* 3 EXISTS\r\n")
		data(t, c, "s1 OK [READ-WRITE] SELECT completed\r\n")
		ctl(t, c, snapFrame(testSnap))
		ctl(t, c, loginproto.ControlTagged+" s1")
		readCmd(t, rd) // n1, and the node goes silent with the leg open
		close(read)
		io.Copy(io.Discard, rd) //nolint:errcheck
	}
	backend, conns := scriptedBackends(t, backendA, nextBackend(pres, "n1 NOOP"))
	c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
	c.send("n1 NOOP")
	<-read
	g := first.Load()
	g.gone.Store(true)
	g.Conn.SetReadDeadline(time.Now()) //nolint:errcheck // wakes the read the node no longer answers
	if r := c.readReply("n1"); r != "n1 OK done\r\n" {
		t.Fatalf("after the node went the client read %q", r)
	}
	<-pres
	if conns.Load() != 2 {
		t.Fatalf("%d legs, want the resume on a second", conns.Load())
	}
}

// COMPRESS is the pod's: across a resume the client's stream stays one
// deflate stream, and the new backend is not asked to compress.
func TestACompressedSessionStaysCompressedAcrossAResume(t *testing.T) {
	auth := &resumeAuth{ticket: "tkt1"}
	pres := make(chan loginproto.Preamble, 1)
	backendA := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		greetResumable(t, c)
		if l := readCmd(t, rd); l != "z1 COMPRESS DEFLATE" {
			t.Errorf("backend A got %q, want COMPRESS", l)
		}
		ctl(t, c, loginproto.ControlCompress+" z1")
		if l := readCmd(t, rd); l != "s1 SELECT INBOX" {
			t.Errorf("backend A got %q", l)
		}
		ctl(t, c, loginproto.ControlView)
		data(t, c, "* 3 EXISTS\r\n")
		data(t, c, "s1 OK [READ-WRITE] SELECT completed\r\n")
		ctl(t, c, snapFrame(testSnap))
		ctl(t, c, loginproto.ControlTagged+" s1")
		readCmd(t, rd) // n1, then the leg breaks
	}
	backend, _ := scriptedBackends(t, backendA, nextBackend(pres, "n1 NOOP", "n2 NOOP"))
	srv := resumeServer(t, backend, auth.start(t), 2*time.Second)
	srv.opts.CompressDeflate = true
	c := loginSession(t, srv)
	if l := c.compress("z1"); !strings.HasPrefix(l, "z1 OK") {
		t.Fatalf("COMPRESS answered %q", l)
	}
	c.send("s1 SELECT INBOX")
	if r := c.readReply("s1"); !strings.Contains(r, "s1 OK") {
		t.Fatalf("SELECT: %q", r)
	}
	c.send("n1 NOOP")
	if r := c.readReply("n1"); r != "n1 OK done\r\n" {
		t.Fatalf("after the break the compressed stream read %q", r)
	}
	c.send("n2 NOOP")
	if r := c.readReply("n2"); r != "n2 OK done\r\n" {
		t.Fatalf("the command after the resume read %q", r)
	}
	<-pres
}

// A SELECT behind another command in flight: the command before it needs the
// folder and the client has none after the SELECT, so no next backend can
// stand for both and the session ends with refused.
func TestASelectBehindACommandInFlightIsNotResumed(t *testing.T) {
	auth := &resumeAuth{ticket: "tkt1"}
	backendA := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		selectThenBreak(nil)(t, pre, c, rd) // reads f1
		readCmd(t, rd)                      // s2, then the leg breaks
	}
	backend, _ := scriptedBackends(t, backendA, func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		t.Error("a second leg was opened")
	})
	before := dropped(dropRefused)
	c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
	c.send("f1 FETCH 1 (UID)\r\ns2 SELECT Other")
	rest, _ := io.ReadAll(c.rd)
	if !strings.Contains(string(rest), "* BYE [UNAVAILABLE]") {
		t.Fatalf("client read %q, want BYE", rest)
	}
	if got := dropped(dropRefused); got != before+1 {
		t.Fatalf("dropped{refused} %v → %v", before, got)
	}
}

// A refusal behind a FETCH continued from the middle of its literal goes out
// after the FETCH's tagged line, never inside its body.
func TestARefusalBehindAContinuedFetchWaitsForItsEnd(t *testing.T) {
	auth := &resumeAuth{ticket: "tkt1"}
	head := "* 2 FETCH (UID 7 BODY[] {10}\r\nhello"
	backendA := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		selectThenBreak(nil)(t, pre, c, rd) // reads f1
		readCmd(t, rd)                      // w1
		ctl(t, c, loginproto.ControlFetchMsg+" 7")
		data(t, c, head) // then the leg breaks in the literal
	}
	backendB := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		if pre.Cont == nil || pre.Cont.UID != 7 {
			t.Errorf("CONT %+v", pre.Cont)
		}
		greetResumable(t, c)
		data(t, c, "world)\r\n")
		legAnswer(t, c, "f1", "FETCH completed")
		io.Copy(io.Discard, rd) //nolint:errcheck
	}
	backend, _ := scriptedBackends(t, backendA, backendB)
	c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
	c.send("f1 FETCH 2 (UID BODY.PEEK[])\r\nw1 STORE 1 +FLAGS (\\Seen)")
	got := c.readReply("w1")
	want := head + "world)\r\nf1 OK FETCH completed\r\nw1 NO [UNAVAILABLE] Server restarted, command not completed\r\n"
	if got != want {
		t.Fatalf("client read\n%q\nwant\n%q", got, want)
	}
}
