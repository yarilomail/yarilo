package login

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	yauth "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// resumeAuth answers AUTH with a token and, when ticket is set, a resume
// ticket; RESUME with a fresh token while it accepts them.
type resumeAuth struct {
	ticket  string
	refuse  atomic.Bool
	resumes atomic.Int32
	// resumed, when set, gets a value at each RESUME.
	resumed chan struct{}
}

func (a *resumeAuth) start(t *testing.T) string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close() //nolint:errcheck
				rd := bufio.NewReader(c)
				fmt.Fprint(c, "VERSION\t1\t0\nMECH\tPLAIN\tplaintext\nSPID\t1\nDONE\n")
				for {
					line, err := rd.ReadString('\n')
					if err != nil {
						return
					}
					f := strings.Split(strings.TrimRight(line, "\r\n"), "\t")
					if len(f) < 2 {
						continue
					}
					switch f[0] {
					case "VERSION", "CPID":
						// The handshake gets no reply; a FAIL here carries the
						// version as its id and answers AUTH 1 under load.
					case "AUTH":
						extra := ""
						if a.ticket != "" {
							extra = "\tresume=" + a.ticket
						}
						fmt.Fprintf(c, "OK\t%s\tuser=alice\ttoken=tok-login%s\n", f[1], extra)
					case "RESUME":
						a.resumes.Add(1)
						if a.resumed != nil {
							select {
							case a.resumed <- struct{}{}:
							default:
							}
						}
						if a.refuse.Load() || !strings.Contains(line, "\tticket="+a.ticket+"\t") {
							fmt.Fprintf(c, "FAIL\t%s\treason=ticket\n", f[1])
							continue
						}
						fmt.Fprintf(c, "OK\t%s\ttoken=tok-resume\n", f[1])
					default:
						fmt.Fprintf(c, "FAIL\t%s\n", f[1])
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

// legScript plays one backend leg: it gets the preamble and the connection.
type legScript func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader)

// scriptedBackends serves the n-th connection with scripts[n]; past the
// list a connection is closed at once.
func scriptedBackends(t *testing.T, scripts ...legScript) (string, *atomic.Int32) {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// The backends end with the test: a script that still runs after it
	// would report to a test that is over, and that stops the package (#3040).
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		conns  []net.Conn
		closed bool
	)
	t.Cleanup(func() {
		ln.Close() //nolint:errcheck
		mu.Lock()
		closed = true
		for _, c := range conns {
			c.Close() //nolint:errcheck
		}
		mu.Unlock()
		wg.Wait()
	})
	var n atomic.Int32
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				c.Close() //nolint:errcheck
				return
			}
			conns = append(conns, c)
			wg.Add(1)
			mu.Unlock()
			i := int(n.Add(1)) - 1
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close() //nolint:errcheck
				if i >= len(scripts) {
					return
				}
				rd := bufio.NewReader(c)
				pre, err := loginproto.Parse(rd)
				if err != nil {
					return
				}
				scripts[i](t, pre, c, rd)
			}(c)
		}
	}()
	return ln.Addr().String(), &n
}

func ctl(t *testing.T, c net.Conn, msg string) {
	writeFrame(t, c, loginproto.FrameControl, []byte(msg))
}
func data(t *testing.T, c net.Conn, s string) { writeFrame(t, c, loginproto.FrameData, []byte(s)) }

func snapFrame(s *loginproto.Snapshot) string {
	return loginproto.ControlSnap + " " + base64.StdEncoding.EncodeToString(s.Encode())
}

var testSnap = &loginproto.Snapshot{Seq: 1, Selected: "INBOX", UIDValidity: 9, ViewModSeq: 5, ViewUIDNext: 8, ViewCount: 3}

// greetResumable is a backend's start for a login pod that asked for
// snapshots.
func greetResumable(t *testing.T, c net.Conn) {
	ctl(t, c, fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion))
	data(t, c, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
}

// legAnswer is a tagged OK with its marker.
func legAnswer(t *testing.T, c net.Conn, tag, text string) {
	data(t, c, tag+" OK "+text+"\r\n")
	ctl(t, c, loginproto.ControlTagged+" "+tag)
}

// readCmd is the next command line the login pod sent.
func readCmd(t *testing.T, rd *bufio.Reader) string {
	t.Helper()
	l, err := rd.ReadString('\n')
	if err != nil && !errors.Is(err, net.ErrClosed) {
		// net.ErrClosed is the test's end closing the backend.
		t.Errorf("backend read: %v", err)
	}
	return strings.TrimRight(l, "\r\n")
}

