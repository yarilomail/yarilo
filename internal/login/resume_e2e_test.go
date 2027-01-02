package login

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	yauth "github.com/yarilomail/yarilo/v2/internal/auth/client"
	authprotocol "github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/cluster/proto"
	"github.com/yarilomail/yarilo/v2/internal/director"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/managesieve"
	pop3server "github.com/yarilomail/yarilo/v2/internal/pop3"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/authtoken"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// e2ePassdb admits one user.
type e2ePassdb struct{}

func (e2ePassdb) Authenticate(r *authprotocol.Request) (authprotocol.Result, error) {
	if r.Username == "alice@test.com" && r.Password == "pw" {
		return authprotocol.ResultOK, nil
	}
	return authprotocol.ResultFail, nil
}

// LookupPassdb is what RESUME checks the user against, as a new login would.
func (e2ePassdb) LookupPassdb(name string, _ sqlvars.Vars) (*authprotocol.PassdbAnswer, error) {
	if name != "alice@test.com" {
		return nil, nil
	}
	return &authprotocol.PassdbAnswer{Fields: map[string]string{}}, nil
}

// allLive stands in for warden's session list: every session is live. The
// warden is not what this row is about, and it has no in-process server.
type allLive struct{}

func (allLive) Live(string, string) (bool, error) { return true, nil }

// podListener is a backend pod's listener: end closes it and every
// connection it accepted, as the pod's end does.
type podListener struct {
	net.Listener
	mu       sync.Mutex
	ended    bool
	conns    []*podConn
	sessions sync.WaitGroup
	finished chan struct{} // closed by finish
}

func newPodListener(ln net.Listener) *podListener {
	return &podListener{Listener: ln, finished: make(chan struct{})}
}

// podConn's Close is the server's, which comes after the session's last write.
type podConn struct {
	net.Conn
	done func()
}

func (c *podConn) Close() error {
	defer c.done()
	return c.Conn.Close()
}

// Accept reports the listener's end only after finish: a server that left its
// accept loop drops the connections still in their handshake, unclosed.
func (l *podListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			<-l.finished
			return nil, err
		}
		if pc := l.track(c); pc != nil {
			return pc, nil
		}
	}
}

// track counts c as a session, or closes it when the pod has ended.
func (l *podListener) track(c net.Conn) net.Conn {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		c.Close() //nolint:errcheck
		return nil
	}
	l.sessions.Add(1)
	pc := &podConn{Conn: c, done: sync.OnceFunc(l.sessions.Done)}
	l.conns = append(l.conns, pc)
	return pc
}

func (l *podListener) end() {
	l.Listener.Close() //nolint:errcheck
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ended = true
	for _, c := range l.conns {
		c.Conn.Close() //nolint:errcheck
	}
}

// finish ends the pod and returns when its sessions write nothing more.
func (l *podListener) finish() {
	l.end()
	l.sessions.Wait()
	close(l.finished)
}

type e2eStack struct {
	t        *testing.T
	root     string
	login    *Server
	director string
	pods     map[string]*podListener // by backend IP
	// frozen stops a backend answering the login pod without closing a
	// connection, as a pod gone with no FIN (#3048).
	frozen map[string]*atomic.Bool
	// dialGate, when set, runs before a dial to a backend, by IP.
	dialGate func(ip string)
	// hold, when armed, stops a backend's stream to the login pod right
	// after a marker, until released.
	hold *streamHold
}

// streamHold stops a backend's stream after the first marker it carries:
// the frames up to the marker reach the login pod, the rest waits.
type streamHold struct {
	marker  []byte
	mu      sync.Mutex
	armed   bool
	stopped chan struct{} // closed when the stream stopped at the marker
	release chan struct{}
	once    sync.Once
}

func newStreamHold(marker string) *streamHold {
	return &streamHold{marker: []byte(marker), stopped: make(chan struct{}), release: make(chan struct{})}
}

func (h *streamHold) arm() { h.mu.Lock(); h.armed = true; h.mu.Unlock() }

// cut returns how much of p goes on now, and whether the rest waits.
func (h *streamHold) cut(p []byte) (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.armed {
		return len(p), false
	}
	i := bytes.Index(p, h.marker)
	if i < 0 {
		return len(p), false
	}
	h.armed = false
	h.once.Do(func() { close(h.stopped) })
	return i + len(h.marker), true
}

// The stack's directory goes only after the sessions are done with it: a
// session still writing made its removal fail.
func TestAPodFinishesAfterItsSessions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		endedFirst bool
	}{
		{"a running pod", false},
		{"a pod that ended in the test", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			pod := newPodListener(ln)
			accepted, severed, lastWrite := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var wrote atomic.Bool
			go func() {
				c, err := pod.Accept()
				if err != nil {
					t.Error(err)
					return
				}
				close(accepted)
				io.Copy(io.Discard, c) //nolint:errcheck
				close(severed)
				<-lastWrite
				wrote.Store(true)
				c.Close() //nolint:errcheck
			}()
			cli, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close() //nolint:errcheck
			<-accepted
			if tc.endedFirst {
				pod.end()
			}
			go func() { <-severed; close(lastWrite) }()
			pod.finish()
			if !wrote.Load() {
				t.Error("the pod finished before its session's last write")
			}
		})
	}
}

