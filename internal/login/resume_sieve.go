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

// ManageSieve session resume (docs-internal#652): the backend ends each reply
// with a DONE frame, so this pod knows which command a reply answered and
// where the session can leave a backend. A session has no state on the
// backend that a new session lacks, so a resume is a new session there, its
// greeting kept from the client, and the commands in flight sent again where
// a second run gives the same result (§5).

// sieveRefused are the commands a break leaves unanswered that are not sent
// again: a second run can fail where the first did its work (§5).
var sieveRefused = map[string]bool{"DELETESCRIPT": true, "RENAMESCRIPT": true}

// sieveEnds are the commands that end the session as the client asked.
var sieveEnds = map[string]bool{"LOGOUT": true}

const (
	sieveTryLater = "NO (TRYLATER) \"Server restarted, command not completed.\"\r\n"
	sieveBye      = "BYE (TRYLATER) \"Server unavailable, try again later.\"\r\n"
)

// sieveCmd is one client command on its way through the pod.
type sieveCmd struct {
	name string
	// raw is the command as the client sent it while it may be sent again.
	raw []byte
	// overflow says raw stopped at the bound: the command is not kept.
	overflow bool
	// complete says every byte of it was read from the client, or the
	// backend ended it by refusing its literal.
	complete bool
	// literal says it carries a literal.
	literal bool
	// held says part of it arrived while a resume ran: that part never
	// reached a backend.
	held bool
	// sent says part of it reached the backend of the moment.
	sent bool
	// cont is where the synchronizing literal of its last line stands.
	cont contState
	// local says this pod answers it, NO (TRYLATER); only replay sets it.
	local bool
}

// contState is the answer to a line that ends with a synchronizing literal.
type contState int

const (
	// The zero value: no synchronizing literal waits.
	_ contState = iota
	// contWait: the backend has not answered the line yet.
	contWait
	// contOK: the literal may go, after the backend's OK or this pod's.
	contOK
	// contRefused: the backend answered the line; the literal is not sent.
	contRefused
)

func (c *sieveCmd) keep(b []byte, bound int) {
	if c.overflow {
		return
	}
	if len(c.raw)+len(b) > bound {
		c.raw, c.overflow = nil, true
		return
	}
	c.raw = append(c.raw, b...)
}

// sieveResumable is a ManageSieve session whose backend leg can be replaced.
type sieveResumable struct {
	s      *Server
	sess   *liveSession
	log    *slog.Logger
	client net.Conn

	authUser, sessID, tag, clientIP, localIP, ticket string

	// wmu orders the writes to the backend: a held command's bytes go out
	// before the ones that follow them.
	wmu sync.Mutex
	// cmu orders the writes to the client.
	cmu sync.Mutex

	mu       sync.Mutex
	cond     *sync.Cond
	conn     net.Conn
	demux    *loginproto.Demux
	resuming bool
	ended    bool
	inflight []*sieveCmd
	held     []*sieveCmd

	// track says this leg can be resumed from, so commands are kept and
	// listed; a backend without RESUME-OK leaves the session untracked.
	track      bool
	legOK      atomic.Bool
	leaving    atomic.Bool
	leaveTimer *time.Timer
	quietMu    sync.Mutex
	quiet      bool

	// What follows belongs to the backend-to-client goroutine.
	canResume bool
	// midReply says the client has part of a reply.
	midReply bool
	byeSeen  bool
	// line holds the start of the reply line being read, last that of the line before.
	line, last []byte
}

// bound is how much of a command is kept to send again: the script bound the
// backend applies, and a line for the command around it (§6).
func (r *sieveResumable) bound() int { return r.s.opts.SieveMaxScriptSize + lineio.MaxClient }

