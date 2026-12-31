package login

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	yauth "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

func pop3Server(t *testing.T, backend, auth string, survival bool) *Server {
	t.Helper()
	srv := &Server{
		opts: testOpts(Options{
			Protocol:            ProtocolPOP3,
			AuthAddr:            auth,
			AuthClient:          yauth.OptionsFrom(config.Defaults().AuthClient),
			BackendAddr:         backend,
			SessionSurvival:     survival,
			BackendResumeWindow: 2 * time.Second,
			ResumePace:          50 * time.Millisecond,
			ResumeHeldCommands:  4,
		}),
		sessions: make(map[string][]*liveSession),
	}
	shutdownAtEnd(t, srv)
	return srv
}

type pop3Client struct {
	t    *testing.T
	conn net.Conn
	rd   *bufio.Reader
}

// pop3Login logs alice in and returns the client after the PASS reply.
func pop3Login(t *testing.T, s *Server) *pop3Client {
	t.Helper()
	srv, cli := pipePair(t)
	startSession(t, s, srv)
	cli.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
	c := &pop3Client{t: t, conn: cli, rd: bufio.NewReader(cli)}
	c.line()
	c.send("USER alice")
	c.line()
	c.send("PASS secret")
	if l := c.line(); !strings.HasPrefix(l, "+OK") {
		t.Fatalf("login: %q", l)
	}
	return c
}

func (c *pop3Client) send(s string) { io.WriteString(c.conn, s+"\r\n") } //nolint:errcheck

func (c *pop3Client) line() string {
	c.t.Helper()
	l, err := c.rd.ReadString('\n')
	if err != nil {
		c.t.Fatalf("client read: %v (got %q)", err, l)
	}
	return l
}

// multi reads a multi-line reply up to its "." line.
func (c *pop3Client) multi() string {
	c.t.Helper()
	var b strings.Builder
	for {
		l := c.line()
		b.WriteString(l)
		if l == ".\r\n" || strings.HasPrefix(l, "-ERR") {
			return b.String()
		}
	}
}

// rest is what the client reads until the login pod closes its leg.
func (c *pop3Client) rest() string {
	b, _ := io.ReadAll(c.rd)
	return string(b)
}

// pop3Greet is a backend's start: RESUME-OK, the listing unless resumed,
// the greeting and DONE.
func pop3Greet(t *testing.T, pre loginproto.Preamble, c net.Conn, uids ...uint32) {
	ctl(t, c, fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion))
	if len(pre.Resume) == 0 {
		ctl(t, c, loginproto.ControlSnap+" "+base64.StdEncoding.EncodeToString(loginproto.NewPOP3Snapshot(9, uids).Encode()))
	}
	data(t, c, "+OK yarilo POP3 server ready\r\n")
	ctl(t, c, loginproto.ControlDone)
}

// pop3Answer is a reply with its marks before it and DONE after it.
func pop3Answer(t *testing.T, c net.Conn, reply string, marks ...string) {
	for _, m := range marks {
		ctl(t, c, loginproto.ControlMark+" "+m)
	}
	data(t, c, reply)
	ctl(t, c, loginproto.ControlDone)
}

// resumedLeg checks the resume preamble with check, greets, and answers the
// next command line with reply, then reads to the end.
func resumedLeg(got chan<- string, check func(t *testing.T, pre loginproto.Preamble), reply string) legScript {
	return func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		if len(pre.Resume) == 0 || !pre.Snap || !pre.Mux {
			t.Errorf("second preamble %v: want a resume", pre)
		}
		if check != nil {
			check(t, pre)
		}
		pop3Greet(t, pre, c)
		l := readCmd(t, rd)
		got <- l
		pop3Answer(t, c, reply)
		io.Copy(io.Discard, rd) //nolint:errcheck
	}
}

func snapOfPreamble(t *testing.T, pre loginproto.Preamble) *loginproto.POP3Snapshot {
	t.Helper()
	s, err := loginproto.DecodePOP3Snapshot(pre.Resume)
	if err != nil {
		t.Fatalf("resume snapshot: %v", err)
	}
	return s
}

