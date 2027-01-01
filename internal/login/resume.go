package login

import (
	"bufio"
	"bytes"
	"encoding/base64"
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

// IMAP session resume (docs-internal#635): when the leg to the backend breaks,
// the session is opened again on the backend the director names, from the
// last snapshot the backend sent, and the client sees no break.

// Reasons a broken session is not resumed (§4.2), the dropped counter's label.
const (
	dropPassword     = "password"
	dropNotResumable = "not_resumable"
	dropNoSnapshot   = "no_snapshot"
	dropViewOpen     = "view_open"
	dropMidLine      = "mid_line"
	dropWindow       = "window"
	dropHeldFull     = "held_full"
	dropCredential   = "credential"
	dropRefused      = "refused"
)

// clientEnded is the outcome of a resume the client ended by leaving or being
// kicked: not a drop, so not counted.
const clientEnded = "client_ended"

// resumeOn says this pod resumes its sessions: IMAP and POP3 from snapshots,
// and ManageSieve, which needs none (docs-internal#652).
func (s *Server) resumeOn() bool {
	return (s.isIMAP() || s.isPOP3() || s.opts.Protocol == ProtocolManageSieve) &&
		s.opts.SessionSurvival && s.opts.BackendResumeWindow > 0 && !s.opts.PasswordToBackend
}

func (s *Server) isPOP3() bool {
	return s.opts.Protocol == ProtocolPOP3 || s.opts.Protocol == ProtocolPOP3S
}

func (s *Server) isIMAP() bool {
	return s.opts.Protocol == ProtocolIMAP || s.opts.Protocol == ProtocolIMAPS
}

// replayable are the commands sent again after a resume; any other in flight
// at the break is answered NO [UNAVAILABLE] (§5).
var replayable = map[string]bool{
	"FETCH": true, "UID FETCH": true, "SEARCH": true, "UID SEARCH": true, "STATUS": true, "NOOP": true,
	"LIST": true, "LSUB": true, "NAMESPACE": true, "CAPABILITY": true, "ID": true, "GETQUOTA": true,
	"GETQUOTAROOT": true, "GETMETADATA": true, "CHECK": true,
}

// resumeCmd is one client command on its way through the pod.
type resumeCmd struct {
	tag, name string
	// complete says every byte of it was read from the client.
	complete bool
	// raw is the command as the client sent it while it may be sent again:
	// a replayable command, or one held during a resume; nil past the bound.
	raw []byte
	// literal says it carries a literal; held, such a command is not kept.
	literal bool
	// held says part of it arrived while a resume ran: it never reached a
	// backend whole.
	held bool
	// refuse says it ends with NO from this pod.
	refuse   bool
	idleDone bool
	// sent says part of it reached a backend before the break.
	sent bool
}

func (c *resumeCmd) keep(b []byte, bound int) {
	if c.raw == nil && !c.held && !replayable[c.name] {
		return
	}
	if len(c.raw)+len(b) > bound {
		c.raw, c.refuse = nil, true
		return
	}
	c.raw = append(c.raw, b...)
}

// resumable is an IMAP session whose backend leg can be replaced.
type resumable struct {
	s    *Server
	m    *muxSession
	sess *liveSession
	log  *slog.Logger

	authUser, sessID, tag, clientIP, localIP, ticket string

	mu       sync.Mutex
	conn     net.Conn
	resuming bool
	ended    bool
	heldFull bool
	// reading counts the held commands not yet read whole; replay waits on
	// heldRead until it is 0 (#3040).
	reading  int
	heldRead *sync.Cond

	// legOK says the leg of the moment can be resumed from: the backend takes
	// RESUME, the login has a ticket and no password goes to the backend. The
	// backend-to-client goroutine sets it; a kick reads it (#3043).
	legOK atomic.Bool
	// leaving says the director removed the backend: the session leaves it at
	// its next quiet point, its new commands held from the kick.
	leaving atomic.Bool
	// leaveTimer closes the removed backend's leg login.backend_leave_wait
	// after the kick, one deadline for the whole wait (#3048). Under mu.
	leaveTimer *time.Timer
	// quiet says the backend-to-client goroutine waits for the backend's next
	// frame between lines; a kick then wakes it by the read deadline. Under
	// quietMu, which also orders the deadline against that goroutine.
	quietMu  sync.Mutex
	quiet    bool
	inflight []*resumeCmd
	held     []*resumeCmd
	// syncTag is the command waiting for the backend's "+" to send its
	// literal; syncCh says go on (true) or give up (false).
	syncTag string
	syncCh  chan bool

	// What follows belongs to the backend-to-client goroutine.
	canResume bool
	noSnap    string
	snap      []byte
	snapParts []string
	viewOpen  bool
	byeSeen   bool
	lex       replyLexer
	// litUID is the message LIT named for the next reply; respUID the one of
	// the reply being sent, and respBytes how much of it the client has.
	litUID    uint32
	respUID   uint32
	respBytes int64
	// swallow is how many "+" continuations of commands this pod sent again
	// are kept from the client.
	swallow int
	// dropping says the line being read is a swallowed continuation.
	dropping bool
	// refuseAfter holds, per tag sent to the new backend, the tags refused
	// after it: each NO goes out after that tagged reply, in the client's order.
	refuseAfter map[string][]string
}

// replyLexer follows the backend's stream as lines and literals, without
// parsing the replies: a line that ends with {n} is followed by n bytes.
type replyLexer struct {
	lineStart bool
	inLit     int64
	tail      []byte
	// head is the line's first bytes, for the tag of a tagged reply.
	head []byte
}

// replyHeadMax bounds the tag a reply line is matched by; a longer tag is
// taken off the list by its TAGGED frame alone.
const replyHeadMax = 256

func newReplyLexer() replyLexer {
	return replyLexer{lineStart: true, tail: make([]byte, 0, 32), head: make([]byte, 0, replyHeadMax)}
}

// literalAtEnd is n when a line's tail, CRLF stripped, ends in {n} or ~{n}.
func literalAtEnd(tail []byte) (int64, bool) {
	t := bytes.TrimRight(tail, "\r\n")
	if len(t) < 3 || t[len(t)-1] != '}' {
		return 0, false
	}
	i := bytes.LastIndexByte(t, '{')
	if i < 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(string(bytes.TrimSuffix(t[i+1:len(t)-1], []byte("+"))), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// proxyResumable carries a session that can survive its backend.
func (s *Server) proxyResumable(clientRd *bufio.Reader, client net.Conn, bs *backendSession, sess *liveSession, est *established, log *slog.Logger) {
	m := &muxSession{s: s, user: est.user, client: client, demux: bs.demux, backend: bs.conn}
	r := &resumable{s: s, m: m, sess: sess, log: log, authUser: est.user, sessID: sess.id, tag: est.tag,
		clientIP: est.clientIP, localIP: est.localIP, ticket: est.ticket, conn: bs.conn,
		canResume: bs.canResume, noSnap: bs.noSnap, lex: newReplyLexer()}
	r.noteLeg()
	s.sessMu.Lock()
	sess.leave = r.leave
	s.sessMu.Unlock()
	defer func() {
		s.sessMu.Lock()
		sess.leave = nil
		s.sessMu.Unlock()
	}()
	in := &inboundReader{rd: clientRd, inflating: &m.inflating}
	defer in.close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.end(r.pump())
		r.end()
		halfClose(client)
	}()
	err := r.up(bufio.NewReaderSize(in, 4096))
	r.end()
	if !errors.Is(err, io.EOF) && err != nil {
		log.Debug("login: client leg ended", "err", err)
	}
	<-done
}

// end stops the session: the client is gone, or the session failed.
func (r *resumable) end() {
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return
	}
	r.ended = true
	r.readCond().Broadcast()
	conn, ch := r.conn, r.syncCh
	r.syncCh = nil
	r.mu.Unlock()
	if ch != nil {
		close(ch)
	}
	if conn != nil {
		conn.Close() //nolint:errcheck
	}
}

// up reads the client's commands and sends them to the backend of the moment,
// holding them while a resume runs.
func (r *resumable) up(rd *bufio.Reader) error {
	bound := lineio.MaxClient
	for {
		line, err := readRawLine(rd)
		if err != nil {
			return err
		}
		if r.idleDone(line) {
			continue
		}
		tag, name := commandName(line)
		c := &resumeCmd{tag: tag, name: name}
		for {
			n, isLit := literalAtEnd(line)
			sync := isLit && !bytes.Contains(line[bytes.LastIndexByte(line, '{'):], []byte("+}"))
			// A synchronizing literal goes on only after the backend's "+" or
			// its tagged refusal. The wait is set before the line goes out:
			// the answer can come before the send returns (#3035).
			var ch chan bool
			if sync {
				ch = r.armSync(c.tag)
			}
			if !r.send(c, line, bound, !isLit) {
				r.disarmSync(ch)
				return io.EOF
			}
			if !isLit {
				break
			}
			c.literal = true
			if sync && !r.awaitContinuation(c, ch) {
				break
			}
			if err := r.sendLiteral(c, rd, n, bound); err != nil {
				return err
			}
			if line, err = readRawLine(rd); err != nil {
				return err
			}
		}
		if f := imapAfterLastPiece.Load(); f != nil {
			(*f)(c.name)
		}
		r.completed(c)
	}
}

// imapAfterLastPiece, when set by a test, runs between a command's last piece
// and completed: the backend can answer in that time.
var imapAfterLastPiece atomic.Pointer[func(name string)]

// idleDone forwards a DONE that ends the IDLE in flight.
func (r *resumable) idleDone(line []byte) bool {
	if !bytes.EqualFold(bytes.TrimRight(line, "\r\n"), []byte("DONE")) {
		return false
	}
	r.mu.Lock()
	var idle *resumeCmd
	for _, c := range r.inflight {
		if c.name == "IDLE" && !c.idleDone {
			idle = c
		}
	}
	if idle == nil {
		r.mu.Unlock()
		return false
	}
	idle.idleDone = true
	conn, held := r.conn, r.resuming
	r.mu.Unlock()
	if !held {
		conn.Write(line) //nolint:errcheck
	}
	return true
}

// send hands b of command c to the backend, or holds it during a resume. The
// last piece makes the command complete before it goes out, so its reply finds
// it so (#3076). It reports false once the session has ended.
func (r *resumable) send(c *resumeCmd, b []byte, bound int, last bool) bool {
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return false
	}
	if r.resuming {
		r.hold(c)
	}
	c.keep(b, bound)
	if !c.held && !c.complete && !r.listed(c) {
		r.inflight = append(r.inflight, c)
	}
	conn, held := r.conn, c.held
	if !held {
		c.sent = true
		c.complete = c.complete || last
	}
	r.mu.Unlock()
	if !held {
		// A write to a leg that broke fails here or is lost with it; the
		// backend-to-client goroutine sees the break and resumes.
		conn.Write(b) //nolint:errcheck
	}
	return true
}

