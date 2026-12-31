package login

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"runtime"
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

func sieveServer(t *testing.T, backend, auth string, survival bool) *Server {
	t.Helper()
	srv := &Server{
		opts: testOpts(Options{
			Protocol:            ProtocolManageSieve,
			AuthAddr:            auth,
			AuthClient:          yauth.OptionsFrom(config.Defaults().AuthClient),
			BackendAddr:         backend,
			SessionSurvival:     survival,
			BackendResumeWindow: 2 * time.Second,
			ResumePace:          50 * time.Millisecond,
			ResumeHeldCommands:  4,
			SieveMaxScriptSize:  64,
		}),
		sessions: make(map[string][]*liveSession),
	}
	shutdownAtEnd(t, srv)
	return srv
}

type sieveClient struct {
	t    *testing.T
	conn net.Conn
	rd   *bufio.Reader
}

// sieveLogin logs alice in and returns the client after the login's OK.
func sieveLogin(t *testing.T, s *Server) *sieveClient {
	t.Helper()
	srv, cli := pipePair(t)
	startSession(t, s, srv)
	cli.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
	c := &sieveClient{t: t, conn: cli, rd: bufio.NewReader(cli)}
	c.reply()
	plain := base64.StdEncoding.EncodeToString([]byte("\x00alice\x00secret"))
	c.send(`AUTHENTICATE "PLAIN" "` + plain + `"`)
	if r := c.reply(); !strings.HasPrefix(r[len(r)-1], "OK") {
		t.Fatalf("login: %q", r)
	}
	return c
}

func (c *sieveClient) send(s string) { io.WriteString(c.conn, s+"\r\n") } //nolint:errcheck

// reply reads the lines of one reply, up to its OK, NO or BYE.
func (c *sieveClient) reply() []string {
	c.t.Helper()
	var lines []string
	for {
		l, err := c.rd.ReadString('\n')
		if err != nil {
			c.t.Fatalf("client read after %q: %v", lines, err)
		}
		l = strings.TrimRight(l, "\r\n")
		lines = append(lines, l)
		if replyEndLine(l) {
			return lines
		}
	}
}

// closed says the login pod closed the client leg, with what came before.
func (c *sieveClient) closed() (string, bool) {
	c.t.Helper()
	b, err := io.ReadAll(c.rd)
	return string(b), err == nil
}

func replyEndLine(l string) bool {
	return strings.HasPrefix(l, "OK") || strings.HasPrefix(l, "NO") || strings.HasPrefix(l, "BYE")
}

// sieveGreet is a backend's start: RESUME-OK, the capability lines, OK, DONE.
func sieveGreet(t *testing.T, c net.Conn) {
	ctl(t, c, fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion))
	data(t, c, "\"IMPLEMENTATION\" \"yarilo ManageSieve\"\r\nOK \"ready\"\r\n")
	ctl(t, c, loginproto.ControlDone)
}

func sieveAnswer(t *testing.T, c net.Conn, reply string) {
	data(t, c, reply)
	ctl(t, c, loginproto.ControlDone)
}

// readSieveCmd reads one command the login pod sent, its literals included.
func readSieveCmd(t *testing.T, rd *bufio.Reader) string {
	t.Helper()
	var b strings.Builder
	for {
		l, err := rd.ReadString('\n')
		if err != nil {
			return b.String()
		}
		b.WriteString(l)
		n, ok := literalAtEnd([]byte(l))
		if !ok {
			return b.String()
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(rd, p); err != nil {
			return b.String()
		}
		b.Write(p)
	}
}

// firstLeg greets and answers answered commands OK; with readMore it reads
// one more, writes partial, and breaks.
func firstLeg(answered int, readMore bool, partial string) legScript {
	return func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		if !pre.Mux || pre.Snap {
			t.Errorf("first preamble %v: want MUX without SNAP", pre)
		}
		sieveGreet(t, c)
		for range answered {
			readSieveCmd(t, rd)
			sieveAnswer(t, c, "OK\r\n")
		}
		if !readMore {
			return
		}
		readSieveCmd(t, rd)
		if partial != "" {
			data(t, c, partial)
		}
	}
}