func pop3Resumed() float64 { return testutil.ToFloat64(sessionsResumed.WithLabelValues("pop3")) }

func pop3Dropped(reason string) float64 {
	return testutil.ToFloat64(sessionsDropped.WithLabelValues("pop3", reason))
}

// Between commands, after DELE 2 and RETR 3: the session goes on on the next
// backend with the listing and both marks, and the next command goes there.
func TestAPOP3SessionMovesWithItsMarks(t *testing.T) {
	got := make(chan string, 1)
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		if !pre.Mux || !pre.Snap || len(pre.Resume) != 0 {
			t.Errorf("first preamble %v: want MUX and SNAP", pre)
		}
		pop3Greet(t, pre, c, 4, 5, 6)
		readCmd(t, rd)
		pop3Answer(t, c, "+OK message 2 deleted\r\n", "del 2")
		readCmd(t, rd)
		pop3Answer(t, c, "+OK 3 octets\r\nabc\r\n.\r\n", "seen 3", "last 3")
	}
	check := func(t *testing.T, pre loginproto.Preamble) {
		s := snapOfPreamble(t, pre)
		if fmt.Sprint(s.UIDs, s.Deleted, s.Seen, s.Last) != "[4 5 6] [false true false] [false false true] 3" {
			t.Errorf("resume snapshot %v %v %v %d", s.UIDs, s.Deleted, s.Seen, s.Last)
		}
	}
	backend, conns := scriptedBackends(t, first, resumedLeg(got, check, "+OK 2 10\r\n"))
	before := pop3Resumed()
	c := pop3Login(t, pop3Server(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
	c.send("DELE 2")
	c.line()
	c.send("RETR 3")
	c.multi()
	c.send("STAT")
	if l := c.line(); l != "+OK 2 10\r\n" {
		t.Fatalf("STAT after the move: %q", l)
	}
	if g := <-got; g != "STAT" {
		t.Errorf("the next backend got %q first, want STAT", g)
	}
	if conns.Load() != 2 || pop3Resumed()-before != 1 {
		t.Fatalf("%d legs, %v resumed", conns.Load(), pop3Resumed()-before)
	}
}

// A command in flight at the break is sent again, and its marks are not in
// the snapshot: the old backend's MARK came, its reply did not, so the next
// backend sets the mark once and answers the client.
func TestAPOP3CommandInFlightIsSentAgain(t *testing.T) {
	for _, tc := range []struct {
		cmd, mark, reply string
	}{
		{"DELE 1", "del 1", "+OK message 1 deleted\r\n"},
		{"RSET", "rset", "+OK maildrop has 2 messages\r\n"},
		{"QUIT", "", "+OK yarilo signing off\r\n"},
		{"UIDL 2", "", "+OK 2 b\r\n"},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			got := make(chan string, 1)
			first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				pop3Greet(t, pre, c, 1, 2)
				readCmd(t, rd)
				pop3Answer(t, c, "+OK message 2 deleted\r\n", "del 2")
				readCmd(t, rd)
				if tc.mark != "" {
					ctl(t, c, loginproto.ControlMark+" "+tc.mark)
				}
			}
			check := func(t *testing.T, pre loginproto.Preamble) {
				if s := snapOfPreamble(t, pre); fmt.Sprint(s.Deleted) != "[false true]" {
					t.Errorf("resume marks %v: want the answered DELE 2 only", s.Deleted)
				}
			}
			backend, _ := scriptedBackends(t, first, resumedLeg(got, check, tc.reply))
			c := pop3Login(t, pop3Server(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
			c.send("DELE 2")
			c.line()
			c.send(tc.cmd)
			if l := c.line(); l != tc.reply {
				t.Fatalf("%s across the break: %q", tc.cmd, l)
			}
			if g := <-got; g != tc.cmd {
				t.Errorf("the next backend got %q, want %s again", g, tc.cmd)
			}
		})
	}
}