func (s *Server) proxySieveResumable(clientRd *bufio.Reader, client net.Conn, bs *backendSession, sess *liveSession, est *established, log *slog.Logger) {
	r := &sieveResumable{s: s, sess: sess, log: log, client: client, authUser: est.user, sessID: sess.id, tag: est.tag,
		clientIP: est.clientIP, localIP: est.localIP, ticket: est.ticket, conn: bs.conn, demux: bs.demux,
		canResume: bs.canResume}
	r.cond = sync.NewCond(&r.mu)
	r.track = bs.canResume && est.ticket != ""
	r.noteLeg()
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

func (r *sieveResumable) noteLeg() {
	r.legOK.Store(r.canResume && r.ticket != "")
}

// end stops the session: the client is gone, or the session failed.
func (r *sieveResumable) end() {
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return
	}
	r.ended = true
	r.cond.Broadcast()
	conn := r.conn
	r.mu.Unlock()
	if conn != nil {
		conn.Close() //nolint:errcheck
	}
}

// up reads the client's commands and sends them to the backend of the moment,
// holding them while a resume runs.
func (r *sieveResumable) up(rd *bufio.Reader) error {
	bound := r.bound()
	for {
		line, err := readRawLine(rd)
		if err != nil {
			return err
		}
		c := &sieveCmd{name: sieveCommandName(line)}
		for {
			n, isLit := literalAtEnd(line)
			sync := isLit && !bytes.Contains(line[bytes.LastIndexByte(line, '{'):], []byte("+}"))
			if !r.send(c, line, bound, sync, !isLit) {
				return io.EOF
			}
			if !isLit {
				break
			}
			c.literal = true
			if sync {
				goOn, ok := r.awaitCont(c)
				if !ok {
					return io.EOF
				}
				if !goOn {
					// The backend refused the line: the client sends no literal.
					break
				}
			}
			if err := r.sendLiteral(c, rd, n, bound); err != nil {
				return err
			}
			if line, err = readRawLine(rd); err != nil {
				return err
			}
		}
		if !r.completed(c) {
			return io.EOF
		}
	}
}

// send hands b of command c to the backend, or holds it during a resume. The
// last piece makes the command complete before it goes out, so its reply
// finds it so. A held line that asks for a synchronizing literal is answered
// OK by this pod: the backend that will take the command is not reached yet.
// It reports false once the session has ended.
func (r *sieveResumable) send(c *sieveCmd, b []byte, bound int, sync, last bool) bool {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return false
	}
	if !r.track {
		// Nothing kept or listed: the backend answers the literal's line to
		// the client itself, and the literal follows as the client sends it.
		if sync {
			c.cont = contOK
		}
		conn := r.conn
		r.mu.Unlock()
		conn.Write(b) //nolint:errcheck
		return true
	}
	if r.resuming && !c.held {
		c.held = true
		if !c.sent {
			r.held = append(r.held, c)
			if len(r.held) > r.s.opts.ResumeHeldCommands {
				r.mu.Unlock()
				r.giveUp(dropHeldFull, errors.New("held commands over the bound"))
				return false
			}
		}
	}
	c.keep(b, bound)
	if !c.held && !c.sent {
		r.inflight = append(r.inflight, c)
	}
	held, conn := c.held, r.conn
	if sync {
		c.cont = contWait
		if held {
			c.cont = contOK
		}
	}
	n := 0
	if last {
		c.complete = true
		if c.local {
			n = r.localHead()
		}
	}
	if !held {
		c.sent = true
	}
	r.mu.Unlock()
	if n > 0 {
		return r.answerLocal(n) == nil
	}
	if held {
		if sync {
			return r.toClient([]byte("OK\r\n")) == nil
		}
		return true
	}
	// A write to a leg that broke fails here or is lost with it; the
	// backend-to-client goroutine sees the break and resumes.
	conn.Write(b) //nolint:errcheck
	return true
}

// awaitCont waits for the answer to c's synchronizing literal: goOn says
// send it, ok false says the session ended.
func (r *sieveResumable) awaitCont(c *sieveCmd) (goOn, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for c.cont == contWait && !r.ended {
		r.cond.Wait()
	}
	return c.cont == contOK, !r.ended
}