// newE2EStack runs yarilo-auth with resume tickets, a director with two
// backends, two IMAP backends on one store, and a login pod: the real servers
// of each part, in this process (#3043).
func newE2EStack(t *testing.T) *e2eStack {
	t.Helper()
	return newE2EStackWith(t, true, true)
}

// newE2EStackWith is newE2EStack with protocol.imap.session_survival.enabled of the
// login pod as survival, and yarilo-auth issuing resume tickets as tickets;
// the login pod's resume window stays 10 s.
func newE2EStackWith(t *testing.T, survival, tickets bool, mods ...func(*Options)) *e2eStack {
	t.Helper()
	return newE2EStackFor(t, ProtocolIMAP, survival, tickets, mods...)
}

// newE2EStackFor is newE2EStackWith whose pods and login pod speak p.
func newE2EStackFor(t *testing.T, p Protocol, survival, tickets bool, mods ...func(*Options)) *e2eStack {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	listen := func(addr string) net.Listener {
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
		if err != nil {
			t.Fatalf("listen %s: %v", addr, err)
		}
		t.Cleanup(func() { ln.Close() }) //nolint:errcheck
		return ln
	}

	authLn := listen("127.0.0.1:0")
	tokens := authtoken.New(time.Hour)
	t.Cleanup(tokens.Close)
	authOpts := []authprotocol.ServerOption{authprotocol.WithTokenStore(tokens)}
	if tickets {
		authOpts = append(authOpts, authprotocol.WithResume([]byte("e2e-key"), allLive{}, "imap", "pop3", "managesieve"))
	}
	auth := authprotocol.NewServer([]authprotocol.Passdb{e2ePassdb{}}, authOpts...)
	go auth.Serve(ctx, authLn) //nolint:errcheck
	authAddr := authLn.Addr().String()

	root := t.TempDir()
	dir := director.NewWithOptions(director.Options{Times: director.ConfigTimes(config.Defaults()), Limits: director.ConfigLimits(config.Defaults()),
		PingInterval: 24 * time.Hour, PingTimeout: 10 * time.Second, UserExpire: 15 * time.Minute, DomainExpire: 15 * time.Minute,
		DomainRebalanceInterval: time.Minute, UserKillTimeout: 15 * time.Second})
	st := &e2eStack{t: t, root: root, pods: map[string]*podListener{}, frozen: map[string]*atomic.Bool{}}
	// Registered after root's own cleanup, so it runs before the removal.
	t.Cleanup(func() {
		for _, pod := range st.pods {
			pod.finish()
		}
	})
	// The director keys a backend by its IP, and a host has one loopback
	// address: the pods take names in the ring, and the login's dial goes
	// from the name to the pod's port.
	podAt := map[string]string{}
	real := dialBackendFn
	t.Cleanup(func() { dialBackendFn = real })
	dialBackendFn = func(addr string, tlsCfg *tls.Config, deadline time.Time, ut time.Duration) (net.Conn, error) {
		ip, _, _ := net.SplitHostPort(addr)
		if st.dialGate != nil {
			st.dialGate(ip)
		}
		if podAt[ip] != "" {
			addr = podAt[ip]
		}
		c, err := real(addr, tlsCfg, deadline, ut)
		if err != nil || st.frozen[ip] == nil {
			return c, err
		}
		return &freezeConn{Conn: c, frozen: st.frozen[ip], closed: make(chan struct{}), hold: st.hold}, nil
	}
	for _, ip := range []string{"10.255.0.1", "10.255.0.2"} {
		pod := newPodListener(listen("127.0.0.1:0"))
		st.frozen[ip] = new(atomic.Bool)
		podAt[ip] = pod.Addr().String()
		st.pods[ip] = pod
		if p == ProtocolManageSieve {
			srv := managesieve.New(managesieve.Options{
				Config:              config.Defaults().Protocol.ManageSieve,
				Resolver:            &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
				MaxScriptSize:       64 << 10,
				AuthAddr:            authAddr,
				AuthClient:          yauth.OptionsFrom(config.Defaults().AuthClient),
				PreambleReadTimeout: 5 * time.Second,
			})
			go srv.ServeManageSieve(ctx, pod) //nolint:errcheck
		} else if p == ProtocolPOP3 {
			srv := pop3server.New(pop3server.Options{
				Mailbox:             maildir.New(),
				Index:               file.New(),
				Resolver:            &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
				ResumeStateMaxSize:  64 << 10,
				AuthAddr:            authAddr,
				AuthClient:          yauth.OptionsFrom(config.Defaults().AuthClient),
				PreambleReadTimeout: 5 * time.Second,
				IdleTimeout:         time.Duration(config.Defaults().Protocol.POP3.IdleTimeout) * time.Second,
				MaxBadCommands:      config.Defaults().Protocol.POP3.MaxBadCommands,
			})
			go srv.Serve(pod) //nolint:errcheck
		} else {
			srv := imapserver.New(imapserver.Options{
				Mailbox:             maildir.New(),
				Index:               file.New(),
				Resolver:            &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
				ResumeStateMaxSize:  64 << 10,
				AuthAddr:            authAddr,
				AuthClient:          yauth.OptionsFrom(config.Defaults().AuthClient),
				PreambleReadTimeout: 5 * time.Second,
			})
			go srv.Serve(pod) //nolint:errcheck
		}
		dir.AddBackend(ip, pod.Addr().(*net.TCPAddr).Port, "", 100)
	}
	dirLn := listen("127.0.0.1:0")
	go dir.Serve(ctx, dirLn) //nolint:errcheck
	st.director = dirLn.Addr().String()

	opts := Options{
		Protocol:            p,
		SieveMaxScriptSize:  64 << 10,
		AuthAddr:            authAddr,
		AuthClient:          yauth.OptionsFrom(config.Defaults().AuthClient),
		DirectorAddr:        st.director,
		LocalIP:             "127.0.0.1",
		SessionSurvival:     survival,
		BackendResumeWindow: 10 * time.Second,
		ResumePace:          50 * time.Millisecond,
		ResumeHeldCommands:  4,
	}
	for _, m := range mods {
		m(&opts)
	}
	st.login = newServer(t, opts)
	go st.login.Watch(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st.login.watchMu.RLock()
		up := st.login.watch != nil
		st.login.watchMu.RUnlock()
		if up {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the login pod does not watch the director")
	return nil
}

type e2eClient struct {
	t    *testing.T
	conn net.Conn
	rd   *bufio.Reader
}

func (st *e2eStack) client() *e2eClient {
	st.t.Helper()
	srv, cli := pipePair(st.t)
	startSession(st.t, st.login, srv)
	cli.SetDeadline(time.Now().Add(20 * time.Second)) //nolint:errcheck
	c := &e2eClient{t: st.t, conn: cli, rd: bufio.NewReader(cli)}
	c.line() // greeting
	c.send("a1 LOGIN alice@test.com pw")
	if r := c.reply("a1"); !strings.Contains(r, "a1 OK") {
		st.t.Fatalf("LOGIN: %q", r)
	}
	return c
}

func (c *e2eClient) send(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.conn, line+"\r\n"); err != nil {
		c.t.Fatalf("client write: %v", err)
	}
}

func (c *e2eClient) line() string {
	c.t.Helper()
	l, err := c.rd.ReadString('\n')
	if err != nil {
		c.t.Fatalf("client read: %v (got %q)", err, l)
	}
	return l
}

// reply reads up to the tagged line of tag and returns what it read.
func (c *e2eClient) reply(tag string) string {
	c.t.Helper()
	var b strings.Builder
	for {
		l := c.line()
		b.WriteString(l)
		if strings.HasPrefix(l, tag+" ") {
			return b.String()
		}
	}
}

// remove takes ip out of the ring the way a backend pod that ends does: its
// registration says BACKEND-DOWN, then the pod's connections close.
func (st *e2eStack) remove(ip string) {
	st.t.Helper()
	c, err := proto.Dial(st.director, ip, 0, 5*time.Second)
	if err != nil {
		st.t.Fatalf("dial director: %v", err)
	}
	defer c.Close() //nolint:errcheck
	if err := c.BackendDown(ip); err != nil {
		st.t.Fatalf("BACKEND-DOWN: %v", err)
	}
}

// backendOf is the IP the director routes alice to now.
func (st *e2eStack) backendOf() string {
	st.t.Helper()
	addr, err := st.login.directorLookup("alice@test.com", "")
	if err != nil {
		st.t.Fatalf("lookup: %v", err)
	}
	ip, _, _ := net.SplitHostPort(addr)
	return ip
}

func resumedNow() float64 {
	return testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolIMAP)))
}