// A RETR cut in its body goes on from where the client is: the next backend
// gets the message's UID, the bytes the client has and the command, and the
// client reads one whole message.
func TestAPOP3ReadCutInItsBodyGoesOn(t *testing.T) {
	head := "+OK 12 octets\r\nhello"
	var cont atomic.Pointer[loginproto.FetchCont]
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		pop3Greet(t, pre, c, 7, 8)
		readCmd(t, rd)
		ctl(t, c, loginproto.ControlMark+" seen 2")
		data(t, c, head)
	}
	second := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		cont.Store(pre.Cont)
		if s := snapOfPreamble(t, pre); s.Seen[1] {
			t.Errorf("the cut RETR's mark is in the snapshot: %v", s.Seen)
		}
		pop3Greet(t, pre, c)
		pop3Answer(t, c, " world\r\n\r\n.\r\n", "seen 2")
		io.Copy(io.Discard, rd) //nolint:errcheck
	}
	backend, _ := scriptedBackends(t, first, second)
	c := pop3Login(t, pop3Server(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
	c.send("RETR 2")
	if r := c.multi(); r != head+" world\r\n\r\n.\r\n" {
		t.Fatalf("client read %q", r)
	}
	if got := cont.Load(); got == nil || got.UID != 8 || got.Skip != int64(len(head)) || string(got.Command) != "RETR 2\r\n" {
		t.Fatalf("CONT %+v", got)
	}
}

// What is not resumed gets the line of §4.4 when no reply is half sent, and
// the close only when one is; each reason is counted.
func TestWhatAPOP3SessionCannotResumeEndsIt(t *testing.T) {
	for _, tc := range []struct {
		name, reason, cmd string
		first             legScript
		second            legScript
		wantLine          bool
	}{
		{"a LIST cut in its reply", dropMidLine, "LIST",
			func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				pop3Greet(t, pre, c, 1, 2)
				readCmd(t, rd)
				data(t, c, "+OK 2 messages\r\n1 10\r\n")
			}, nil, false},
		{"no listing", dropNotResumable, "NOOP",
			func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				ctl(t, c, fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion))
				ctl(t, c, loginproto.ControlNoSnap+" "+loginproto.NoSnapTooLarge)
				data(t, c, "+OK yarilo POP3 server ready\r\n")
				ctl(t, c, loginproto.ControlDone)
				readCmd(t, rd)
			}, nil, true},
		{"a lock of another session", dropLock, "NOOP",
			func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				pop3Greet(t, pre, c, 1)
				readCmd(t, rd)
			},
			func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				ctl(t, c, fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion))
				data(t, c, "-ERR [IN-USE] mailbox already in use, try again later\r\n")
				ctl(t, c, loginproto.ControlDone)
			}, true},
		{"a folder the snapshot does not fit", dropRefused, "NOOP",
			func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				pop3Greet(t, pre, c, 1)
				readCmd(t, rd)
			},
			func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				ctl(t, c, fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion))
				data(t, c, "-ERR [SYS/TEMP] session cannot be resumed here\r\n")
				ctl(t, c, loginproto.ControlDone)
			}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scripts := []legScript{tc.first}
			if tc.second != nil {
				scripts = append(scripts, tc.second)
			}
			backend, _ := scriptedBackends(t, scripts...)
			before := pop3Dropped(tc.reason)
			c := pop3Login(t, pop3Server(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
			c.send(tc.cmd)
			rest := c.rest()
			if line := strings.Contains(rest, strings.TrimRight(pop3Unavailable, "\r\n")); line != tc.wantLine {
				t.Errorf("client read %q; want the unavailable line %v", rest, tc.wantLine)
			}
			if got := pop3Dropped(tc.reason) - before; got != 1 {
				t.Errorf("dropped %s %v, want 1", tc.reason, got)
			}
		})
	}
}