// secondLeg greets on the resume preamble and answers want's commands, each
// with reply; got gets what it read.
func secondLeg(got chan<- string, reply string, n int) legScript {
	return func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		if !pre.Mux || pre.Snap || len(pre.Resume) > 0 || pre.Token != "tok-resume" {
			t.Errorf("resume preamble %v: want MUX, the resume token, no snapshot", pre)
		}
		sieveGreet(t, c)
		for range n {
			got <- readSieveCmd(t, rd)
			sieveAnswer(t, c, reply)
		}
	}
}

func sieveDropped(reason string) float64 {
	return testutil.ToFloat64(sessionsDropped.WithLabelValues(string(ProtocolManageSieve), reason))
}

// A break between replies, or with a command in flight, is resumed on the
// next backend: the client never sees its greeting, a command §5 sends again
// arrives there whole, and a DELETESCRIPT is answered NO (TRYLATER) with the
// session open (docs-internal#652 §8).
func TestAManageSieveSessionIsResumed(t *testing.T) {
	script := "keep;\r\n"
	put := fmt.Sprintf("PUTSCRIPT \"a\" {%d+}\r\n%s", len(script), script)
	for _, tc := range []struct {
		name string
		// inFlight: the old backend reads the command after NOOP and breaks.
		inFlight bool
		cmds     []string
		wantB    []string
		wantEnds []string
	}{
		{"between commands", false, []string{"LISTSCRIPTS"}, []string{"LISTSCRIPTS\r\n"}, []string{"OK"}},
		{"PUTSCRIPT in flight", true, []string{put}, []string{put + "\r\n"}, []string{"OK"}},
		{"DELETESCRIPT in flight", true, []string{`DELETESCRIPT "a"`, "NOOP"}, []string{"NOOP\r\n"},
			[]string{"NO (TRYLATER)", "OK"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan string, 4)
			backend, _ := scriptedBackends(t, firstLeg(1, tc.inFlight, ""), secondLeg(got, "OK\r\n", len(tc.wantB)))
			auth := (&resumeAuth{ticket: "t1"}).start(t)
			c := sieveLogin(t, sieveServer(t, backend, auth, true))
			c.send("NOOP")
			c.reply()
			for _, cmd := range tc.cmds {
				c.send(cmd)
			}
			for i, w := range tc.wantEnds {
				if r := c.reply(); len(r) != 1 || !strings.HasPrefix(r[0], w) {
					t.Errorf("reply %d: %q, want one line %s", i, r, w)
				}
			}
			for _, w := range tc.wantB {
				select {
				case g := <-got:
					if g != w {
						t.Errorf("new backend got %q, want %q", g, w)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("new backend got nothing, want %q", w)
				}
			}
		})
	}
}

// A command sent again goes again at the next break: two breaks in a row
// with a PUTSCRIPT in flight end with one OK from the third backend.
func TestACommandSentAgainGoesAgainAtTheNextBreak(t *testing.T) {
	script := "keep;\r\n"
	put := fmt.Sprintf("PUTSCRIPT \"a\" {%d+}\r\n%s", len(script), script)
	got := make(chan string, 1)
	breakAgain := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		sieveGreet(t, c)
		readSieveCmd(t, rd)
	}
	backend, _ := scriptedBackends(t, firstLeg(0, true, ""), breakAgain, secondLeg(got, "OK\r\n", 1))
	auth := (&resumeAuth{ticket: "t1"}).start(t)
	c := sieveLogin(t, sieveServer(t, backend, auth, true))
	c.send(put)
	if r := c.reply(); len(r) != 1 || r[0] != "OK" {
		t.Errorf("reply %q, want one OK", r)
	}
	if g := <-got; g != put+"\r\n" {
		t.Errorf("third backend got %q, want %q", g, put+"\r\n")
	}
}