// resumedAfter waits for a session to move past before and returns how many
// moved; the kick reaches the login pod after BACKEND-DOWN returns (#3123).
func resumedAfter(before float64) float64 {
	deadline := time.Now().Add(5 * time.Second)
	for resumedNow() == before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return resumedNow() - before
}

// When the director removes the backend of a resumable session, the session
// is not kicked: it leaves the backend and goes on with the next one. An IDLE
// session stays open across the move and sees the next message (#3043).
func TestASessionOutlivesTheRemovalOfItsBackend(t *testing.T) {
	st := newE2EStack(t)
	c := st.client()
	c.send("s1 SELECT INBOX")
	if r := c.reply("s1"); !strings.Contains(r, "s1 OK") {
		t.Fatalf("SELECT: %q", r)
	}
	c.send("i1 IDLE")
	if l := c.line(); !strings.HasPrefix(l, "+") {
		t.Fatalf("IDLE: %q", l)
	}
	before := resumedNow()
	old := st.backendOf()
	st.remove(old)
	st.pods[old].end()

	c.send("DONE")
	if r := c.reply("i1"); !strings.Contains(r, "i1 OK") {
		t.Fatalf("the IDLE did not end with OK across the move: %q", r)
	}
	if got := resumedNow() - before; got != 1 {
		t.Fatalf("sessions resumed %v, want 1", got)
	}
	if now := st.backendOf(); now == old {
		t.Fatalf("the director still routes to the removed backend %s", old)
	}
	msg := "From: a@test.com\r\nSubject: after the move\r\n\r\nhello\r\n"
	c.send(fmt.Sprintf("a2 APPEND INBOX {%d}", len(msg)))
	if l := c.line(); !strings.HasPrefix(l, "+") {
		t.Fatalf("APPEND: %q", l)
	}
	if _, err := io.WriteString(c.conn, msg+"\r\n"); err != nil {
		t.Fatal(err)
	}
	r := c.reply("a2")
	if !strings.Contains(r, "a2 OK") {
		t.Fatalf("APPEND after the move: %q", r)
	}
	c.send("n1 NOOP")
	if r += c.reply("n1"); !strings.Contains(r, "* 1 EXISTS") {
		t.Fatalf("the message is not seen after the move: %q", r)
	}
}

