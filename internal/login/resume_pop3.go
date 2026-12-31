package login

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/login/leg"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/lineio"
)

// POP3 session resume (docs-internal#652): the backend sends the listing at
// the login, a MARK before the reply line of each command that sets one, and
// DONE after each reply. A command's marks enter the snapshot at its DONE, so
// a command in flight at a break is sent again and sets them again (§5); a
// RETR or TOP cut in its body goes on from where the client is.

const pop3Unavailable = "-ERR [SYS/TEMP] Server unavailable, try again later.\r\n"

// dropLock is a resume the session lock of another session refuses (§4.2).
const dropLock = "lock"

// pop3Cmd is one client command line on its way through the pod.
type pop3Cmd struct {
	name string
	raw  []byte
	// held says it arrived while a resume ran and never reached a backend.
	held bool
}

// pop3Resumable is a POP3 session whose backend leg can be replaced.
type pop3Resumable struct {
	s      *Server
	sess   *liveSession
	log    *slog.Logger
	client net.Conn

	authUser, sessID, tag, clientIP, localIP, ticket string

	// wmu orders the writes to the backend: held commands go before the ones
	// that follow them.
	wmu sync.Mutex
	cmu sync.Mutex

	mu       sync.Mutex
	conn     net.Conn
	demux    *loginproto.Demux
	resuming bool
	ended    bool
	inflight []*pop3Cmd
	held     []*pop3Cmd

	// track says this leg can be resumed from: a ticket, RESUME-OK and a listing.
	track      bool
	legOK      atomic.Bool
	leaving    atomic.Bool
	leaveTimer *time.Timer
	quietMu    sync.Mutex
	quiet      bool

	// What follows belongs to the backend-to-client goroutine.
	canResume bool
	snap      *loginproto.POP3Snapshot
	// pending are the marks of the reply in progress, for the snapshot at DONE.
	pending  []string
	midReply bool
	// replied counts the bytes of the reply in progress the client has.
	replied int64
	// quitDone says a QUIT was answered, and endedBy is the reason of the
	// backend's END: the session is over, not broken.
	quitDone bool
	endedBy  string
}

func (s *Server) proxyPOP3Resumable(clientRd *bufio.Reader, client net.Conn, bs *backendSession, sess *liveSession, est *established, log *slog.Logger) {
	r := &pop3Resumable{s: s, sess: sess, log: log, client: client, authUser: est.user, sessID: sess.id, tag: est.tag,
		clientIP: est.clientIP, localIP: est.localIP, ticket: est.ticket, conn: bs.conn, demux: bs.demux,
		canResume: bs.canResume}
	if bs.canResume && len(bs.listing) > 0 {
		snap, err := loginproto.DecodePOP3Snapshot(bs.listing)
		if err != nil {
			log.Warn("login: POP3 listing does not decode; the session is not resumable", "user", est.user, "session", sess.id, "err", err)
		}
		r.snap = snap
	}
	r.track = r.canResume && r.snap != nil && est.ticket != ""
	r.legOK.Store(r.track)
	s.sessMu.Lock()
	sess.leave = r.leave
	s.sessMu.Unlock()
	defer func() {
		s.sessMu.Lock()
		sess.leave = nil
		s.sessMu.Unlock()
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := r.pump(); err != nil && !errors.Is(err, io.EOF) {
			log.Debug("login: backend leg ended", "err", err)
		}
		r.end()
		halfClose(client)
	}()
	err := r.up(clientRd)
	r.end()
	if !errors.Is(err, io.EOF) && err != nil {
		log.Debug("login: client leg ended", "err", err)
	}
	<-done
}

// end stops the session: the client is gone, or the session failed.
func (r *pop3Resumable) end() {
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return
	}
	r.ended = true
	conn := r.conn
	r.mu.Unlock()
	if conn != nil {
		conn.Close() //nolint:errcheck
	}
}

// up reads the client's command lines and sends them to the backend of the
// moment, holding them while a resume runs.
func (r *pop3Resumable) up(rd *bufio.Reader) error {
	for {
		line, err := readRawLine(rd)
		if err != nil {
			return err
		}
		if !r.send(&pop3Cmd{name: pop3CommandName(line), raw: line}) {
			return io.EOF
		}
	}
}

// send hands c to the backend, or holds it during a resume. It reports false
// once the session has ended.
func (r *pop3Resumable) send(c *pop3Cmd) bool {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return false
	}
	conn := r.conn
	if r.track && r.resuming {
		c.held = true
		r.held = append(r.held, c)
		full := len(r.held) > r.s.opts.ResumeHeldCommands
		r.mu.Unlock()
		if full {
			r.giveUp(dropHeldFull, errors.New("held commands over the bound"))
			return false
		}
		return true
	}
	if r.canResume {
		// The backend ends each reply with DONE, which takes the command off.
		r.inflight = append(r.inflight, c)
	}
	r.mu.Unlock()
	// A write to a leg that broke fails here or is lost with it; the
	// backend-to-client goroutine sees the break and resumes.
	conn.Write(c.raw) //nolint:errcheck
	return true
}