// A QUIT that was answered ends the session: the backend's close after it is
// not a break to resume from.
func TestAnAnsweredPOP3QuitIsNotResumed(t *testing.T) {
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		pop3Greet(t, pre, c, 1)
		readCmd(t, rd)
		pop3Answer(t, c, "+OK yarilo signing off\r\n")
	}
	backend, conns := scriptedBackends(t, first)
	before := testutil.ToFloat64(resumeSkipped.WithLabelValues("pop3", "logout"))
	c := pop3Login(t, pop3Server(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
	c.send("QUIT")
	if r := c.rest(); r != "+OK yarilo signing off\r\n" {
		t.Fatalf("client read %q", r)
	}
	if got := testutil.ToFloat64(resumeSkipped.WithLabelValues("pop3", "logout")) - before; got != 1 || conns.Load() != 1 {
		t.Fatalf("skipped %v, %d legs", got, conns.Load())
	}
}

// With the switch off, pop3-login offers no multiplexed stream and asks for
// no listing: a break ends the session as before.
func TestPOP3SurvivalOffOffersNoStream(t *testing.T) {
	pre := make(chan loginproto.Preamble, 1)
	first := func(t *testing.T, p loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		pre <- p
		io.WriteString(c, "+OK ready\r\n") //nolint:errcheck
		readCmd(t, rd)
	}
	backend, conns := scriptedBackends(t, first)
	c := pop3Login(t, pop3Server(t, backend, (&resumeAuth{ticket: "t1"}).start(t), false))
	if p := <-pre; p.Mux || p.Snap {
		t.Fatalf("preamble %v: want no MUX, no SNAP", p)
	}
	c.send("NOOP")
	c.rest()
	if conns.Load() != 1 {
		t.Fatalf("%d legs", conns.Load())
	}
}

// A backend-removed kick during a RETR moves the session after the DONE of
// that RETR: the client reads the whole message, and the next command goes to
// the next backend.
func TestAPOP3SessionLeavesAfterTheReplyInProgress(t *testing.T) {
	got := make(chan string, 1)
	halfSent, kicked := make(chan struct{}), make(chan struct{})
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		pop3Greet(t, pre, c, 1)
		readCmd(t, rd)
		data(t, c, "+OK 5 octets\r\nhe")
		close(halfSent)
		<-kicked
		pop3Answer(t, c, "llo\r\n.\r\n")
		io.Copy(io.Discard, rd) //nolint:errcheck // the leave closes the leg
	}
	backend, _ := scriptedBackends(t, first, resumedLeg(got, nil, "+OK 1 5\r\n"))
	s := pop3Server(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true)
	c := pop3Login(t, s)
	c.send("RETR 1")
	<-halfSent
	s.kickUser("alice", "backend-removed", "")
	close(kicked)
	if r := c.multi(); r != "+OK 5 octets\r\nhello\r\n.\r\n" {
		t.Fatalf("RETR across the kick: %q", r)
	}
	c.send("STAT")
	if l := c.line(); l != "+OK 1 5\r\n" {
		t.Fatalf("STAT after the leave: %q", l)
	}
	if g := <-got; g != "STAT" {
		t.Errorf("the next backend got %q", g)
	}
}

// The resume ends at the window, at a refused ticket, or at one held command
// over login.resume_held_commands; the client gets the line of §4.4.
func TestAPOP3ResumeThatCannotCompleteEndsTheSession(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		refuse       bool
		extra        int
	}{
		{"no backend within the window", dropWindow, false, 0},
		{"the ticket refused", dropCredential, true, 0},
		{"held commands over the bound", dropHeldFull, false, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				pop3Greet(t, pre, c, 1)
				readCmd(t, rd)
			}
			backend, _ := scriptedBackends(t, first)
			a := &resumeAuth{ticket: "t1", resumed: make(chan struct{}, 1)}
			a.refuse.Store(tc.refuse)
			before := pop3Dropped(tc.reason)
			c := pop3Login(t, pop3Server(t, backend, a.start(t), true))
			c.send("NOOP")
			if tc.extra > 0 {
				// The resume runs from its first RESUME: what comes now is held.
				<-a.resumed
			}
			for range tc.extra {
				c.send("STAT")
			}
			if rest := c.rest(); rest != pop3Unavailable {
				t.Errorf("client read %q, want the unavailable line", rest)
			}
			if got := pop3Dropped(tc.reason) - before; got != 1 {
				t.Errorf("dropped %s %v, want 1", tc.reason, got)
			}
		})
	}
}