// selectThenBreak is backend A: SELECT gets a view and a snapshot, then the
// next command breaks the leg (optionally after writing part of a reply).
func selectThenBreak(partial func(t *testing.T, c net.Conn)) legScript {
	return selectThenBreakFrom(true, partial)
}

// selectThenBreakFrom is selectThenBreak from a backend that sends RESUME-OK,
// or, with resumeOK false, from one of a release that does not resume.
func selectThenBreakFrom(resumeOK bool, partial func(t *testing.T, c net.Conn)) legScript {
	return func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		if !pre.Snap || !pre.Mux {
			t.Errorf("first preamble %v: want MUX and SNAP", pre)
		}
		if resumeOK {
			greetResumable(t, c)
		} else {
			data(t, c, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
		}
		if l := readCmd(t, rd); l != "s1 SELECT INBOX" {
			t.Errorf("backend A got %q", l)
		}
		ctl(t, c, loginproto.ControlView)
		data(t, c, "* 3 EXISTS\r\n")
		data(t, c, "s1 OK [READ-WRITE] SELECT completed\r\n")
		ctl(t, c, snapFrame(testSnap))
		ctl(t, c, loginproto.ControlTagged+" s1")
		readCmd(t, rd)
		if partial != nil {
			partial(t, c)
		}
	}
}

func resumeServer(t *testing.T, backend, auth string, window time.Duration) *Server {
	t.Helper()
	srv := &Server{
		opts: testOpts(Options{
			Protocol:            ProtocolIMAP,
			AuthAddr:            auth,
			AuthClient:          yauth.OptionsFrom(config.Defaults().AuthClient),
			BackendAddr:         backend,
			SessionSurvival:     true,
			BackendResumeWindow: window,
			ResumePace:          50 * time.Millisecond,
			ResumeHeldCommands:  4,
		}),
		sessions: make(map[string][]*liveSession),
	}
	shutdownAtEnd(t, srv)
	return srv
}

func selected(t *testing.T, s *Server) *compressClient {
	t.Helper()
	c := loginSession(t, s)
	c.send("s1 SELECT INBOX")
	if r := c.readReply("s1"); !strings.Contains(r, "s1 OK") {
		t.Fatalf("SELECT: %q", r)
	}
	return c
}

func dropped(reason string) float64 {
	return testutil.ToFloat64(sessionsDropped.WithLabelValues(string(ProtocolIMAP), reason))
}

// A leg that breaks between replies is resumed: the next backend gets the last
// snapshot, the command in flight is sent again, and the client reads its
// reply as if nothing broke.
func TestABrokenLegIsResumedWithTheLastSnapshot(t *testing.T) {
	auth := &resumeAuth{ticket: "tkt1"}
	var got loginproto.Preamble
	backend, conns := scriptedBackends(t, selectThenBreak(nil),
		func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
			got = pre
			greetResumable(t, c)
			if l := readCmd(t, rd); l != "n1 NOOP" {
				t.Errorf("backend B got %q, want the NOOP sent again", l)
			}
			legAnswer(t, c, "n1", "NOOP completed")
			io.Copy(io.Discard, rd) //nolint:errcheck
		})
	before := testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolIMAP)))
	c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
	c.send("n1 NOOP")
	if r := c.readReply("n1"); r != "n1 OK NOOP completed\r\n" {
		t.Fatalf("after the break the client read %q", r)
	}
	snap, err := loginproto.DecodeSnapshot(got.Resume)
	if err != nil || snap.Selected != "INBOX" || got.Token != "tok-resume" || got.Cont != nil {
		t.Fatalf("resume preamble %v, snapshot %+v, %v", got, snap, err)
	}
	if conns.Load() != 2 || auth.resumes.Load() != 1 {
		t.Fatalf("%d legs, %d RESUME", conns.Load(), auth.resumes.Load())
	}
	if after := testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolIMAP))); after != before+1 {
		t.Fatalf("resumed counter %v → %v", before, after)
	}
}