// A synchronizing literal whose OK the old backend sent goes to the new one
// as a non-synchronizing literal: the client gets one reply and no second OK.
func TestASynchronizingLiteralIsSentAgainWithoutItsOK(t *testing.T) {
	script := "keep;\r\n"
	got := make(chan string, 1)
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		sieveGreet(t, c)
		rd.ReadString('\n') //nolint:errcheck
		data(t, c, "OK\r\n")
		io.ReadFull(rd, make([]byte, len(script)+2)) //nolint:errcheck
	}
	backend, _ := scriptedBackends(t, first, secondLeg(got, "OK \"stored\"\r\n", 1))
	auth := (&resumeAuth{ticket: "t1"}).start(t)
	c := sieveLogin(t, sieveServer(t, backend, auth, true))
	c.send(fmt.Sprintf("PUTSCRIPT \"a\" {%d}", len(script)))
	if r := c.reply(); len(r) != 1 || r[0] != "OK" {
		t.Fatalf("continuation %q", r)
	}
	io.WriteString(c.conn, script+"\r\n") //nolint:errcheck
	if r := c.reply(); len(r) != 1 || r[0] != `OK "stored"` {
		t.Errorf("reply %q, want the new backend's one OK", r)
	}
	if g := <-got; g != fmt.Sprintf("PUTSCRIPT \"a\" {%d+}\r\n%s\r\n", len(script), script) {
		t.Errorf("new backend got %q", g)
	}
}

// Each reason a session is not resumed ends it with BYE (TRYLATER) when no
// reply is half sent, and with the close alone when one is (§4.4).
func TestAManageSieveSessionNotResumedSaysSo(t *testing.T) {
	plainGreet := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		data(t, c, "\"IMPLEMENTATION\" \"yarilo ManageSieve\"\r\nOK \"ready\"\r\n")
		readSieveCmd(t, rd)
	}
	for _, tc := range []struct {
		name, reason string
		legs         []legScript
		refuse       bool
		wantBye      bool
	}{
		{name: "the backend says no RESUME-OK", reason: dropNotResumable, legs: []legScript{plainGreet}, wantBye: true},
		{name: "no backend in the window", reason: dropWindow, legs: []legScript{firstLeg(0, true, "")}, wantBye: true},
		{name: "the ticket is refused", reason: dropCredential, legs: []legScript{firstLeg(0, true, "")}, refuse: true, wantBye: true},
		{name: "a reply half sent", reason: dropMidLine, legs: []legScript{firstLeg(0, true, "\"a\" ACTIVE\r\n")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := sieveDropped(tc.reason)
			backend, _ := scriptedBackends(t, tc.legs...)
			a := &resumeAuth{ticket: "t1"}
			a.refuse.Store(tc.refuse)
			c := sieveLogin(t, sieveServer(t, backend, a.start(t), true))
			c.send("LISTSCRIPTS")
			rest, _ := c.closed()
			if bye := strings.Contains(rest, "BYE (TRYLATER)"); bye != tc.wantBye {
				t.Errorf("client got %q, want BYE (TRYLATER) %v", rest, tc.wantBye)
			}
			if got := sieveDropped(tc.reason) - before; got != 1 {
				t.Errorf("dropped{%s} rose by %v, want 1", tc.reason, got)
			}
		})
	}
}

// recordConn is a backend leg that keeps what it is sent.
type recordConn struct {
	net.Conn
	mu  sync.Mutex
	got bytes.Buffer
}

func (c *recordConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got.Write(p)
}
func (c *recordConn) Close() error                    { return nil }
func (c *recordConn) SetReadDeadline(time.Time) error { return nil }

// runUp runs r.up and ends the test only after it returns: a reader left over
// reads the next test's sieveAfterLastPiece. A test that stops inside the
// resume ends it first, or the reader waits in completed for ever (#3084).
func runUp(t *testing.T, r *sieveResumable, rd *bufio.Reader) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.up(rd) //nolint:errcheck
	}()
	t.Cleanup(func() {
		r.mu.Lock()
		r.resuming = false
		r.cond.Broadcast()
		r.mu.Unlock()
		<-done
	})
}