func (r *resumable) listed(c *resumeCmd) bool {
	for _, x := range r.inflight {
		if x == c {
			return true
		}
	}
	return false
}

// sendLiteral carries n literal bytes of c, kept for a replay within bound.
func (r *resumable) sendLiteral(c *resumeCmd, rd *bufio.Reader, n int64, bound int) error {
	buf := make([]byte, min(n, int64(32<<10)))
	for n > 0 {
		k, err := io.ReadFull(rd, buf[:min(n, int64(len(buf)))])
		if k > 0 && !r.send(c, buf[:k], bound, false) {
			return io.EOF
		}
		if err != nil {
			return err
		}
		n -= int64(k)
	}
	return nil
}

// armSync sets the wait for the answer to tag's synchronizing literal.
func (r *resumable) armSync(tag string) chan bool {
	ch := make(chan bool, 1)
	r.mu.Lock()
	r.syncTag, r.syncCh = tag, ch
	r.mu.Unlock()
	return ch
}

// disarmSync takes back the wait set by armSync, if it is still set, so that
// the "+" of another command does not answer it.
func (r *resumable) disarmSync(ch chan bool) {
	if ch == nil {
		return
	}
	r.mu.Lock()
	if r.syncCh == ch {
		r.syncTag, r.syncCh = "", nil
	}
	r.mu.Unlock()
}