// A command in flight when the director removes the backend ends on that
// backend, and the session then leaves it: the next command is answered by
// the next backend (#3043).
func TestACommandInFlightAtTheRemovalEnds(t *testing.T) {
	st := newE2EStack(t)
	c := st.client()
	c.send("s1 SELECT INBOX")
	if r := c.reply("s1"); !strings.Contains(r, "s1 OK") {
		t.Fatalf("SELECT: %q", r)
	}
	before := resumedNow()
	old := st.backendOf()
	c.send("f1 FETCH 1:* (FLAGS)")
	st.remove(old)
	if r := c.reply("f1"); !strings.Contains(r, "f1 OK") {
		t.Fatalf("the FETCH in flight at the removal: %q", r)
	}
	// A kick that came after f1 found the session quiet: it leaves when the
	// pod ends, and a command sent before that waits for the move.
	c.send("n1 NOOP")
	st.pods[old].end()
	if r := c.reply("n1"); !strings.Contains(r, "n1 OK") {
		t.Fatalf("NOOP across the move: %q", r)
	}
	if got := resumedNow() - before; got != 1 {
		t.Fatalf("sessions resumed %v, want 1", got)
	}
}

// A quiet session leaves a removed backend at once, while that backend still
// runs: an IDLE is on the next backend before the first one ends, and a
// command sent after the removal is answered without waiting for that end
// (#3043).
func TestAQuietSessionLeavesARemovedBackendThatStillRuns(t *testing.T) {
	st := newE2EStack(t)
	c := st.client()
	c.send("s1 SELECT INBOX")
	if r := c.reply("s1"); !strings.Contains(r, "s1 OK") {
		t.Fatalf("SELECT: %q", r)
	}
	c.send("i1 IDLE")
	if l := c.line(); !strings.HasPrefix(l, "+") {
		t.Fatalf("IDLE: %q", l)
	}
	before := resumedNow()
	old := st.backendOf()
	st.remove(old)
	if got := resumedAfter(before); got != 1 {
		t.Fatalf("sessions resumed %v while the removed backend runs, want 1", got)
	}
	c.send("DONE")
	if r := c.reply("i1"); !strings.Contains(r, "i1 OK") {
		t.Fatalf("DONE after the move: %q", r)
	}
	c.send("n1 NOOP")
	if r := c.reply("n1"); !strings.Contains(r, "n1 OK") {
		t.Fatalf("NOOP after the removal: %q", r)
	}
}

// closed says the client's connection ends within d, whatever it reads
// before the end.
func (c *e2eClient) closed(d time.Duration) bool {
	c.t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(d)) //nolint:errcheck
	for {
		if _, err := c.rd.ReadString('\n'); err != nil {
			var ne net.Error
			return !errors.As(err, &ne) || !ne.Timeout()
		}
	}
}