// A break after the tagged reply reached the client and before its TAGGED
// frame: the command is answered, so it is neither sent again nor refused.
func TestAReplyBeforeItsTaggedFrameIsAnswered(t *testing.T) {
	for _, tc := range []struct{ name, cmd, tag string }{
		{"replayable", "n1 NOOP", "n1"},
		{"not replayable", "w1 STORE 1 +FLAGS (\\Seen)", "w1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &resumeAuth{ticket: "tkt1"}
			backend, _ := scriptedBackends(t, selectThenBreak(func(t *testing.T, c net.Conn) {
				data(t, c, tc.tag+" OK done\r\n")
			}),
				func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
					greetResumable(t, c)
					if l := readCmd(t, rd); l != "n2 NOOP" {
						t.Errorf("backend B got %q, want only the next command", l)
					}
					legAnswer(t, c, "n2", "NOOP completed")
					io.Copy(io.Discard, rd) //nolint:errcheck
				})
			c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
			c.send(tc.cmd)
			if r := c.readReply(tc.tag); r != tc.tag+" OK done\r\n" {
				t.Fatalf("client read %q", r)
			}
			c.send("n2 NOOP")
			if r := c.readReply("n2"); r != "n2 OK NOOP completed\r\n" {
				t.Fatalf("after the break the client read %q, want only the n2 reply", r)
			}
		})
	}
}

// A STORE in flight is not sent again: it gets NO [UNAVAILABLE] from the pod,
// the session stays and the next command goes to the new backend.
func TestAStoreInFlightIsRefusedAndTheSessionStays(t *testing.T) {
	auth := &resumeAuth{ticket: "tkt1"}
	backend, _ := scriptedBackends(t, selectThenBreak(nil),
		func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
			greetResumable(t, c)
			if l := readCmd(t, rd); l != "n2 NOOP" {
				t.Errorf("backend B got %q, want only the next command", l)
			}
			legAnswer(t, c, "n2", "NOOP completed")
			io.Copy(io.Discard, rd) //nolint:errcheck
		})
	c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
	c.send("w1 STORE 1 +FLAGS (\\Seen)")
	if r := c.readReply("w1"); !strings.HasPrefix(r, "w1 NO [UNAVAILABLE]") {
		t.Fatalf("STORE in flight answered %q", r)
	}
	c.send("n2 NOOP")
	if r := c.readReply("n2"); r != "n2 OK NOOP completed\r\n" {
		t.Fatalf("next command answered %q", r)
	}
}

// A FETCH cut in the middle of a literal is continued: the next backend gets
// the message, how much of its reply the client has, and the command; the
// client reads one unbroken reply. The reply can come before the reader is
// done with the command (#3076).
func TestAFetchCutInALiteralIsContinued(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pause bool
	}{
		{"reader done first", false},
		{"reply before the reader is done", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			var once sync.Once
			if tc.pause {
				hook := func(name string) {
					if name == "FETCH" {
						once.Do(func() { <-release })
					}
				}
				imapAfterLastPiece.Store(&hook)
				t.Cleanup(func() { imapAfterLastPiece.Store(nil) })
			}
			defer close(release)
			auth := &resumeAuth{ticket: "tkt1"}
			head := "* 2 FETCH (UID 7 BODY[] {10}\r\nhello"
			var cont *loginproto.FetchCont
			backend, _ := scriptedBackends(t,
				selectThenBreak(func(t *testing.T, c net.Conn) {
					data(t, c, "* 1 FETCH (UID 6 BODY[] {2}\r\nok)\r\n")
					ctl(t, c, loginproto.ControlFetchMsg+" 7")
					data(t, c, head)
				}),
				func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
					cont = pre.Cont
					greetResumable(t, c)
					data(t, c, "world)\r\n")
					legAnswer(t, c, "f1", "FETCH completed")
					io.Copy(io.Discard, rd) //nolint:errcheck
				})
			c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
			c.send("f1 FETCH 1:2 (UID BODY.PEEK[])")
			want := "* 1 FETCH (UID 6 BODY[] {2}\r\nok)\r\n" + head + "world)\r\nf1 OK FETCH completed\r\n"
			if r := c.readReply("f1"); r != want {
				t.Fatalf("client read\n%q\nwant\n%q", r, want)
			}
			if cont == nil || cont.UID != 7 || cont.Skip != int64(len(head)) || string(cont.Command) != "f1 FETCH 1:2 (UID BODY.PEEK[])\r\n" {
				t.Fatalf("CONT %+v", cont)
			}
		})
	}
}