// awaitContinuation waits on ch, set by armSync before the line went out, for
// the backend's "+" for c's literal. A held command gets none: it is refused,
// and the client sends no literal after NO.
func (r *resumable) awaitContinuation(c *resumeCmd, ch chan bool) bool {
	r.mu.Lock()
	if c.held || r.ended {
		c.refuse = true
		r.mu.Unlock()
		r.disarmSync(ch)
		return false
	}
	r.mu.Unlock()
	ok := <-ch
	r.disarmSync(ch)
	if !ok {
		r.mu.Lock()
		c.refuse = true
		r.mu.Unlock()
	}
	return ok
}

// completed records that c was read whole: a held one waits for the resume,
// and one sent whole is complete since its last piece went out.
func (r *resumable) completed(c *resumeCmd) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c.complete = true
	if !c.held {
		return
	}
	r.reading--
	r.readCond().Broadcast()
	r.drop(c)
	if len(r.held) >= r.s.opts.ResumeHeldCommands {
		r.heldFull = true
		return
	}
	r.held = append(r.held, c)
}

// hold marks c held: it goes to the next backend with the held commands. One
// not read whole is counted until completed takes it. r.mu is held.
func (r *resumable) hold(c *resumeCmd) {
	if !c.held && !c.complete {
		r.reading++
	}
	c.held = true
}

// readCond is the wait for held commands to be read whole. r.mu is held.
func (r *resumable) readCond() *sync.Cond {
	if r.heldRead == nil {
		r.heldRead = sync.NewCond(&r.mu)
	}
	return r.heldRead
}