// protocol.imap.session_survival.enabled false with a resume window of 10 s works as
// before session survival: a backend-removed kick closes an IDLE session, and
// so does the end of its backend pod, before the director drops it; nothing
// is resumed. With the switch on the same session goes on in both.
func TestSessionSurvivalOffEndsTheSessionWithItsBackend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		survival bool
		tickets  bool // yarilo-auth issues resume tickets
		kick     bool // the director removes the backend; else only the pod ends
	}{
		{"on, kick", true, true, true},
		{"off, kick", false, false, true},
		{"on, pod ends", true, true, false},
		{"off, pod ends", false, false, false},
		// The login pod's switch alone: yarilo-auth still issues tickets.
		{"off in the login pod, kick", false, true, true},
		{"off in the login pod, pod ends", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newE2EStackWith(t, tc.survival, tc.tickets)
			c := st.client()
			c.send("s1 SELECT INBOX")
			if r := c.reply("s1"); !strings.Contains(r, "s1 OK") {
				t.Fatalf("SELECT: %q", r)
			}
			c.send("i1 IDLE")
			if l := c.line(); !strings.HasPrefix(l, "+") {
				t.Fatalf("IDLE: %q", l)
			}
			before := resumedNow()
			old := st.backendOf()
			if tc.kick {
				st.remove(old)
			} else {
				st.pods[old].end()
			}
			if !tc.survival {
				if !c.closed(5 * time.Second) {
					t.Fatal("the session outlived its backend with session survival off")
				}
				if got := resumedNow() - before; got != 0 {
					t.Fatalf("sessions resumed %v with session survival off, want 0", got)
				}
				return
			}
			if tc.kick {
				// The backend still runs: DONE sent before the kick arrives would be answered there.
				if got := resumedAfter(before); got != 1 {
					t.Fatalf("sessions resumed %v after the kick, want 1", got)
				}
			} else {
				// The resume needs the director to name another backend.
				st.remove(old)
			}
			c.send("DONE")
			if r := c.reply("i1"); !strings.Contains(r, "i1 OK") {
				t.Fatalf("DONE: %q", r)
			}
			if got := resumedNow() - before; got != 1 {
				t.Fatalf("sessions resumed %v, want 1", got)
			}
		})
	}
}

// freezeConn is a login pod's connection to a backend that, once frozen,
// takes every write and answers nothing until the login pod closes it or the
// read deadline passes, as a pod gone with no FIN.
type freezeConn struct {
	net.Conn
	frozen      *atomic.Bool
	once        sync.Once
	closed      chan struct{}
	deadline    atomic.Pointer[time.Time]
	hold        *streamHold
	held        []byte
	waitRelease bool
}

func (c *freezeConn) SetDeadline(t time.Time) error {
	c.deadline.Store(&t)
	return c.Conn.SetDeadline(t)
}

func (c *freezeConn) SetReadDeadline(t time.Time) error {
	c.deadline.Store(&t)
	return c.Conn.SetReadDeadline(t)
}

func (c *freezeConn) Read(p []byte) (int, error) {
	if c.frozen.Load() {
		var after <-chan time.Time
		if d := c.deadline.Load(); d != nil && !d.IsZero() {
			timer := time.NewTimer(time.Until(*d))
			defer timer.Stop()
			after = timer.C
		}
		select {
		case <-c.closed:
			return 0, net.ErrClosed
		case <-after:
			return 0, os.ErrDeadlineExceeded
		}
	}
	if c.waitRelease {
		select {
		case <-c.hold.release:
		case <-c.closed:
			return 0, net.ErrClosed
		}
		c.waitRelease = false
	}
	if len(c.held) > 0 {
		n := copy(p, c.held)
		c.held = c.held[n:]
		return n, nil
	}
	n, err := c.Conn.Read(p)
	if c.hold == nil || n == 0 {
		return n, err
	}
	keep, wait := c.hold.cut(p[:n])
	if wait {
		// The frames up to the marker go on; the next Read waits.
		c.held = append([]byte(nil), p[keep:n]...)
		c.waitRelease = true
	}
	return keep, err
}