// upWaits says the client reader waits in completed for the resume to end.
func upWaits() bool {
	return waitsIn("(*sieveResumable).completed", "sync.(*Cond).Wait")
}

// Held during a resume, a command with a literal stops the reading until
// the resume ends, so the bytes held stay one command's (§6).
func TestAHeldLiteralStopsTheReadingUntilTheResume(t *testing.T) {
	leg := &recordConn{}
	cli, _ := net.Pipe()
	defer cli.Close()
	r := &sieveResumable{s: &Server{opts: Options{ResumeHeldCommands: 4, SieveMaxScriptSize: 64}}, client: cli, conn: leg, track: true}
	r.cond = sync.NewCond(&r.mu)
	r.resuming = true
	pr, pw := io.Pipe()
	runUp(t, r, bufio.NewReader(pr))
	defer pw.Close()
	io.WriteString(pw, "PUTSCRIPT \"a\" {6+}\r\nkeep;\n\r\n") //nolint:errcheck
	deadline := time.Now().Add(5 * time.Second)
	for !upWaits() {
		if time.Now().After(deadline) {
			t.Fatal("the reader went on reading during the resume")
		}
		runtime.Gosched()
	}
	r.mu.Lock()
	held := len(r.held)
	r.resuming = false
	r.held = nil
	r.cond.Broadcast()
	r.mu.Unlock()
	if held != 1 {
		t.Fatalf("%d commands held, want 1", held)
	}
	io.WriteString(pw, "NOOP\r\n") //nolint:errcheck
	for time.Now().Before(deadline) {
		leg.mu.Lock()
		sent := leg.got.String()
		leg.mu.Unlock()
		if sent == "NOOP\r\n" {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("the command after the resume did not reach the backend")
}

// The switch false: no multiplexed stream, no resume; a break ends the
// session as before.
func TestManageSieveSurvivalOffIsThePlainProxy(t *testing.T) {
	plain := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		if pre.Mux || pre.Snap {
			t.Errorf("preamble %v: want neither MUX nor SNAP", pre)
		}
		io.WriteString(c, "\"IMPLEMENTATION\" \"yarilo ManageSieve\"\r\nOK \"ready\"\r\n") //nolint:errcheck
		rd.ReadString('\n')                                                                //nolint:errcheck
	}
	backend, _ := scriptedBackends(t, plain)
	a := &resumeAuth{ticket: "t1"}
	c := sieveLogin(t, sieveServer(t, backend, a.start(t), false))
	c.send("NOOP")
	if rest, _ := c.closed(); strings.Contains(rest, "BYE") {
		t.Errorf("client got %q, want the close alone", rest)
	}
	if n := a.resumes.Load(); n != 0 {
		t.Errorf("%d RESUME asked, want none", n)
	}
}

// A backend-removed kick between replies moves the session at once: the
// next command is answered by the new backend.
func TestARemovedBackendIsLeftBetweenReplies(t *testing.T) {
	got := make(chan string, 1)
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		sieveGreet(t, c)
		readSieveCmd(t, rd)
		sieveAnswer(t, c, "OK\r\n")
		readSieveCmd(t, rd) // the leg is closed by the leave
	}
	backend, _ := scriptedBackends(t, first, secondLeg(got, "OK \"b\"\r\n", 1))
	auth := (&resumeAuth{ticket: "t1"}).start(t)
	s := sieveServer(t, backend, auth, true)
	c := sieveLogin(t, s)
	c.send("NOOP")
	c.reply()
	s.kickUser("alice", "backend-removed", "")
	c.send("NOOP")
	if r := c.reply(); len(r) != 1 || r[0] != `OK "b"` {
		t.Errorf("reply %q, want the new backend's", r)
	}
	if g := <-got; g != "NOOP\r\n" {
		t.Errorf("new backend got %q", g)
	}
}