func (r *resumable) drop(c *resumeCmd) {
	for i, x := range r.inflight {
		if x == c {
			r.inflight = append(r.inflight[:i], r.inflight[i+1:]...)
			return
		}
	}
}

// signalSync answers the command waiting for a continuation.
func (r *resumable) signalSync(tag string, ok bool) {
	r.mu.Lock()
	ch := r.syncCh
	if ch == nil || (tag != "" && r.syncTag != tag) {
		r.mu.Unlock()
		return
	}
	r.syncTag, r.syncCh = "", nil
	r.mu.Unlock()
	ch <- ok
}

// tagged takes the answered command off the list.
func (r *resumable) tagged(tag string) {
	r.signalSync(tag, false)
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, c := range r.inflight {
		if c.tag == tag {
			r.inflight = append(r.inflight[:i], r.inflight[i+1:]...)
			return
		}
	}
}

// answered takes a command off the list once its tagged reply reached the
// client, so a break before the TAGGED frame neither repeats nor refuses it.
func (r *resumable) answered(line []byte) {
	if len(line) == 0 || line[0] == '*' || line[0] == '+' {
		return
	}
	if tag, _, ok := bytes.Cut(line, []byte(" ")); ok {
		r.tagged(string(tag))
	}
}

// refuseFollowing answers the commands refused after the one whose tagged
// line just reached the client.
func (r *resumable) refuseFollowing(line []byte) error {
	if len(r.refuseAfter) == 0 {
		return nil
	}
	tag, _, ok := bytes.Cut(line, []byte(" "))
	if !ok || line[0] == '*' || line[0] == '+' {
		return nil
	}
	tags := r.refuseAfter[string(tag)]
	delete(r.refuseAfter, string(tag))
	for _, t := range tags {
		if err := r.refuse(t); err != nil {
			return err
		}
	}
	return nil
}

// pump carries the backend's frames to the client, and resumes the session
// when the leg breaks. It returns when the session is over.
func (r *resumable) pump() error {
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

var errClientGone = errors.New("login: client gone")

// errLeaving ends a leg the session leaves because the director removed its
// backend (#3043).
var errLeaving = errors.New("login: the director removed the backend")

// noteLeg publishes whether the leg of the moment can be resumed from.
func (r *resumable) noteLeg() {
	r.legOK.Store(r.canResume && r.ticket != "" && r.noSnap != loginproto.NoSnapPassword)
}

// leave moves the session off a backend the director removed, and says
// whether the session goes on. One that cannot resume returns false and is
// closed by the caller. One that is resuming goes on with it. Otherwise the
// client's new commands are held from now, as during a resume, and the
// backend-to-client goroutine leaves the backend at the next quiet point; a
// leg that breaks first is resumed from the break. Past BackendLeaveWait
// from the kick the leg is closed, which is such a break (#3048).
func (r *resumable) leave() bool {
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
		r.m.backend.SetReadDeadline(time.Now()) //nolint:errcheck
	}
	r.quietMu.Unlock()
	return true
}