// 1000 DELE, then a break: each DELE sends one MARK of one message, and the
// snapshot of the resume has the 1000 marks.
func TestAThousandPOP3DeletionsMoveWithTheSession(t *testing.T) {
	const n = 1000
	uids := make([]uint32, n)
	for i := range uids {
		uids[i] = uint32(i + 1)
	}
	got := make(chan string, 1)
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		pop3Greet(t, pre, c, uids...)
		for i := 1; i <= n; i++ {
			readCmd(t, rd)
			pop3Answer(t, c, fmt.Sprintf("+OK message %d deleted\r\n", i), fmt.Sprintf("del %d", i))
		}
	}
	check := func(t *testing.T, pre loginproto.Preamble) {
		s := snapOfPreamble(t, pre)
		k := 0
		for _, d := range s.Deleted {
			if d {
				k++
			}
		}
		if k != n {
			t.Errorf("%d deletions in the resume snapshot, want %d", k, n)
		}
	}
	backend, _ := scriptedBackends(t, first, resumedLeg(got, check, "+OK 0 0\r\n"))
	c := pop3Login(t, pop3Server(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
	for i := 1; i <= n; i++ {
		c.send(fmt.Sprintf("DELE %d", i))
		c.line()
	}
	c.send("STAT")
	if l := c.line(); l != "+OK 0 0\r\n" {
		t.Fatalf("STAT after the move: %q", l)
	}
	<-got
}

// A session the backend ends itself, after its END frame, is not opened
// again: the client gets the backend's last line, if any, and the close.
func TestAPOP3SessionTheBackendEndsIsNotResumed(t *testing.T) {
	for _, tc := range []struct {
		name, reason, last string
	}{
		{"too many bad commands", "bad_commands", "-ERR too many errors, closing\r\n"},
		{"the idle timeout", "idle", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				pop3Greet(t, pre, c, 1)
				readCmd(t, rd)
				if tc.last != "" {
					data(t, c, tc.last)
					ctl(t, c, loginproto.ControlDone)
				}
				ctl(t, c, loginproto.ControlEnd+" "+tc.reason)
			}
			backend, conns := scriptedBackends(t, first)
			a := &resumeAuth{ticket: "t1"}
			before := testutil.ToFloat64(resumeSkipped.WithLabelValues("pop3", "backend_end"))
			c := pop3Login(t, pop3Server(t, backend, a.start(t), true))
			c.send("XYZZY")
			if r := c.rest(); r != tc.last {
				t.Fatalf("client read %q, want %q and the close", r, tc.last)
			}
			if got := testutil.ToFloat64(resumeSkipped.WithLabelValues("pop3", "backend_end")) - before; got != 1 || conns.Load() != 1 || a.resumes.Load() != 0 {
				t.Fatalf("skipped %v, %d legs, %d RESUME", got, conns.Load(), a.resumes.Load())
			}
		})
	}
}

// A QUIT on a session with no listing ends it as the client asked: the
// client gets the QUIT reply alone, and no drop is counted.
func TestAPOP3QuitWithNoListingIsNotADrop(t *testing.T) {
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		ctl(t, c, fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion))
		ctl(t, c, loginproto.ControlNoSnap+" "+loginproto.NoSnapTooLarge)
		data(t, c, "+OK yarilo POP3 server ready\r\n")
		ctl(t, c, loginproto.ControlDone)
		readCmd(t, rd)
		pop3Answer(t, c, "+OK 1 10\r\n")
		readCmd(t, rd)
		pop3Answer(t, c, "+OK yarilo signing off\r\n")
	}
	backend, _ := scriptedBackends(t, first)
	before := pop3Dropped(dropNotResumable)
	c := pop3Login(t, pop3Server(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
	c.send("STAT")
	c.line()
	c.send("QUIT")
	if r := c.rest(); r != "+OK yarilo signing off\r\n" {
		t.Fatalf("client read %q, want the QUIT reply alone", r)
	}
	if got := pop3Dropped(dropNotResumable) - before; got != 0 {
		t.Fatalf("dropped not_resumable %v, want 0", got)
	}
}