// A non-synchronizing rewrite keeps every byte but the literal marks.
func TestNonSyncLiteralsRewritesOnlyTheMarks(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"NOOP\r\n", "NOOP\r\n"},
		{"PUTSCRIPT \"a\" {3}\r\nx{1}\r\n", "PUTSCRIPT \"a\" {3+}\r\nx{1}\r\n"},
		{"PUTSCRIPT \"a\" {3+}\r\nabc\r\n", "PUTSCRIPT \"a\" {3+}\r\nabc\r\n"},
		{"PUTSCRIPT {1}\r\na {2}\r\nbc\r\n", "PUTSCRIPT {1+}\r\na {2+}\r\nbc\r\n"},
	} {
		if got := string(nonSyncLiterals([]byte(tc.in))); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.in, got, tc.want)
		}
	}
}

// A break with LOGOUT in flight ends the session as the client asked: no
// RESUME is asked, and the skip is counted.
func TestALogoutInFlightIsNotResumed(t *testing.T) {
	backend, _ := scriptedBackends(t, firstLeg(0, true, ""))
	a := &resumeAuth{ticket: "t1"}
	before := testutil.ToFloat64(resumeSkipped.WithLabelValues(string(ProtocolManageSieve), "logout"))
	c := sieveLogin(t, sieveServer(t, backend, a.start(t), true))
	c.send("LOGOUT")
	c.closed()
	if n := a.resumes.Load(); n != 0 {
		t.Errorf("%d RESUME asked, want none", n)
	}
	if d := testutil.ToFloat64(resumeSkipped.WithLabelValues(string(ProtocolManageSieve), "logout")) - before; d != 1 {
		t.Errorf("resume_skipped{logout} rose by %v, want 1", d)
	}
}

// A NO and a BYE in one reply, as the backend ends a literal over its bound,
// end the session however the chunks cut the reply: one leg, no RESUME.
func TestAByeThatEndsAReplyIsSeenAcrossChunks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
	}{
		{name: "one chunk", chunks: []string{"NO \"Too long.\"\r\nBYE \"Bye.\"\r\n"}},
		{name: "a chunk a line", chunks: []string{"NO \"Too long.\"\r\n", "BYE \"Bye.\"\r\n"}},
		{name: "cut inside BYE", chunks: []string{"NO \"Too long.\"\r\nB", "YE \"Bye.\"\r\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leg := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
				sieveGreet(t, c)
				rd.ReadString('\n') //nolint:errcheck
				for _, ch := range tc.chunks {
					data(t, c, ch)
				}
				ctl(t, c, loginproto.ControlDone)
				c.Close() //nolint:errcheck
			}
			backend, legs := scriptedBackends(t, leg)
			a := &resumeAuth{ticket: "t1"}
			before := testutil.ToFloat64(resumeSkipped.WithLabelValues(string(ProtocolManageSieve), "bye"))
			c := sieveLogin(t, sieveServer(t, backend, a.start(t), true))
			io.WriteString(c.conn, "PUTSCRIPT \"big\" {1000+}\r\n"+strings.Repeat("#", 500)) //nolint:errcheck
			for _, w := range []string{`NO "Too long."`, `BYE "Bye."`} {
				if r := c.reply(); len(r) != 1 || r[0] != w {
					t.Errorf("reply %q, want %s", r, w)
				}
			}
			if rest, ok := c.closed(); !ok || rest != "" {
				t.Errorf("after BYE: %q, closed %v; want a close", rest, ok)
			}
			if n := legs.Load(); n != 1 {
				t.Errorf("%d backend legs, want 1", n)
			}
			if n := a.resumes.Load(); n != 0 {
				t.Errorf("%d RESUME asked, want none", n)
			}
			if d := testutil.ToFloat64(resumeSkipped.WithLabelValues(string(ProtocolManageSieve), "bye")) - before; d != 1 {
				t.Errorf("resume_skipped{bye} rose by %v, want 1", d)
			}
		})
	}
}