func (r *pop3Resumable) toClient(p []byte) error {
	r.cmu.Lock()
	defer r.cmu.Unlock()
	if _, err := r.client.Write(p); err != nil {
		return fmt.Errorf("%w: %v", errClientGone, err)
	}
	return nil
}

// pump carries legs until the session ends.
func (r *pop3Resumable) pump() error {
	for {
		err := r.carry()
		if errors.Is(err, errClientGone) {
			return err
		}
		if !r.resume(err) {
			return err
		}
	}
}

// carry runs one leg until it ends.
func (r *pop3Resumable) carry() error {
	buf := make([]byte, loginproto.MaxFramePayload)
	for {
		if left, err := r.awaitFrame(); left {
			return errLeaving
		} else if err != nil {
			return err
		}
		typ, _, msg, err := r.demux.Next()
		if err != nil {
			return err
		}
		if typ == loginproto.FrameControl {
			if err := r.control(msg); err != nil {
				return err
			}
			if r.leaveNow() {
				return errLeaving
			}
			continue
		}
		p, err := r.demux.Data(buf)
		if err != nil {
			return err
		}
		r.midReply = true
		r.replied += int64(len(p))
		if err := r.toClient(p); err != nil {
			return err
		}
	}
}

func (r *pop3Resumable) control(msg string) error {
	name, arg, _ := strings.Cut(msg, " ")
	switch name {
	case loginproto.ControlDone:
		return r.replyDone()
	case loginproto.ControlMark:
		if r.snap != nil {
			r.pending = append(r.pending, arg)
		}
	case loginproto.ControlNoSnap:
		r.snap, r.pending = nil, nil
		r.legOK.Store(false)
	case loginproto.ControlEnd:
		r.endedBy = arg
	default:
		return fmt.Errorf("%w %q", errUnknownControl, msg)
	}
	return nil
}

// replyDone takes the command a reply answered off the list, and its marks
// into the snapshot.
func (r *pop3Resumable) replyDone() error {
	for _, m := range r.pending {
		if err := r.snap.Apply(m); err != nil {
			return err
		}
	}
	r.pending, r.midReply, r.replied = r.pending[:0], false, 0
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.inflight) > 0 {
		r.quitDone = r.inflight[0].name == "QUIT"
		r.inflight = r.inflight[1:]
	}
	return nil
}

// leave moves the session off a backend the director removed, as the IMAP
// one does (#3043, #3048): new commands are held from now, and the session
// leaves at the next quiet point, or when login.backend_leave_wait is over.
func (r *pop3Resumable) leave() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.ended:
		return false
	case r.resuming:
		return true
	case !r.legOK.Load():
		return false
	}
	r.resuming = true
	r.leaving.Store(true)
	r.log.Debug("login: leaving a removed backend at the next quiet point", "user", r.authUser, "session", r.sessID)
	if wait := r.s.opts.BackendLeaveWait; wait > 0 {
		conn := r.conn
		r.leaveTimer = time.AfterFunc(wait, func() { r.leaveWaitOver(conn, wait) })
	}
	r.quietMu.Lock()
	if r.quiet {
		r.conn.SetReadDeadline(time.Now()) //nolint:errcheck
	}
	r.quietMu.Unlock()
	return true
}

func (r *pop3Resumable) leaveWaitOver(conn net.Conn, wait time.Duration) {
	r.mu.Lock()
	on := !r.ended && r.conn == conn && r.leaving.Load()
	r.mu.Unlock()
	if !on {
		return
	}
	leaveWaitClosed.WithLabelValues(string(r.s.opts.Protocol)).Inc()
	r.log.Debug("login: no quiet point within the leave wait, closing the removed backend's leg",
		"user", r.authUser, "session", r.sessID, "wait_ms", wait.Milliseconds())
	conn.Close() //nolint:errcheck
}

// awaitFrame waits between replies for the backend's next frame without
// taking a byte of it, so a kick can wake it. It reports a leave.
func (r *pop3Resumable) awaitFrame() (bool, error) {
	if r.midReply || r.demux.Buffered() {
		return false, nil
	}
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	r.quietMu.Lock()
	r.quiet = true
	r.quietMu.Unlock()
	var err error
	if !r.leaving.Load() {
		err = r.demux.Wait()
	}
	r.quietMu.Lock()
	r.quiet = false
	derr := conn.SetReadDeadline(time.Time{})
	r.quietMu.Unlock()
	var ne net.Error
	if err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		if r.leaveNow() {
			return true, nil
		}
		return false, derr
	}
	return false, err
}