// sendLiteral passes n bytes of a literal, in pieces, the way send does.
func (r *sieveResumable) sendLiteral(c *sieveCmd, rd *bufio.Reader, n int64, bound int) error {
	buf := make([]byte, min(n, int64(loginproto.MaxFramePayload)))
	for n > 0 {
		// What has come goes on now: a piece the client has not finished
		// does not keep the bytes before it from the backend.
		k, err := rd.Read(buf[:min(n, int64(len(buf)))])
		if k == 0 && err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		n -= int64(k)
		if !r.send(c, buf[:k], bound, false, false) {
			return io.EOF
		}
	}
	return nil
}

// completed waits, after a held command with a literal, until the resume
// ends, so the bytes held stay one command's (§6). It reports false once the
// session has ended.
func (r *sieveResumable) completed(c *sieveCmd) bool {
	if sieveAfterLastPiece != nil {
		sieveAfterLastPiece()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.held && c.literal {
		for r.resuming && !r.ended {
			r.cond.Wait()
		}
	}
	return !r.ended
}

// sieveAfterLastPiece, when set by a test, runs between a command's last
// piece and the rest of its reading.
var sieveAfterLastPiece func()

func (r *sieveResumable) toClient(p []byte) error {
	r.cmu.Lock()
	defer r.cmu.Unlock()
	_, err := r.client.Write(p)
	if err != nil {
		return fmt.Errorf("%w: %v", errClientGone, err)
	}
	return nil
}

// pump carries legs until the session ends.
func (r *sieveResumable) pump() error {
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
func (r *sieveResumable) carry() error {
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
			if msg != loginproto.ControlDone {
				return fmt.Errorf("%w %q", errUnknownControl, msg)
			}
			if err := r.replyDone(); err != nil {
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
		r.noteData(p)
		if err := r.toClient(p); err != nil {
			return err
		}
	}
}

// noteData follows the backend's data: the first line of a reply, the answer
// to a line that waits for its literal's OK, a BYE.
func (r *sieveResumable) noteData(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.inflight) > 0 && r.inflight[0].cont == contWait && !r.midReply {
		head := r.inflight[0]
		r.cond.Broadcast()
		if string(bytes.TrimRight(p, "\r\n")) == "OK" {
			head.cont = contOK
			return
		}
		// Anything but OK answers the line: the command ends here.
		head.cont, head.complete = contRefused, true
	}
	if !r.midReply && isBye(p) {
		r.byeSeen = true
	}
	r.midReply = true
	r.noteLines(p)
}

// noteLines keeps the first bytes of the last ended reply line, whatever the
// chunk bounds: a BYE ends a reply, so only the last line is taken as one.
func (r *sieveResumable) noteLines(p []byte) {
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			r.line = appendHead(r.line, p)
			return
		}
		r.line = appendHead(r.line, p[:i])
		r.last, r.line = append(r.last[:0], r.line...), r.line[:0]
		p = p[i+1:]
	}
}

func appendHead(dst, p []byte) []byte {
	if n := len(byeWord) - len(dst); n > 0 {
		dst = append(dst, p[:min(n, len(p))]...)
	}
	return dst
}

var byeWord = []byte("BYE")

func isBye(line []byte) bool {
	return len(line) >= len(byeWord) && bytes.EqualFold(line[:len(byeWord)], byeWord)
}

// replyDone takes the command a reply answered off the list, and answers the
// commands this pod refuses that come next.
func (r *sieveResumable) replyDone() error {
	r.mu.Lock()
	r.midReply = false
	if isBye(r.last) {
		r.byeSeen = true
	}
	r.line, r.last = r.line[:0], r.last[:0]
	// Replies come in order: one before the head's last piece is still the
	// head's, and its rest goes out with no reply to wait for (#3082).
	if len(r.inflight) > 0 {
		r.inflight = r.inflight[1:]
	}
	n := r.localHead()
	r.mu.Unlock()
	return r.answerLocal(n)
}