// A script line that starts with BYE is not the reply's end: the session is
// resumed at the next break.
func TestAByeInsideAScriptIsNotTheEnd(t *testing.T) {
	script := "BYE x\r\n"
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		sieveGreet(t, c)
		readSieveCmd(t, rd)
		sieveAnswer(t, c, fmt.Sprintf("{%d}\r\n%s\r\nOK\r\n", len(script), script))
	}
	got := make(chan string, 1)
	backend, legs := scriptedBackends(t, first, secondLeg(got, "OK \"b\"\r\n", 1))
	c := sieveLogin(t, sieveServer(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
	c.send(`GETSCRIPT "a"`)
	want := fmt.Sprintf("{%d}\r\n%s\r\nOK\r\n", len(script), script)
	b := make([]byte, len(want))
	if _, err := io.ReadFull(c.rd, b); err != nil || string(b) != want {
		t.Fatalf("GETSCRIPT: %q, %v; want %q", b, err, want)
	}
	c.send("LISTSCRIPTS")
	if r := c.reply(); len(r) != 1 || r[0] != `OK "b"` {
		t.Errorf("reply %q, want the new backend's OK", r)
	}
	if n := legs.Load(); n != 2 {
		t.Errorf("%d backend legs, want 2", n)
	}
}

// (1) A reply that comes before the reader is done with its command still
// finds the command complete: a pause after NOOP's last piece, NOOP answered,
// a break, and the new backend gets only the client's next command.
func TestAReplyBeforeTheReaderIsDoneTakesItsCommand(t *testing.T) {
	answered, release := make(chan struct{}), make(chan struct{})
	breakNow := make(chan struct{})
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		sieveGreet(t, c)
		readSieveCmd(t, rd)
		sieveAnswer(t, c, "OK\r\n")
		close(answered)
		<-breakNow
	}
	got := make(chan string, 1)
	backend, _ := scriptedBackends(t, first, secondLeg(got, "OK \"b\"\r\n", 1))
	var once sync.Once
	sieveAfterLastPiece = func() { once.Do(func() { <-release }) }
	t.Cleanup(func() { sieveAfterLastPiece = nil })
	c := sieveLogin(t, sieveServer(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
	c.send("NOOP")
	<-answered
	if r := c.reply(); len(r) != 1 || r[0] != "OK" {
		t.Fatalf("NOOP: %q", r)
	}
	close(release)
	close(breakNow)
	c.send("LISTSCRIPTS")
	if r := c.reply(); len(r) != 1 || r[0] != `OK "b"` {
		t.Errorf("reply %q, want the new backend's one OK", r)
	}
	if g := <-got; g != "LISTSCRIPTS\r\n" {
		t.Errorf("new backend got %q first, want LISTSCRIPTS", g)
	}
}

// (2) A command over the bound with no break gets the backend's reply: NOOP
// and a 200 KiB PUTSCRIPT sent together.
func TestACommandOverTheBoundGetsTheBackendsReply(t *testing.T) {
	big := strings.Repeat("#", 200<<10) + "\r\n"
	leg := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		sieveGreet(t, c)
		readSieveCmd(t, rd)
		sieveAnswer(t, c, "OK\r\n")
		readSieveCmd(t, rd)
		sieveAnswer(t, c, "NO (QUOTA/MAXSIZE) \"Script is too large.\"\r\n")
		readSieveCmd(t, rd)
	}
	backend, _ := scriptedBackends(t, leg)
	c := sieveLogin(t, sieveServer(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
	io.WriteString(c.conn, fmt.Sprintf("NOOP\r\nPUTSCRIPT \"big\" {%d+}\r\n%s\r\n", len(big), big)) //nolint:errcheck
	for _, w := range []string{"OK", "NO (QUOTA/MAXSIZE)"} {
		if r := c.reply(); len(r) != 1 || !strings.HasPrefix(r[0], w) {
			t.Errorf("reply %q, want %s", r, w)
		}
	}
}

// (3) A command over the bound, half sent at the break, gets NO (TRYLATER)
// once its last byte is read; the new backend gets none of it.
func TestACommandOverTheBoundCutAtTheBreakIsRefusedWhenRead(t *testing.T) {
	big := strings.Repeat("#", 200<<10) + "\r\n"
	half := 100_000
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		sieveGreet(t, c)
		rd.ReadString('\n')                 //nolint:errcheck
		io.ReadFull(rd, make([]byte, half)) //nolint:errcheck
	}
	got := make(chan string, 1)
	backend, _ := scriptedBackends(t, first, secondLeg(got, "OK\r\n", 1))
	a := &resumeAuth{ticket: "t1", resumed: make(chan struct{}, 1)}
	c := sieveLogin(t, sieveServer(t, backend, a.start(t), true))
	before := testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolManageSieve)))
	io.WriteString(c.conn, fmt.Sprintf("PUTSCRIPT \"big\" {%d+}\r\n%s", len(big), big[:half])) //nolint:errcheck
	<-a.resumed
	// The rest comes after the resume is over, so the read, not the replay,
	// is what answers the command.
	deadline := time.Now().Add(5 * time.Second)
	for testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolManageSieve))) == before {
		if time.Now().After(deadline) {
			t.Fatal("the session was not resumed")
		}
		runtime.Gosched()
	}
	io.WriteString(c.conn, big[half:]+"\r\n") //nolint:errcheck
	if r := c.reply(); len(r) != 1 || !strings.HasPrefix(r[0], "NO (TRYLATER)") {
		t.Fatalf("reply %q, want NO (TRYLATER)", r)
	}
	c.send("NOOP")
	if r := c.reply(); len(r) != 1 || r[0] != "OK" {
		t.Errorf("NOOP: %q", r)
	}
	if g := <-got; g != "NOOP\r\n" {
		t.Errorf("new backend got %q first, want NOOP", g)
	}
}