// leaveWaitOver closes the leg of the kick when the session is still on it,
// so the session resumes as from a broken leg.
func (r *resumable) leaveWaitOver(conn net.Conn, wait time.Duration) {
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

// awaitFrame waits, between lines, for the backend's next frame without
// taking a byte of it, so a kick can wake it and the session leave at once.
// It reports a leave.
func (r *resumable) awaitFrame() (bool, error) {
	m := r.m
	if !r.lex.lineStart || r.dropping || r.lex.inLit > 0 || m.demux.Buffered() {
		return false, nil
	}
	r.quietMu.Lock()
	r.quiet = true
	r.quietMu.Unlock()
	var err error
	if !r.leaving.Load() {
		err = m.demux.Wait()
	}
	r.quietMu.Lock()
	r.quiet = false
	derr := m.backend.SetReadDeadline(time.Time{})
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

// leaveNow says the session leaves its backend here: it was asked to, the
// backend's stream is between lines, no view is open (a break there cannot be
// resumed, #3053), and nothing but an IDLE is in flight (replay starts an IDLE
// again unseen). It closes the leg it leaves.
func (r *resumable) leaveNow() bool {
	if !r.leaving.Load() || !r.lex.lineStart || r.dropping || r.lex.inLit > 0 || r.viewOpen {
		return false
	}
	r.mu.Lock()
	for _, c := range r.inflight {
		if c.name != "IDLE" {
			r.mu.Unlock()
			return false
		}
	}
	conn := r.conn
	r.mu.Unlock()
	conn.Close() //nolint:errcheck
	return true
}

// carry runs one leg until it ends; errClientGone when the client went.
func (r *resumable) carry() error {
	m := r.m
	for {
		if err := m.awaitQuiet(); err != nil {
			return err
		}
		if left, err := r.awaitFrame(); left {
			return errLeaving
		} else if err != nil {
			return err
		}
		typ, _, msg, err := m.demux.Next()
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
		bp, _ := payloadPool.Get().(*[]byte)
		p, err := m.demux.Data(*bp)
		if err == nil {
			if werr := r.forward(p); werr != nil {
				err = fmt.Errorf("%w: %v", errClientGone, werr)
			}
		}
		payloadPool.Put(bp)
		if err != nil {
			return err
		}
		// After the whole frame: a frame can hold more than one line.
		if r.leaveNow() {
			return errLeaving
		}
	}
}

func (r *resumable) control(msg string) error {
	name, arg, _ := strings.Cut(msg, " ")
	switch name {
	case loginproto.ControlTagged:
		r.m.dict = nil
		if arg != "" {
			r.tagged(arg)
		}
	case loginproto.ControlView:
		r.viewOpen = true
	case loginproto.ControlSnapPart:
		r.snapParts = append(r.snapParts, arg)
	case loginproto.ControlSnap:
		b, err := base64.StdEncoding.DecodeString(strings.Join(append(r.snapParts, arg), ""))
		r.snapParts = nil
		if err != nil {
			return fmt.Errorf("login: snapshot does not decode: %w", err)
		}
		r.snap, r.noSnap, r.viewOpen = b, "", false
	case loginproto.ControlNoSnap:
		r.snap, r.noSnap = nil, arg
	case loginproto.ControlFetchMsg:
		uid, err := strconv.ParseUint(arg, 10, 32)
		if err != nil {
			return fmt.Errorf("login: %q: %w", msg, err)
		}
		r.litUID = uint32(uid)
	case loginproto.ControlCompress:
		r.tagged(arg)
		return r.m.compress(arg)
	default:
		return fmt.Errorf("%w %q", errUnknownControl, msg)
	}
	return nil
}

// forward sends backend data to the client, following it line by line: where
// a reply starts, where a literal is, which "+" to keep back.
func (r *resumable) forward(p []byte) error {
	for len(p) > 0 {
		l := &r.lex
		var seg []byte
		if l.inLit > 0 {
			k := min(int64(len(p)), l.inLit)
			seg, p = p[:k], p[k:]
			l.inLit -= k
			if err := r.out(seg); err != nil {
				return err
			}
			continue
		}
		if l.lineStart {
			l.lineStart = false
			l.tail = l.tail[:0]
			l.head = l.head[:0]
			if r.dropping = p[0] == '+' && r.swallow > 0; r.dropping {
				r.swallow--
			} else {
				r.respBytes, r.respUID, r.litUID = 0, r.litUID, 0
				if p[0] == '+' {
					r.signalSync("", true)
				}
				r.byeSeen = r.byeSeen || bytes.HasPrefix(p, []byte("* BYE"))
			}
		}
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			seg, p = p, nil
		} else {
			seg, p = p[:i+1], p[i+1:]
		}
		l.head = append(l.head, seg[:min(len(seg), cap(l.head)-len(l.head))]...)
		l.tail = append(l.tail, seg[max(0, len(seg)-cap(l.tail)):]...)
		if len(l.tail) > cap(l.tail) {
			l.tail = l.tail[len(l.tail)-cap(l.tail):]
		}
		if err := r.out(seg); err != nil {
			return err
		}
		if i >= 0 {
			if n, ok := literalAtEnd(l.tail); ok {
				l.inLit = n
				l.tail = l.tail[:0]
			} else {
				if !r.dropping {
					r.answered(l.head)
					if err := r.refuseFollowing(l.head); err != nil {
						return err
					}
				}
				l.lineStart = true
				r.dropping = false
			}
		}
	}
	return nil
}

func (r *resumable) out(seg []byte) error {
	if r.dropping {
		return nil
	}
	r.respBytes += int64(len(seg))
	return r.toClient(seg)
}

func (r *resumable) toClient(p []byte) error {
	if r.m.on {
		return r.m.deflate(p)
	}
	_, err := r.m.client.Write(p)
	return err
}

// resume opens the session again after its leg broke, and says whether it did.
func (r *resumable) resume(cause error) bool {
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
	case r.loggingOut():
		skip = "logout"
	}
	if skip != "" {
		resumeSkipped.WithLabelValues(string(r.s.opts.Protocol), skip).Inc()
		r.log.Debug("login: resume not tried", "user", r.authUser, "session", r.sessID, "reason", skip, "err", cause)
		return false
	}
	reason, cont := r.resumeCheck()
	if inFlight, first := r.selectInFlight(); reason == "" && inFlight {
		// A failed SELECT leaves no folder selected (RFC 9051 §6.3.2); a command
		// before it needs the folder, which the next backend could not then drop.
		if cont != nil || !first {
			reason = dropRefused
		} else if r.snap, reason = deselected(r.snap); reason != "" {
			reason = dropRefused
		}
	}
	if reason != "" {
		r.giveUp(reason, cause)
		return false
	}
	r.mu.Lock()
	r.resuming = true
	r.mu.Unlock()

	st, addr, reason := r.reopen(cont)
	if reason != "" {
		r.giveUp(reason, cause)
		return false
	}
	r.swap(st, addr, cont)
	reason, waited := r.replay(cont)
	if reason != "" {
		r.giveUp(reason, cause)
		return false
	}
	// The histogram is the time to replace the backend leg; the wait for a
	// held command the client is still sending is not in it.
	took := time.Since(start) - waited
	resumeSeconds.WithLabelValues(string(r.s.opts.Protocol)).Observe(took.Seconds())
	sessionsResumed.WithLabelValues(string(r.s.opts.Protocol)).Inc()
	r.log.Info("login: session resumed", "user", r.authUser, "session", r.sessID, "backend", addr,
		"wait_ms", took.Milliseconds(), "held_wait_ms", waited.Milliseconds(), "cont", cont != nil, "err", cause)
	return true
}