func (c *freezeConn) Write(p []byte) (int, error) {
	if c.frozen.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *freezeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// A backend that stops answering without closing a connection, a FETCH in
// flight on it, and a backend-removed kick: the leg is closed
// login.backend_leave_wait after the kick, counted, and the FETCH is answered
// by the next backend, not at a TCP timeout. A second kick does not move that
// deadline: it is one from the first kick, so the reply comes before a timer
// started again by the second kick could end (#3048).
func TestACommandInFlightOnAFrozenRemovedBackendIsAnsweredAfterTheLeaveWait(t *testing.T) {
	const wait = 2 * time.Second
	for _, tc := range []struct {
		name       string
		secondKick time.Duration // 0: one kick
		bound      time.Duration // the reply comes before this, from the first kick
	}{
		// The client's read deadline is 20 s: a wait for the TCP timeout fails.
		{"one kick", 0, 10 * time.Second},
		// A timer started again would end at 3.6 s.
		{"a second kick within the wait", 1600 * time.Millisecond, 3400 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newE2EStackWith(t, true, true, func(o *Options) { o.BackendLeaveWait = wait })
			c := st.client()
			c.send("s1 SELECT INBOX")
			if r := c.reply("s1"); !strings.Contains(r, "s1 OK") {
				t.Fatalf("SELECT: %q", r)
			}
			before := resumedNow()
			closed := testutil.ToFloat64(leaveWaitClosed.WithLabelValues(string(ProtocolIMAP)))
			old := st.backendOf()
			st.frozen[old].Store(true)
			c.send("f1 FETCH 1:* (FLAGS)")
			// The frozen backend took the FETCH; it never answers it.
			time.Sleep(100 * time.Millisecond)
			start := time.Now()
			st.remove(old)
			if tc.secondKick > 0 {
				time.AfterFunc(tc.secondKick, func() {
					st.login.kickUser("alice@test.com", proto.KickBackendRemoved, old)
				})
			}
			r := c.reply("f1")
			took := time.Since(start)
			if !strings.Contains(r, "f1 OK") {
				t.Fatalf("the FETCH in flight: %q", r)
			}
			if took < wait {
				t.Errorf("answered %v after the kick, before the %v leave wait", took, wait)
			}
			if took >= tc.bound {
				t.Errorf("answered %v after the kick, want before %v", took, tc.bound)
			}
			if got := resumedNow() - before; got != 1 {
				t.Fatalf("sessions resumed %v, want 1", got)
			}
			if got := testutil.ToFloat64(leaveWaitClosed.WithLabelValues(string(ProtocolIMAP))) - closed; got != 1 {
				t.Errorf("legs closed at the end of the leave wait %v, want 1", got)
			}
			if now := st.backendOf(); now == old {
				t.Fatalf("the director still routes to the removed backend %s", old)
			}
		})
	}
}

// attachedHandshake says a login waits for its backend's greeting.
func (s *Server) attachedHandshake() bool {
	s.hsMu.Lock()
	defer s.hsMu.Unlock()
	for h := range s.handshakes {
		h.mu.Lock()
		on := h.conn != nil
		h.mu.Unlock()
		if on {
			return true
		}
	}
	return false
}

// knowsRemoved says a handshake has heard of the removal of ip.
func (s *Server) knowsRemoved(ip string) bool {
	s.hsMu.Lock()
	defer s.hsMu.Unlock()
	for h := range s.handshakes {
		if h.wasRemoved(ip + ":0") {
			return true
		}
	}
	return false
}

// rawClient connects a client and reads the greeting, with no LOGIN.
func (st *e2eStack) rawClient() *e2eClient {
	st.t.Helper()
	srv, cli := pipePair(st.t)
	startSession(st.t, st.login, srv)
	cli.SetDeadline(time.Now().Add(20 * time.Second)) //nolint:errcheck
	c := &e2eClient{t: st.t, conn: cli, rd: bufio.NewReader(cli)}
	c.line()
	return c
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func handshakeOpts(proxyTimeout time.Duration) func(*Options) {
	return func(o *Options) {
		o.ProxyTimeout = proxyTimeout
		o.TransientRetries = config.Defaults().Login.TransientRetries
		o.TransientReloginCap = config.Defaults().Login.TransientReloginCap
	}
}

// A LOGIN whose backend takes the connection and never greets, and that the
// director then removes, goes on to the next backend well before
// login_proxy_timeout: for a first login of the user and for one whose user
// has another session on that backend (#3049).
func TestALoginInTheHandshakeOfARemovedBackendGoesOnToTheNext(t *testing.T) {
	const proxyTimeout = 10 * time.Second
	for _, tc := range []struct {
		name  string
		other bool // the user has a session on the backend already
	}{
		{"first login of the user", false},
		{"another session of the user on that backend", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newE2EStackWith(t, true, true, handshakeOpts(proxyTimeout))
			if tc.other {
				c0 := st.client()
				c0.send("s0 SELECT INBOX")
				c0.reply("s0")
			}
			old := st.backendOf()
			st.frozen[old].Store(true)
			before := testutil.ToFloat64(handshakesRemoved.WithLabelValues(string(ProtocolIMAP)))
			c := st.rawClient()
			c.send("a1 LOGIN alice@test.com pw")
			waitFor(t, "the LOGIN to wait for a greeting", st.login.attachedHandshake)
			start := time.Now()
			st.remove(old)
			r := c.reply("a1")
			took := time.Since(start)
			if !strings.Contains(r, "a1 OK") {
				t.Fatalf("LOGIN after the removal: %q", r)
			}
			if took >= proxyTimeout/2 {
				t.Errorf("LOGIN answered %v after the removal, want well before the %v proxy timeout", took, proxyTimeout)
			}
			if got := testutil.ToFloat64(handshakesRemoved.WithLabelValues(string(ProtocolIMAP))) - before; got != 1 {
				t.Errorf("handshakes ended by the removal %v, want 1", got)
			}
			if now := st.backendOf(); now == old {
				t.Fatalf("the director still routes to the removed backend %s", old)
			}
			c.send("n1 NOOP")
			if r := c.reply("n1"); !strings.Contains(r, "n1 OK") {
				t.Fatalf("NOOP on the next backend: %q", r)
			}
		})
	}
}