// IDLE in flight is started again on the next backend, its "+" kept from the
// client; the new backend's EXPUNGE and EXISTS reach it, and DONE ends it.
func TestIdleIsStartedAgainUnseen(t *testing.T) {
	auth := &resumeAuth{ticket: "tkt1"}
	idleA := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		selectThenBreak(func(t *testing.T, c net.Conn) { data(t, c, "+ idling\r\n") })(t, pre, c, rd)
	}
	backend, _ := scriptedBackends(t, idleA,
		func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
			greetResumable(t, c)
			if l := readCmd(t, rd); l != "i1 IDLE" {
				t.Errorf("backend B got %q, want IDLE again", l)
			}
			data(t, c, "+ idling\r\n")
			data(t, c, "* 2 EXPUNGE\r\n")
			data(t, c, "* 3 EXISTS\r\n")
			if l := readCmd(t, rd); l != "DONE" {
				t.Errorf("backend B got %q, want DONE", l)
			}
			legAnswer(t, c, "i1", "IDLE terminated")
			io.Copy(io.Discard, rd) //nolint:errcheck
		})
	c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
	c.send("i1 IDLE")
	if l := c.readLine(); l != "+ idling\r\n" {
		t.Fatalf("IDLE answered %q", l)
	}
	for _, want := range []string{"* 2 EXPUNGE\r\n", "* 3 EXISTS\r\n"} {
		if l := c.readLine(); l != want {
			t.Fatalf("after the break the client read %q, want %q and no second +", l, want)
		}
	}
	c.send("DONE")
	if r := c.readReply("i1"); r != "i1 OK IDLE terminated\r\n" {
		t.Fatalf("DONE answered %q", r)
	}
}

// What cannot be resumed ends with BYE and its reason counted: a break while
// the view is open, a login without a ticket, a ticket yarilo-auth refuses.
func TestWhatCannotBeResumedEndsWithBye(t *testing.T) {
	for _, tc := range []struct {
		name, reason, ticket string
		refuse, oldBackend   bool
		partial              func(t *testing.T, c net.Conn)
	}{
		{"view open", dropViewOpen, "tkt1", false, false, func(t *testing.T, c net.Conn) { ctl(t, c, loginproto.ControlView) }},
		{"backend of an older release", dropNotResumable, "tkt1", false, true, nil},
		{"ticket refused", dropCredential, "tkt1", true, false, nil},
		{"mid-line, no LIT", dropMidLine, "tkt1", false, false, func(t *testing.T, c net.Conn) { data(t, c, "* 1 FET") }},
		{"key from the password", dropPassword, "tkt1", false, false, func(t *testing.T, c net.Conn) {
			ctl(t, c, loginproto.ControlNoSnap+" "+loginproto.NoSnapPassword)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &resumeAuth{ticket: tc.ticket}
			auth.refuse.Store(tc.refuse)
			backend, _ := scriptedBackends(t, selectThenBreakFrom(!tc.oldBackend, tc.partial),
				func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
					t.Errorf("%s: a second leg was opened", tc.name)
				})
			before := dropped(tc.reason)
			c := selected(t, resumeServer(t, backend, auth.start(t), 2*time.Second))
			c.send("n1 NOOP")
			var rest string
			for {
				l, err := c.rd.ReadString('\n')
				rest += l
				if err != nil {
					break
				}
			}
			if tc.reason == dropMidLine {
				if strings.Contains(rest, "BYE") {
					t.Fatalf("mid-line the client read %q, want no BYE inside a line", rest)
				}
			} else if !strings.Contains(rest, "* BYE [UNAVAILABLE]") {
				t.Fatalf("client read %q, want BYE", rest)
			}
			if got := dropped(tc.reason); got != before+1 {
				t.Fatalf("dropped{%s} %v → %v", tc.reason, before, got)
			}
		})
	}
}

// With the window off, or no ticket from the auth service, the pod asks for
// no snapshots, and a break ends the session as before.
func TestNoResumeAsksForNoSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name, ticket string
		window       time.Duration
	}{
		{"window 0", "tkt1", 0},
		{"no ticket", "", 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &resumeAuth{ticket: tc.ticket}
			pres := make(chan loginproto.Preamble, 1)
			backend, _ := scriptedBackends(t, func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				pres <- pre
				data(t, c, "* PREAUTH ready\r\n")
				readCmd(t, rd) // then the leg breaks
			})
			s := resumeServer(t, backend, auth.start(t), tc.window)
			c := loginSession(t, s)
			if pre := <-pres; pre.Snap || pre.Mux {
				t.Fatalf("preamble %v asks for snapshots or the stream", pre)
			}
			c.send("n1 NOOP")
			if rest, err := io.ReadAll(c.rd); err != nil {
				t.Fatalf("after the break: %q, %v; want the session closed", rest, err)
			}
			if auth.resumes.Load() != 0 {
				t.Fatal("RESUME asked")
			}
		})
	}
}