func (r *resumable) loggingOut() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.inflight {
		if c.name == "LOGOUT" {
			return true
		}
	}
	return false
}

// selectInFlight says a SELECT or EXAMINE had not been answered at the break,
// and first says nothing before it waits for its reply.
func (r *resumable) selectInFlight() (inFlight, first bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, c := range r.inflight {
		if c.name == "SELECT" || c.name == "EXAMINE" {
			return true, i == 0
		}
	}
	return false, false
}

// deselected is the snapshot b with no folder selected; the extensions and
// NOTIFY stay, as a failed SELECT leaves them. A reason when b does not decode.
func deselected(b []byte) ([]byte, string) {
	st, err := loginproto.DecodeSnapshot(b)
	if err != nil {
		return nil, "refused"
	}
	if st.Selected == "" {
		return b, ""
	}
	return (&loginproto.Snapshot{Seq: st.Seq, Enabled: st.Enabled, Notify: st.Notify}).Encode(), ""
}

// resumeCheck is why the session cannot be resumed, or the FETCH to continue.
func (r *resumable) resumeCheck() (string, *loginproto.FetchCont) {
	switch {
	case r.noSnap == loginproto.NoSnapPassword:
		return dropPassword, nil
	case !r.canResume || r.ticket == "":
		return dropNotResumable, nil
	case r.snap == nil:
		return dropNoSnapshot, nil
	case r.viewOpen:
		return dropViewOpen, nil
	case r.lex.lineStart && !r.dropping:
		return "", nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.respUID == 0 || len(r.inflight) == 0 {
		return dropMidLine, nil
	}
	head := r.inflight[0]
	if (head.name != "FETCH" && head.name != "UID FETCH") || !head.complete || head.raw == nil {
		return dropMidLine, nil
	}
	return "", &loginproto.FetchCont{UID: r.respUID, Skip: r.respBytes, Command: head.raw}
}

// windowNow reads the clock of the resume window.
func (s *Server) windowNow() time.Time {
	if s.opts.WindowClock != nil {
		return s.opts.WindowClock()
	}
	return time.Now()
}

// reopen tries the backend the director names, on the clock of §4.3, until
// the window ends.
func (r *resumable) reopen(cont *loginproto.FetchCont) (*leg.Start, string, string) {
	s := r.s
	deadline := s.windowNow().Add(s.opts.BackendResumeWindow)
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if deadline.Sub(s.windowNow()) < s.opts.ResumePace {
				return nil, "", dropWindow
			}
			time.Sleep(s.opts.ResumePace)
		}
		r.mu.Lock()
		ended := r.ended
		r.mu.Unlock()
		if ended {
			return nil, "", clientEnded
		}
		st, addr, final, err := r.attempt(cont)
		if err == nil {
			return st, addr, ""
		}
		if final != "" {
			r.log.Info("login: resume refused", "user", r.authUser, "session", r.sessID, "reason", final, "err", err)
			return nil, "", final
		}
		r.log.Debug("login: resume attempt failed", "user", r.authUser, "session", r.sessID, "attempt", attempt+1, "err", err)
	}
}