// The LOOKUP has answered with the backend, and the director removes it
// before the dial: the login does not dial the removed backend's address and
// takes the next one (#3049).
func TestARemovalAfterTheLookupAnswerIsNotLost(t *testing.T) {
	const proxyTimeout = 10 * time.Second
	st := newE2EStackWith(t, true, true, handshakeOpts(proxyTimeout))
	old := st.backendOf()
	st.frozen[old].Store(true)
	var once sync.Once
	release := make(chan struct{})
	gated := make(chan struct{})
	st.dialGate = func(ip string) {
		if ip == old {
			once.Do(func() { close(gated); <-release })
		}
	}
	c := st.rawClient()
	c.send("a1 LOGIN alice@test.com pw")
	select {
	case <-gated:
	case <-time.After(5 * time.Second):
		t.Fatal("the LOGIN never dialled the backend the LOOKUP named")
	}
	start := time.Now()
	st.remove(old)
	waitFor(t, "the handshake to hear of the removal", func() bool { return st.login.knowsRemoved(old) })
	close(release)
	r := c.reply("a1")
	if !strings.Contains(r, "a1 OK") {
		t.Fatalf("LOGIN: %q", r)
	}
	if took := time.Since(start); took >= proxyTimeout/2 {
		t.Errorf("LOGIN answered %v after the removal, want well before the %v proxy timeout", took, proxyTimeout)
	}
}