// leaveNow says the session leaves its backend here: it was asked to, no
// reply is half sent, and no command waits for its reply. It closes the leg.
func (r *pop3Resumable) leaveNow() bool {
	if !r.leaving.Load() || r.midReply {
		return false
	}
	r.mu.Lock()
	if len(r.inflight) > 0 {
		r.mu.Unlock()
		return false
	}
	conn := r.conn
	r.mu.Unlock()
	conn.Close() //nolint:errcheck
	return true
}

// resume opens the session on the backend the director names from the
// snapshot, and sends the commands in flight and the held ones there. It
// reports whether the session goes on.
func (r *pop3Resumable) resume(cause error) bool {
	defer r.leaving.Store(false)
	start := time.Now()
	r.mu.Lock()
	ended, kicked := r.ended, r.sess.kicked.Load()
	if r.leaveTimer != nil {
		r.leaveTimer.Stop()
		r.leaveTimer = nil
	}
	r.mu.Unlock()
	skip := ""
	switch {
	case ended:
		skip = "ended"
	case kicked:
		skip = "kicked"
	case r.quitDone:
		skip = "logout"
	case r.endedBy != "":
		skip = "backend_end"
		cause = fmt.Errorf("the backend ended the session (%s): %w", r.endedBy, cause)
	}
	if skip != "" {
		resumeSkipped.WithLabelValues(string(r.s.opts.Protocol), skip).Inc()
		r.log.Debug("login: resume not tried", "user", r.authUser, "session", r.sessID, "reason", skip, "err", cause)
		return false
	}
	cont, reason := r.continuation()
	if reason != "" {
		r.giveUp(reason, cause)
		return false
	}
	r.mu.Lock()
	r.resuming = true
	r.mu.Unlock()

	conn, demux, addr, reason := r.reopen(cont)
	if reason != "" {
		r.giveUp(reason, cause)
		return false
	}
	r.swap(conn, demux, addr, cont)
	r.replay(cont != nil)
	resumeSeconds.WithLabelValues(string(r.s.opts.Protocol)).Observe(time.Since(start).Seconds())
	sessionsResumed.WithLabelValues(string(r.s.opts.Protocol)).Inc()
	r.log.Info("login: session resumed", "user", r.authUser, "session", r.sessID, "backend", addr,
		"wait_ms", time.Since(start).Milliseconds(), "cont", cont != nil, "err", cause)
	return true
}

// continuation is the RETR or TOP to go on with when the break cut its reply,
// or why the session cannot be resumed.
func (r *pop3Resumable) continuation() (*loginproto.FetchCont, string) {
	switch {
	case !r.canResume || r.ticket == "" || r.snap == nil:
		return nil, dropNotResumable
	case !r.midReply:
		return nil, ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.inflight) == 0 {
		return nil, dropMidLine
	}
	head := r.inflight[0]
	f := bytes.Fields(head.raw)
	if (head.name != "RETR" && head.name != "TOP") || len(f) < 2 {
		return nil, dropMidLine
	}
	n, err := strconv.Atoi(string(f[1]))
	if err != nil || n < 1 || n > len(r.snap.UIDs) {
		return nil, dropMidLine
	}
	return &loginproto.FetchCont{UID: r.snap.UIDs[n-1], Skip: r.replied, Command: head.raw}, ""
}

// reopen tries the backend the director names, at login's resume pace, until
// the window ends.
func (r *pop3Resumable) reopen(cont *loginproto.FetchCont) (net.Conn, *loginproto.Demux, string, string) {
	s := r.s
	deadline := s.windowNow().Add(s.opts.BackendResumeWindow)
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if deadline.Sub(s.windowNow()) < s.opts.ResumePace {
				return nil, nil, "", dropWindow
			}
			time.Sleep(s.opts.ResumePace)
		}
		r.mu.Lock()
		ended := r.ended
		r.mu.Unlock()
		if ended {
			return nil, nil, "", clientEnded
		}
		conn, demux, addr, final, err := r.attempt(cont)
		if err == nil {
			return conn, demux, addr, ""
		}
		if final != "" {
			r.log.Info("login: resume refused", "user", r.authUser, "session", r.sessID, "reason", final, "err", err)
			return nil, nil, "", final
		}
		r.log.Debug("login: resume attempt failed", "user", r.authUser, "session", r.sessID, "attempt", attempt+1, "err", err)
	}
}