// attempt is one try: a token, the backend's address, the leg. A non-empty
// final reason ends the resume.
func (r *resumable) attempt(cont *loginproto.FetchCont) (*leg.Start, string, string, error) {
	s := r.s
	cl, err := s.authClient()
	if err != nil {
		return nil, "", "", err
	}
	tok, err := cl.Resume(r.authUser, r.sessID, r.ticket, wardenService(s.opts.Protocol), r.clientIP, r.localIP)
	var refused *authclient.ErrResumeRefused
	if errors.As(err, &refused) {
		return nil, "", dropCredential, err
	}
	if err != nil {
		return nil, "", "", err
	}
	addr := s.opts.BackendAddr
	if addr == "" {
		if addr, err = s.directorLookup(r.authUser, r.tag); err != nil {
			return nil, "", "", err
		}
		addr = s.applyBackendPort(addr)
	}
	conn, err := dialBackendFn(addr, s.opts.BackendTLS, time.Now().Add(s.opts.ResumePace), s.opts.BackendUserTimeout)
	if err != nil {
		s.reportUnreachable(addr)
		return nil, addr, "", err
	}
	conn.SetDeadline(time.Now().Add(s.opts.ResumePace)) //nolint:errcheck
	rd := bufio.NewReaderSize(conn, 4096)
	st, err := leg.Resume(conn, rd, loginproto.Preamble{Addr: r.clientIP, SessionID: r.sessID, User: r.authUser,
		Token: tok, Mux: true, Snap: true, Resume: r.snap, Cont: cont}, lineio.MaxClient)
	var bye *leg.ErrRefused
	if err != nil {
		conn.Close() //nolint:errcheck
		if errors.As(err, &bye) {
			return nil, addr, dropRefused, err
		}
		return nil, addr, "", err
	}
	conn.SetDeadline(time.Time{}) //nolint:errcheck
	r.mu.Lock()
	r.conn = conn
	r.mu.Unlock()
	return st, addr, "", nil
}

// swap makes the new leg the session's: this pod's record, the director's
// and warden's (§4.6).
func (r *resumable) swap(st *leg.Start, addr string, cont *loginproto.FetchCont) {
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	r.m.demux, r.m.backend = st.Demux, conn
	r.canResume, r.noSnap = st.CanResume, st.NoSnap
	r.noteLeg()
	r.viewOpen, r.snapParts, r.byeSeen = false, nil, false
	if cont == nil {
		r.lex = newReplyLexer()
		r.respUID, r.respBytes, r.litUID = 0, 0, 0
	}
	r.s.sessionMoved(r.sess, conn, addr)
}

// sessionMoved records a session's new backend: in this pod, with the
// director and with warden (§4.6).
func (s *Server) sessionMoved(sess *liveSession, conn net.Conn, addr string) {
	ip, _, _ := net.SplitHostPort(addr)
	s.announceMu.Lock()
	s.sessMu.Lock()
	sess.backendConn, sess.backendIP = conn, ip
	s.sessMu.Unlock()
	s.announceSessionLocked(sess)
	s.announceMu.Unlock()
	if s.opts.WardenAddr != "" {
		if err := s.wardenClient().Backend(sess.id, ip); err != nil {
			slog.Debug("login: warden backend push after resume", "session", sess.id, "err", err)
		}
	}
}