// localHead counts the commands at the head of the list this pod answers,
// and takes them off it. Under mu.
func (r *sieveResumable) localHead() int {
	n := 0
	for len(r.inflight) > 0 && r.inflight[0].local && r.inflight[0].complete {
		r.inflight = r.inflight[1:]
		n++
	}
	return n
}

func (r *sieveResumable) answerLocal(n int) error {
	for range n {
		if err := r.toClient([]byte(sieveTryLater)); err != nil {
			return err
		}
	}
	return nil
}

// leave moves the session off a backend the director removed, as the IMAP
// one does (#3043, #3048): new commands are held from now, and the session
// leaves at the next quiet point, or when login.backend_leave_wait is over.
func (r *sieveResumable) leave() bool {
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

func (r *sieveResumable) leaveWaitOver(conn net.Conn, wait time.Duration) {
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
func (r *sieveResumable) awaitFrame() (bool, error) {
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
func (r *sieveResumable) leaveNow() bool {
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

// resume opens the session on the backend the director names, and sends the
// commands in flight and the held ones there. It reports whether the session
// goes on.
func (r *sieveResumable) resume(cause error) bool {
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
	case r.byeSeen:
		skip = "bye"
	case r.endsSession():
		skip = "logout"
	}
	if skip != "" {
		resumeSkipped.WithLabelValues(string(r.s.opts.Protocol), skip).Inc()
		r.log.Debug("login: resume not tried", "user", r.authUser, "session", r.sessID, "reason", skip, "err", cause)
		return false
	}
	switch {
	case !r.canResume || r.ticket == "":
		r.giveUp(dropNotResumable, cause)
		return false
	case r.midReply:
		r.giveUp(dropMidLine, cause)
		return false
	}
	r.mu.Lock()
	r.resuming = true
	r.mu.Unlock()

	conn, demux, addr, reason := r.reopen()
	if reason != "" {
		r.giveUp(reason, cause)
		return false
	}
	r.swap(conn, demux, addr)
	if err := r.replay(); err != nil {
		r.giveUp(clientEnded, err)
		return false
	}
	resumeSeconds.WithLabelValues(string(r.s.opts.Protocol)).Observe(time.Since(start).Seconds())
	sessionsResumed.WithLabelValues(string(r.s.opts.Protocol)).Inc()
	r.log.Info("login: session resumed", "user", r.authUser, "session", r.sessID, "backend", addr,
		"wait_ms", time.Since(start).Milliseconds(), "err", cause)
	return true
}

func (r *sieveResumable) endsSession() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.inflight {
		if sieveEnds[c.name] {
			return true
		}
	}
	return false
}

// reopen tries the backend the director names, at login's resume pace, until
// the window ends.
func (r *sieveResumable) reopen() (net.Conn, *loginproto.Demux, string, string) {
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
		conn, demux, addr, final, err := r.attempt()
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

// attempt is one try: a token, the backend's address, a new session there.
// A non-empty final reason ends the resume.
func (r *sieveResumable) attempt() (net.Conn, *loginproto.Demux, string, string, error) {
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
	pre := loginproto.Preamble{Addr: r.clientIP, SessionID: r.sessID, User: r.authUser, Token: tok, Mux: true}
	if _, err := io.WriteString(conn, pre.Format()); err != nil {
		conn.Close() //nolint:errcheck
		return nil, nil, addr, "", fmt.Errorf("send preamble: %w", err)
	}
	st, err := leg.ReadReplyStart(bufio.NewReaderSize(conn, 4096), lineio.MaxClient)
	var bye *leg.ErrRefused
	switch {
	case errors.As(err, &bye):
		conn.Close() //nolint:errcheck
		return nil, nil, addr, dropRefused, err
	case err != nil:
		conn.Close() //nolint:errcheck
		return nil, nil, addr, "", err
	case !st.CanResume:
		conn.Close() //nolint:errcheck
		return nil, nil, addr, dropNotResumable, leg.ErrNotResumable
	}
	conn.SetDeadline(time.Time{}) //nolint:errcheck
	return conn, st.Demux, addr, "", nil
}

// swap makes the new leg the session's.
func (r *sieveResumable) swap(conn net.Conn, demux *loginproto.Demux, addr string) {
	r.mu.Lock()
	r.conn, r.demux = conn, demux
	r.mu.Unlock()
	r.canResume, r.midReply, r.byeSeen = true, false, false
	r.noteLeg()
	r.s.sessionMoved(r.sess, conn, addr)
}

// replay sends the commands in flight again where §5 allows, answers the
// others NO (TRYLATER), then sends the held ones, and lets the client's
// commands through again.
func (r *sieveResumable) replay() error {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	r.mu.Lock()
	var out [][]byte
	var cont bool
	reached := len(r.inflight)
	list := append(append([]*sieveCmd(nil), r.inflight...), r.held...)
	for i, c := range list {
		if !c.complete {
			// The client sends the rest: it is held until replay is done.
			c.held = true
		}
		if c.overflow || (i < reached && c.complete && sieveRefused[c.name]) {
			// Not kept, or a second run can fail where the first did its work.
			c.local = true
		}
		if c.cont == contWait {
			// The client waits for its literal's OK: this pod sends it.
			c.cont, cont = contOK, true
		}
		if !c.local {
			out = append(out, nonSyncLiterals(c.raw))
		}
	}
	// raw stays until the reply: another break sends the command again.
	for _, c := range list {
		c.sent = !c.local
		// One this pod answers stays held: the rest the client sends of it
		// must not reach the new backend.
		if !c.complete && !c.local {
			c.held = false
		}
	}
	r.inflight, r.held = list, nil
	n := r.localHead()
	conn := r.conn
	r.resuming = false
	r.cond.Broadcast()
	r.mu.Unlock()
	for _, b := range out {
		if _, err := conn.Write(b); err != nil {
			// The new leg broke: the backend-to-client goroutine resumes.
			break
		}
	}
	if cont {
		if err := r.toClient([]byte("OK\r\n")); err != nil {
			return err
		}
	}
	return r.answerLocal(n)
}

// giveUp ends a session that is not resumed: the line of §4.4 when no reply
// is half sent, then the close.
func (r *sieveResumable) giveUp(reason string, cause error) {
	if reason == clientEnded {
		r.log.Debug("login: client left during a resume", "user", r.authUser, "session", r.sessID, "err", cause)
		r.end()
		r.sess.clientConn.Close() //nolint:errcheck
		return
	}
	sessionsDropped.WithLabelValues(string(r.s.opts.Protocol), reason).Inc()
	r.log.Info("login: session not resumed", "user", r.authUser, "session", r.sessID, "reason", reason, "err", cause)
	if !r.midReply {
		r.toClient([]byte(sieveBye)) //nolint:errcheck
	}
	r.end()
	r.sess.clientConn.Close() //nolint:errcheck
}

// sieveCommandName is a command line's name in upper case.
func sieveCommandName(line []byte) string {
	f := bytes.Fields(line)
	if len(f) == 0 {
		return ""
	}
	return strings.ToUpper(string(f[0]))
}

// nonSyncLiterals rewrites the synchronizing literals of a command as sent
// ({n}) into non-synchronizing ones ({n+}), so the new backend sends no OK
// the client is not waiting for.
func nonSyncLiterals(b []byte) []byte {
	var out []byte
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return append(out, b...)
		}
		line := b[:i+1]
		b = b[i+1:]
		size, ok := literalAtEnd(line)
		if !ok {
			out = append(out, line...)
			continue
		}
		open := bytes.LastIndexByte(line, '{')
		if !bytes.Contains(line[open:], []byte("+}")) {
			line = append(append(append([]byte(nil), line[:open]...), "{"+strconv.FormatInt(size, 10)+"+}"...),
				line[bytes.LastIndexByte(line, '}')+1:]...)
		}
		out = append(out, line...)
		k := min(int64(len(b)), size)
		out = append(out, b[:k]...)
		b = b[k:]
	}
	return out
}