// A client that leaves while the pod waits for a backend is not a drop of the
// resume: the window did not run out. One that stays to the end of the window
// is a window drop and reads BYE. The window is an hour of a clock the row
// moves: only that move ends it (#3114).
func TestTheWaitEndsByTheClientOrTheWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leaves bool
		want   string // the reason counted, "" none
	}{
		{"client leaves", true, ""},
		{"window ends", false, dropWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &resumeAuth{ticket: "tkt1", resumed: make(chan struct{}, 1)}
			// Every later leg closes at once, so the pod keeps waiting.
			backend, _ := scriptedBackends(t, selectThenBreak(nil))
			reasons := []string{dropPassword, dropNotResumable, dropNoSnapshot, dropViewOpen, dropMidLine, dropWindow, dropHeldFull, dropCredential, dropRefused}
			before := map[string]float64{}
			for _, r := range reasons {
				before[r] = dropped(r)
			}
			srv := resumeServer(t, backend, auth.start(t), time.Hour)
			// A day off the real clock: a window not read from this clock never ends.
			base := time.Now().Add(-24 * time.Hour)
			var reads atomic.Int32
			// Read 1 sets the window, read 2 lets the second attempt run, read 3
			// is past the window for the row that stays.
			srv.opts.WindowClock = func() time.Time {
				if !tc.leaves && reads.Add(1) >= 3 {
					return base.Add(2 * time.Hour)
				}
				return base
			}
			c := selected(t, srv)
			c.send("n1 NOOP")
			select {
			case <-auth.resumed:
			case <-time.After(3 * time.Second):
				t.Fatal("no RESUME was asked")
			}
			if tc.leaves {
				c.conn.Close() //nolint:errcheck
			} else {
				c.conn.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
				if rest, _ := io.ReadAll(c.rd); !strings.Contains(string(rest), "* BYE [UNAVAILABLE]") {
					t.Fatalf("at the end of the window the client read %q, want BYE", rest)
				}
			}
			// This server's own record of the session, not the process-wide gauge
			// another test's session also moves (#3089).
			deadline := time.Now().Add(5 * time.Second)
			for srv.liveSessions() != 0 {
				if time.Now().After(deadline) {
					t.Fatalf("the session did not end: %d live on the server; session goroutines:\n%s",
						srv.liveSessions(), stacksWith("(*Server).proxyResumable"))
				}
				time.Sleep(10 * time.Millisecond)
			}
			for _, r := range reasons {
				want := before[r]
				if r == tc.want {
					want++
				}
				if got := dropped(r); got != want {
					t.Errorf("dropped{%s} %v → %v, want %v", r, before[r], got, want)
				}
			}
		})
	}
}

// liveSessions counts the sessions the server has on record.
func (s *Server) liveSessions() int {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	n := 0
	for _, l := range s.sessions {
		n += len(l)
	}
	return n
}

// A kicked session is not resumed.
func TestAKickedSessionIsNotResumed(t *testing.T) {
	auth := &resumeAuth{ticket: "tkt1"}
	backend, conns := scriptedBackends(t, func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		greetResumable(t, c)
		io.Copy(io.Discard, rd) //nolint:errcheck
	})
	s := resumeServer(t, backend, auth.start(t), 2*time.Second)
	c := loginSession(t, s)
	s.kickUser("alice", "test", "")
	io.ReadAll(c.rd) //nolint:errcheck
	if conns.Load() != 1 || auth.resumes.Load() != 0 {
		t.Fatalf("after a kick: %d legs, %d RESUME", conns.Load(), auth.resumes.Load())
	}
}

// The lexer finds literals at a line's end only, {n} and ~{n}, and the
// synchronizing literals of a command as sent.
func TestTheLexerFindsLiterals(t *testing.T) {
	for _, tc := range []struct {
		line string
		n    int64
		ok   bool
	}{
		{"* 1 FETCH (BODY[] {12}\r\n", 12, true},
		{"* 1 FETCH (BINARY[1] ~{3}\r\n", 3, true},
		{"a APPEND INBOX {5+}\r\n", 5, true},
		{"* OK [ALERT] {not a literal}\r\n", 0, false},
		{"* 1 FETCH (FLAGS (\\Seen))\r\n", 0, false},
	} {
		if n, ok := literalAtEnd([]byte(tc.line)); n != tc.n || ok != tc.ok {
			t.Errorf("%q: %d %v, want %d %v", tc.line, n, ok, tc.n, tc.ok)
		}
	}
	if n := syncLiterals([]byte("a SEARCH TEXT {5}\r\nab{1}\r\n SUBJECT {3+}\r\nxyz\r\n")); n != 1 {
		t.Errorf("sync literals %d, want 1 (the literal data is skipped)", n)
	}
	if tag, name := commandName([]byte("a7 uid fetch 1:* (FLAGS)\r\n")); tag != "a7" || name != "UID FETCH" {
		t.Errorf("command %q %q", tag, name)
	}
}