// replay settles the commands in flight and the held ones on the new leg,
// then lets the client's commands through again (§5).
func (r *resumable) replay(cont *loginproto.FetchCont) (string, time.Duration) {
	var waited time.Duration
	r.mu.Lock()
	list := append([]*resumeCmd(nil), r.inflight...)
	conn := r.conn
	syncTag := r.syncTag
	r.mu.Unlock()
	var refuse []*resumeCmd
	// prev is the last tag sent to the new backend: a refusal goes out after
	// its tagged reply, or at once when nothing sent is before it.
	prev := ""
	later := func(c *resumeCmd) bool {
		if prev == "" {
			return false
		}
		if r.refuseAfter == nil {
			r.refuseAfter = make(map[string][]string)
		}
		r.refuseAfter[prev] = append(r.refuseAfter[prev], c.tag)
		r.mu.Lock()
		r.drop(c)
		r.mu.Unlock()
		return true
	}
	for i, c := range list {
		if cont != nil && i == 0 {
			// The backend runs it from where its reply broke; a refusal behind
			// it waits for its tagged line, not inside its literal.
			prev = c.tag
			continue
		}
		// One step under r.mu: a command not complete is held at once, and
		// one that completed() took first goes the way of the complete ones.
		r.mu.Lock()
		complete := c.complete
		if !complete && c.tag != syncTag {
			// Still arriving: its rest is held and goes with the held ones.
			r.hold(c)
			r.drop(c)
		}
		idleDone, raw, refused := c.idleDone, c.raw, c.refuse
		r.mu.Unlock()
		switch {
		case !complete && c.tag == syncTag:
			r.signalSync(c.tag, false)
			if !later(c) {
				refuse = append(refuse, c)
			}
		case !complete:
		case c.name == "IDLE":
			b := []byte(c.tag + " IDLE\r\n")
			if idleDone {
				b = append(b, "DONE\r\n"...)
			}
			r.swallow++
			conn.Write(b) //nolint:errcheck
			prev = c.tag
		case raw != nil && !refused:
			r.swallow += syncLiterals(raw)
			conn.Write(raw) //nolint:errcheck
			prev = c.tag
		default:
			if !later(c) {
				refuse = append(refuse, c)
			}
		}
	}
	for _, c := range refuse {
		r.mu.Lock()
		r.drop(c)
		r.mu.Unlock()
		if err := r.refuse(c.tag); err != nil {
			return clientEnded, waited
		}
	}
	for {
		r.mu.Lock()
		if r.heldFull {
			r.mu.Unlock()
			return dropHeldFull, waited
		}
		batch := r.held
		r.held = nil
		if len(batch) == 0 && r.reading > 0 && !r.ended {
			// A held command is still being read from the client. The resume
			// is not over until it is: it then goes on or is refused here,
			// like the other held ones. Until the client's command is read
			// whole, no reply of the new backend goes to the client.
			start := time.Now()
			for r.reading > 0 && !r.ended {
				r.readCond().Wait()
			}
			waited += time.Since(start)
			r.mu.Unlock()
			continue
		}
		if r.ended {
			r.mu.Unlock()
			return clientEnded, waited
		}
		if len(batch) == 0 {
			r.resuming = false
			r.mu.Unlock()
			return "", waited
		}
		for _, c := range batch {
			if heldGoesOn(c) {
				c.held = false
				r.inflight = append(r.inflight, c)
			}
		}
		r.mu.Unlock()
		for _, c := range batch {
			if !heldGoesOn(c) {
				if later(c) {
					continue
				}
				if err := r.refuse(c.tag); err != nil {
					return clientEnded, waited
				}
				continue
			}
			conn.Write(c.raw) //nolint:errcheck
			prev = c.tag
		}
	}
}

// heldGoesOn says a held command is sent to the new backend: whole, with no
// literal, and not begun on the old one unless it can be sent again.
func heldGoesOn(c *resumeCmd) bool {
	return !c.literal && !c.refuse && c.raw != nil && (!c.sent || replayable[c.name])
}

// refuse answers a command this pod could not carry across the break.
func (r *resumable) refuse(tag string) error {
	err := r.toClient([]byte(tag + " NO [UNAVAILABLE] Server restarted, command not completed\r\n"))
	r.m.dict = nil
	return err
}

// giveUp ends a session that is not resumed: BYE when a line can still be
// sent, and the counter.
func (r *resumable) giveUp(reason string, cause error) {
	if reason == clientEnded {
		r.log.Debug("login: client left during a resume", "user", r.authUser, "session", r.sessID, "err", cause)
		r.end()
		r.sess.clientConn.Close() //nolint:errcheck
		return
	}
	sessionsDropped.WithLabelValues(string(r.s.opts.Protocol), reason).Inc()
	r.log.Info("login: session not resumed", "user", r.authUser, "session", r.sessID, "reason", reason, "err", cause)
	if r.lex.lineStart && !r.dropping {
		r.toClient([]byte("* BYE [UNAVAILABLE] Server restarting, please log in again\r\n")) //nolint:errcheck
	}
	r.end()
	r.sess.clientConn.Close() //nolint:errcheck
}

// syncLiterals counts the synchronizing literals of a command as sent, each
// of which the backend answers with "+".
func syncLiterals(b []byte) int {
	n := 0
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			break
		}
		line := b[:i+1]
		b = b[i+1:]
		size, ok := literalAtEnd(line)
		if !ok {
			continue
		}
		if !bytes.Contains(line[bytes.LastIndexByte(line, '{'):], []byte("+}")) {
			n++
		}
		b = b[min(int64(len(b)), size):]
	}
	return n
}

// readRawLine reads one line as sent, LF included, within the client line
// bound.
func readRawLine(rd *bufio.Reader) ([]byte, error) {
	bound := lineio.MaxClient
	var line []byte
	for {
		part, err := rd.ReadSlice('\n')
		line = append(line, part...)
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
		if len(line) > bound {
			return nil, fmt.Errorf("login: command line over %d bytes", bound)
		}
	}
}

// commandName is a command line's tag and name, UID with its command.
func commandName(line []byte) (string, string) {
	f := strings.Fields(string(bytes.TrimRight(line, "\r\n")))
	if len(f) < 2 {
		return "", ""
	}
	name := strings.ToUpper(f[1])
	if name == "UID" && len(f) > 2 {
		name += " " + strings.ToUpper(f[2])
	}
	return f[0], name
}