// (4) A leg that cannot resume keeps nothing: the commands go to the backend
// and none is listed.
func TestAnUntrackedLegKeepsNoCommand(t *testing.T) {
	leg := &recordConn{}
	cli, _ := net.Pipe()
	defer cli.Close()
	r := &sieveResumable{s: &Server{opts: Options{ResumeHeldCommands: 4, SieveMaxScriptSize: 64}}, client: cli, conn: leg}
	r.cond = sync.NewCond(&r.mu)
	sent := "NOOP\r\nPUTSCRIPT \"a\" {7}\r\nkeep;\r\n\r\nLISTSCRIPTS\r\n"
	runUp(t, r, bufio.NewReader(strings.NewReader(sent)))
	deadline := time.Now().Add(5 * time.Second)
	for {
		leg.mu.Lock()
		got := leg.got.String()
		leg.mu.Unlock()
		if got == sent {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the backend got %q, want %q", got, sent)
		}
		runtime.Gosched()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.inflight) != 0 || len(r.held) != 0 {
		t.Errorf("%d in flight, %d held; want none", len(r.inflight), len(r.held))
	}
}

// (5) A refused synchronizing literal ends its command: the client sends no
// literal, its next command reaches the backend as a command, and a break
// after it sends the new backend only the command that follows.
func TestARefusedSynchronizingLiteralEndsTheCommand(t *testing.T) {
	next := make(chan string, 1)
	leg := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		sieveGreet(t, c)
		rd.ReadString('\n') //nolint:errcheck
		sieveAnswer(t, c, "NO (QUOTA/MAXSIZE) \"Script is too large.\"\r\n")
		next <- readSieveCmd(t, rd)
		sieveAnswer(t, c, "OK\r\n")
	}
	got := make(chan string, 1)
	backend, _ := scriptedBackends(t, leg, secondLeg(got, "OK \"b\"\r\n", 1))
	c := sieveLogin(t, sieveServer(t, backend, (&resumeAuth{ticket: "t1"}).start(t), true))
	c.send("PUTSCRIPT \"a\" {100}")
	if r := c.reply(); len(r) != 1 || !strings.HasPrefix(r[0], "NO (QUOTA/MAXSIZE)") {
		t.Fatalf("reply %q", r)
	}
	c.send("NOOP")
	if r := c.reply(); len(r) != 1 || r[0] != "OK" {
		t.Errorf("NOOP: %q", r)
	}
	if g := <-next; g != "NOOP\r\n" {
		t.Errorf("the backend got %q, want NOOP", g)
	}
	c.send("LISTSCRIPTS")
	if r := c.reply(); len(r) != 1 || r[0] != `OK "b"` {
		t.Errorf("reply %q, want the new backend's", r)
	}
	if g := <-got; g != "LISTSCRIPTS\r\n" {
		t.Errorf("new backend got %q first, want LISTSCRIPTS", g)
	}
}