// attempt is one try: a token, the backend's address, the session opened
// there from the snapshot. A non-empty final reason ends the resume.
func (r *pop3Resumable) attempt(cont *loginproto.FetchCont) (net.Conn, *loginproto.Demux, string, string, error) {
	s := r.s
	cl, err := s.authClient()
	if err != nil {
		return nil, nil, "", "", err
	}
	tok, err := cl.Resume(r.authUser, r.sessID, r.ticket, wardenService(s.opts.Protocol), r.clientIP, r.localIP)
	var refused *authclient.ErrResumeRefused
	if errors.As(err, &refused) {
		return nil, nil, "", dropCredential, err
	}
	if err != nil {
		return nil, nil, "", "", err
	}
	addr := s.opts.BackendAddr
	if addr == "" {
		if addr, err = s.directorLookup(r.authUser, r.tag); err != nil {
			return nil, nil, "", "", err
		}
		addr = s.applyBackendPort(addr)
	}
	conn, err := dialBackendFn(addr, s.opts.BackendTLS, time.Now().Add(s.opts.ResumePace), s.opts.BackendUserTimeout)
	if err != nil {
		s.reportUnreachable(addr)
		return nil, nil, addr, "", err
	}
	conn.SetDeadline(time.Now().Add(s.opts.ResumePace)) //nolint:errcheck
	pre := loginproto.Preamble{Addr: r.clientIP, SessionID: r.sessID, User: r.authUser, Token: tok, Mux: true, Snap: true,
		Resume: r.snap.Encode(), Cont: cont}
	if _, err := io.WriteString(conn, pre.Format()); err != nil {
		conn.Close() //nolint:errcheck
		return nil, nil, addr, "", fmt.Errorf("send preamble: %w", err)
	}
	st, err := leg.ReadPOP3Start(bufio.NewReaderSize(conn, 4096), lineio.MaxClient)
	switch {
	case err != nil:
		conn.Close() //nolint:errcheck
		return nil, nil, addr, "", err
	case !st.CanResume:
		conn.Close() //nolint:errcheck
		return nil, nil, addr, dropNotResumable, leg.ErrNotResumable
	case strings.HasPrefix(st.Greeting, "-ERR [IN-USE]"):
		conn.Close() //nolint:errcheck
		return nil, nil, addr, dropLock, &leg.ErrRefused{Text: strings.TrimRight(st.Greeting, "\r\n")}
	case !strings.HasPrefix(st.Greeting, "+OK"):
		conn.Close() //nolint:errcheck
		return nil, nil, addr, dropRefused, &leg.ErrRefused{Text: strings.TrimRight(st.Greeting, "\r\n")}
	}
	conn.SetDeadline(time.Time{}) //nolint:errcheck
	return conn, st.Demux, addr, "", nil
}

// swap makes the new leg the session's. A continued reply goes on there: the
// client keeps what it has of it.
func (r *pop3Resumable) swap(conn net.Conn, demux *loginproto.Demux, addr string, cont *loginproto.FetchCont) {
	r.mu.Lock()
	r.conn, r.demux = conn, demux
	r.mu.Unlock()
	r.pending, r.midReply = r.pending[:0], cont != nil
	r.legOK.Store(true)
	r.s.sessionMoved(r.sess, conn, addr)
}

// replay sends the commands in flight again, the continued one aside, then
// the held ones, and lets the client's commands through again.
func (r *pop3Resumable) replay(continued bool) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	r.mu.Lock()
	list := append(append([]*pop3Cmd(nil), r.inflight...), r.held...)
	out := list
	if continued && len(r.inflight) > 0 {
		out = list[1:]
	}
	for _, c := range list {
		c.held = false
	}
	r.inflight, r.held = list, nil
	conn := r.conn
	r.resuming = false
	r.mu.Unlock()
	for _, c := range out {
		if _, err := conn.Write(c.raw); err != nil {
			// The new leg broke: the backend-to-client goroutine resumes.
			return
		}
	}
}

// giveUp ends a session that is not resumed: the line of §4.4 when no reply
// is half sent, then the close.
func (r *pop3Resumable) giveUp(reason string, cause error) {
	if reason == clientEnded {
		r.log.Debug("login: client left during a resume", "user", r.authUser, "session", r.sessID, "err", cause)
		r.end()
		r.sess.clientConn.Close() //nolint:errcheck
		return
	}
	sessionsDropped.WithLabelValues(string(r.s.opts.Protocol), reason).Inc()
	r.log.Info("login: session not resumed", "user", r.authUser, "session", r.sessID, "reason", reason, "err", cause)
	if !r.midReply {
		r.toClient([]byte(pop3Unavailable)) //nolint:errcheck
	}
	r.end()
	r.sess.clientConn.Close() //nolint:errcheck
}

// pop3CommandName is a command line's name in upper case.
func pop3CommandName(line []byte) string {
	f := bytes.Fields(line)
	if len(f) == 0 {
		return ""
	}
	return strings.ToUpper(string(f[0]))
}