// oldDirector stands between a login pod and the director and drops the
// RING-CHANGE down lines: a login on a replica of an earlier build that did
// not remove the backend itself hears of no removal.
func oldDirector(t *testing.T, target string) string {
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
			d, err := new(net.Dialer).DialContext(t.Context(), "tcp", target)
			if err != nil {
				c.Close() //nolint:errcheck
				continue
			}
			go func() { _, _ = io.Copy(d, c); d.Close() }() //nolint:errcheck
			go func() {
				defer c.Close() //nolint:errcheck
				rd := bufio.NewReader(d)
				for {
					l, err := rd.ReadString('\n')
					if err != nil {
						return
					}
					if _, down := ringDownIP(strings.TrimRight(l, "\n")); down {
						continue
					}
					if _, err := io.WriteString(c, l); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// A login pod of this build on a director replica that sends no RING-CHANGE
// down, as one of an earlier build that did not remove the backend, works as
// before: the LOGIN on the removed backend ends at
// login_proxy_timeout with the service unavailable, and the next LOGIN goes
// to the next backend.
func TestALoginWithAnOlderDirectorWaitsAsBefore(t *testing.T) {
	const proxyTimeout = 2 * time.Second
	st := newE2EStackWith(t, true, true, handshakeOpts(proxyTimeout), func(o *Options) {
		o.DirectorAddr = oldDirector(t, o.DirectorAddr)
	})
	old := st.backendOf()
	st.frozen[old].Store(true)
	c := st.rawClient()
	start := time.Now()
	c.send("a1 LOGIN alice@test.com pw")
	waitFor(t, "the LOGIN to wait for a greeting", st.login.attachedHandshake)
	st.remove(old)
	r := c.reply("a1")
	took := time.Since(start)
	if !strings.Contains(r, "a1 NO") || !strings.Contains(r, "UNAVAILABLE") {
		t.Fatalf("LOGIN with an older director: %q, want NO [UNAVAILABLE]", r)
	}
	if took < proxyTimeout {
		t.Errorf("LOGIN answered %v after it was sent, before the %v proxy timeout", took, proxyTimeout)
	}
	c.send("a2 LOGIN alice@test.com pw")
	if r := c.reply("a2"); !strings.Contains(r, "a2 OK") {
		t.Fatalf("the next LOGIN: %q", r)
	}
}

// A backend-removed kick that comes while the backend's view of the folder is
// open, an EXPUNGE in flight: after the tagged reply the session does not
// leave where the view is still open, which it could not resume from; it
// leaves when the snapshot closes the view, within the leave wait, and goes
// on on the next backend (#3053).
func TestARemovalWithTheViewOpenWaitsForTheViewToClose(t *testing.T) {
	const wait = 3 * time.Second
	st := newE2EStackWith(t, true, true, func(o *Options) { o.BackendLeaveWait = wait })
	st.hold = newStreamHold(loginproto.ControlView)
	c := st.client()
	c.send("s1 SELECT INBOX")
	if r := c.reply("s1"); !strings.Contains(r, "s1 OK") {
		t.Fatalf("SELECT: %q", r)
	}
	msg := "From: a@test.com\r\nSubject: to expunge\r\n\r\nhello\r\n"
	c.send(fmt.Sprintf("a1 APPEND INBOX {%d}", len(msg)))
	if l := c.line(); !strings.HasPrefix(l, "+") {
		t.Fatalf("APPEND: %q", l)
	}
	if _, err := io.WriteString(c.conn, msg+"\r\n"); err != nil {
		t.Fatal(err)
	}
	if r := c.reply("a1"); !strings.Contains(r, "a1 OK") {
		t.Fatalf("APPEND: %q", r)
	}
	c.send("n0 NOOP")
	c.reply("n0")
	c.send("f1 STORE 1 +FLAGS (\\Deleted)")
	if r := c.reply("f1"); !strings.Contains(r, "f1 OK") {
		t.Fatalf("STORE: %q", r)
	}
	dropped := func() float64 {
		return testutil.ToFloat64(sessionsDropped.WithLabelValues(string(ProtocolIMAP), "view_open"))
	}
	closed := func() float64 { return testutil.ToFloat64(leaveWaitClosed.WithLabelValues(string(ProtocolIMAP))) }
	before, droppedBefore, closedBefore := resumedNow(), dropped(), closed()
	old := st.backendOf()

	st.hold.arm()
	c.send("e1 EXPUNGE")
	select {
	case <-st.hold.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the backend never opened a view for the EXPUNGE")
	}
	left := make(chan struct{})
	st.login.sessMu.Lock()
	sess := st.login.sessions["alice@test.com"][0]
	leave := sess.leave
	sess.leave = func() bool { ok := leave(); close(left); return ok }
	st.login.sessMu.Unlock()
	st.remove(old)
	select { // the kick reached the session while its view is open
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("the removal never reached the session")
	}
	close(st.hold.release)

	if r := c.reply("e1"); !strings.Contains(r, "* 1 EXPUNGE") || !strings.Contains(r, "e1 OK") {
		t.Fatalf("EXPUNGE across the removal: %q", r)
	}
	c.send("n1 NOOP")
	if r := c.reply("n1"); !strings.Contains(r, "n1 OK") {
		t.Fatalf("NOOP after the removal: %q", r)
	}
	if got := dropped() - droppedBefore; got != 0 {
		t.Fatalf("dropped as view_open %v, want 0", got)
	}
	if got := resumedNow() - before; got != 1 {
		t.Fatalf("sessions resumed %v, want 1", got)
	}
	if got := closed() - closedBefore; got != 0 {
		t.Errorf("legs closed at the end of the leave wait %v, want 0: the view closed in time", got)
	}
	if now := st.backendOf(); now == old {
		t.Fatalf("the director still routes to the removed backend %s", old)
	}
}

// A ManageSieve session outlives the removal of its backend: a script stored
// before it is listed by the next backend after it (docs-internal#652 §8).
func TestAManageSieveSessionOutlivesTheRemovalOfItsBackend(t *testing.T) {
	st := newE2EStackFor(t, ProtocolManageSieve, true, true)
	before := testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolManageSieve)))
	srv, cli := pipePair(t)
	startSession(t, st.login, srv)
	cli.SetDeadline(time.Now().Add(20 * time.Second)) //nolint:errcheck
	c := &sieveClient{t: t, conn: cli, rd: bufio.NewReader(cli)}
	c.reply()
	plain := base64.StdEncoding.EncodeToString([]byte("\x00alice@test.com\x00pw"))
	c.send(`AUTHENTICATE "PLAIN" "` + plain + `"`)
	if r := c.reply(); !strings.HasPrefix(r[len(r)-1], "OK") {
		t.Fatalf("login: %q", r)
	}
	script := "keep;\r\n"
	c.send(fmt.Sprintf("PUTSCRIPT \"moved\" {%d+}\r\n%s", len(script), script))
	if r := c.reply(); !strings.HasPrefix(r[len(r)-1], "OK") {
		t.Fatalf("PUTSCRIPT: %q", r)
	}
	old := st.backendOf()
	st.remove(old)
	st.pods[old].end()
	c.send("LISTSCRIPTS")
	r := c.reply()
	if !strings.HasPrefix(r[len(r)-1], "OK") || !strings.Contains(strings.Join(r, "\n"), `"moved"`) {
		t.Fatalf("LISTSCRIPTS across the move: %q", r)
	}
	if got := testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolManageSieve))) - before; got != 1 {
		t.Fatalf("sessions resumed %v, want 1", got)
	}
	if now := st.backendOf(); now == old {
		t.Fatalf("the director still routes to the removed backend %s", old)
	}
}