// A command half sent at the break whose rest comes during the resume goes
// to the new backend once, then the next command.
func TestACommandCutAtTheBreakGoesOnOnce(t *testing.T) {
	body := strings.Repeat("#", 20_000) + "\r\n"
	half := 10_000
	put := fmt.Sprintf("PUTSCRIPT \"a\" {%d+}\r\n%s\r\n", len(body), body)
	first := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		sieveGreet(t, c)
		rd.ReadString('\n')                 //nolint:errcheck
		io.ReadFull(rd, make([]byte, half)) //nolint:errcheck
	}
	release := make(chan struct{})
	got := make(chan string, 2)
	b := secondLeg(got, "OK\r\n", 2)
	slow := func(t *testing.T, pre loginproto.Preamble, c net.Conn, rd *bufio.Reader) {
		<-release
		b(t, pre, c, rd)
	}
	backend, _ := scriptedBackends(t, first, slow)
	a := &resumeAuth{ticket: "t1", resumed: make(chan struct{}, 1)}
	s := sieveServer(t, backend, a.start(t), true)
	s.opts.ResumePace = 3 * time.Second
	c := sieveLogin(t, s)
	io.WriteString(c.conn, put[:len(put)-len(body)-2+half]) //nolint:errcheck
	<-a.resumed
	io.WriteString(c.conn, put[len(put)-len(body)-2+half:]) //nolint:errcheck
	deadline := time.Now().Add(5 * time.Second)
	for !upWaits() {
		if time.Now().After(deadline) {
			t.Fatal("the rest was not read during the resume")
		}
		runtime.Gosched()
	}
	close(release)
	if r := c.reply(); len(r) != 1 || r[0] != "OK" {
		t.Fatalf("PUTSCRIPT: %q", r)
	}
	c.send("NOOP")
	if r := c.reply(); len(r) != 1 || r[0] != "OK" {
		t.Errorf("NOOP: %q", r)
	}
	for _, w := range []string{put, "NOOP\r\n"} {
		if g := <-got; g != w {
			t.Errorf("new backend got %.40q, want %.40q", g, w)
		}
	}
}

// A ManageSieve resume that cannot reach its backend tells the director, as
// the login dial does, and gives back the address it tried; a director that
// is down too does not change that.
func TestAManageSieveResumeReportsABackendItCannotReach(t *testing.T) {
	closedAddr := func() string {
		ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close() //nolint:errcheck
		return ln.Addr().String()
	}
	for _, tc := range []struct {
		name        string
		directorUp  bool
		wantReports int32
	}{
		{"director up", true, 1},
		{"director down", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dead := closedAddr()
			var reports int32
			dir := closedAddr()
			if tc.directorUp {
				dir = rerouteStubDirector(t, func() string { return dead }, &reports)
			}
			s := sieveServer(t, dead, (&resumeAuth{ticket: "t1"}).start(t), true)
			s.opts.DirectorAddr, s.opts.LocalIP = dir, "127.0.0.1"
			r := &sieveResumable{s: s, authUser: "alice", sessID: "sid1", ticket: "t1", tag: "managesieve"}
			_, _, addr, reason, err := r.attempt()
			if err == nil {
				t.Fatal("a resume to a closed port connected")
			}
			if addr != dead || reason != "" {
				t.Errorf("attempt gave addr %q, reason %q; want %q and no drop reason", addr, reason, dead)
			}
			if got := atomic.LoadInt32(&reports); got != tc.wantReports {
				t.Errorf("the director got %d unreachable reports, want %d", got, tc.wantReports)
			}
		})
	}
}
