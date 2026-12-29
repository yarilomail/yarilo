package managesieve

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"strconv"
	"unicode"
	"unicode/utf8"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

type session struct {
	conn              net.Conn
	r                 *bufio.Reader
	w                 *bufio.Writer
	username          string
	homeDir           string
	store             sieve.ScriptStore
	maxSize           int
	maxScripts        int
	maxStorage        int
	maxLine           int64
	closing           bool
	allowedExtensions sieve.ExtensionSet
	maxRedirects      int
	// sid is the warden session correlation ID from the login-proxy preamble
	// (loginproto.PreambleConn.SessionID) - included on every command
	// dispatch and error line so a session's activity greps as one thread.
	sid string
	// mux is the multiplexed stream to a login pod that resumes sessions;
	// nil on a plain one.
	mux controller
	end *endWriter
}

// controller sends a side-channel frame on the multiplexed stream, in order
// with the data written before it (loginproto.PreambleConn).
type controller interface {
	Control(msg string) error
	// WriteControl writes p and msgs with the end of p and msgs in one write.
	WriteControl(p []byte, msgs ...string) error
}

// useMux puts the session on the multiplexed stream m.
func (s *session) useMux(m controller) {
	s.end = &endWriter{conn: s.conn, mux: m}
	s.mux, s.w = m, bufio.NewWriter(s.end)
}

// endWriter is the session's writer on the multiplexed stream: in endReply the
// last data of a reply goes out with its DONE frame in one write (#3078).
type endWriter struct {
	conn          io.Writer
	mux           controller
	ending, ended bool
}

func (e *endWriter) Write(p []byte) (int, error) {
	if !e.ending {
		return e.conn.Write(p)
	}
	e.ended = true
	if err := e.mux.WriteControl(p, loginproto.ControlDone); err != nil {
		return 0, err
	}
	return len(p), nil
}

// endReply sends what the reply wrote and, on the multiplexed stream, the
// frame that says the reply is whole.
func (s *session) endReply() error {
	if s.mux == nil {
		return s.w.Flush()
	}
	s.end.ending, s.end.ended = true, false
	err := s.w.Flush()
	s.end.ending = false
	if err != nil || s.end.ended {
		return err
	}
	return s.mux.Control(loginproto.ControlDone)
}

func (s *session) serve(ctx context.Context) {
	defer s.conn.Close()
	// Every lock this session takes announces the session (#1672).
	ctx = locks.WithID(ctx, s.sid)

	if err := writeCapabilities(s.w, sieve.EffectiveExtensions(s.allowedExtensions), s.maxRedirects); err != nil {
		return
	}
	if err := writeOK(s.w, "ManageSieve ready."); err != nil {
		return
	}
	if err := s.endReply(); err != nil {
		return
	}

	for {
		if ctx.Err() != nil {
			_ = writeBYE(s.w, "Server shutting down.")
			_ = s.endReply()
			return
		}

		cmd, err := readAtom(s.r, int(s.argLimit().max))
		if err != nil {
			return
		}
		if cmd == "" {
			skipLine(s.r)
			continue
		}
		slog.Debug("managesieve: command", "sid", s.sid, "user", s.username, "cmd", cmd)

		switch cmd {
		case "CAPABILITY":
			skipLine(s.r)
			s.handleCapability()
		case "LISTSCRIPTS":
			skipLine(s.r)
			s.handleListScripts(ctx)
		case "PUTSCRIPT":
			s.handlePutScript(ctx)
		case "GETSCRIPT":
			s.handleGetScript(ctx)
		case "SETACTIVE":
			s.handleSetActive(ctx)
		case "DELETESCRIPT":
			s.handleDeleteScript(ctx)
		case "CHECKSCRIPT":
			s.handleCheckScript()
		case "HAVESPACE":
			s.handleHaveSpace(ctx)
		case "RENAMESCRIPT":
			s.handleRenameScript(ctx)
		case "NOOP":
			s.handleNoop()
		case "LOGOUT":
			skipLine(s.r)
			_ = writeBYE(s.w, "Logging out.")
			_ = s.endReply()
			return
		default:
			skipLine(s.r)
			_ = writeNO(s.w, "", fmt.Sprintf("Unknown command: %s", cmd))
		}
		if s.closing {
			_ = writeBYE(s.w, "Literal size too large.")
		}
		if err := s.endReply(); err != nil || s.closing {
			return
		}
	}
}

func (s *session) argLimit() literalLimit {
	return literalLimit{max: s.maxLine, msg: "Literal size too large."}
}

// scriptLimit: sieve_max_script_size 0 lifts the limit.
func (s *session) scriptLimit() literalLimit {
	limit := int64(s.maxSize)
	if limit == 0 {
		limit = math.MaxInt64
	}
	return literalLimit{max: limit, code: "QUOTA/MAXSIZE", msg: fmt.Sprintf("Script is too large (max %d bytes).", s.maxSize)}
}

// argError answers a bad argument. A literal over its limit that the client
// is already sending ends the session: the next command cannot be found.
func (s *session) argError(err error, msg string) {
	var big *literalTooLarge
	if errors.As(err, &big) {
		_ = writeNO(s.w, big.lim.code, big.lim.msg)
		s.closing = !big.sync
		return
	}
	skipLine(s.r)
	_ = writeNO(s.w, "", msg)
}

// storeRefusal answers a failed script write: a lock that another session
// still holds when the wait ends is NO (TRYLATER), not a server error (#3081).
func (s *session) storeRefusal(err error, msg string) {
	if errors.Is(err, locks.ErrBusy) || errors.Is(err, locks.ErrUnavailable) {
		_ = writeNO(s.w, "TRYLATER", "Another session is changing the scripts, try again.")
		return
	}
	_ = writeNO(s.w, "", msg)
}

func (s *session) handleCapability() {
	if err := writeCapabilities(s.w, sieve.EffectiveExtensions(s.allowedExtensions), s.maxRedirects); err != nil {
		return
	}
	_ = writeOK(s.w, "CAPABILITY completed.")
}

func (s *session) handleListScripts(ctx context.Context) {
	names, err := s.store.ListScripts(ctx, s.username, s.homeDir)
	if err != nil {
		slog.Error("managesieve: list scripts", "sid", s.sid, "user", s.username, "err", err)
		_ = writeNO(s.w, "", "Server error listing scripts.")
		return
	}
	active, err := s.store.ActiveScriptName(ctx, s.username, s.homeDir)
	if err != nil {
		slog.Error("managesieve: active script", "sid", s.sid, "user", s.username, "err", err)
		_ = writeNO(s.w, "", "Server error reading active script name.")
		return
	}
	for _, name := range names {
		if name == active {
			if _, err := fmt.Fprintf(s.w, "%s ACTIVE\r\n", quoteStr(name)); err != nil {
				return
			}
		} else {
			if _, err := fmt.Fprintf(s.w, "%s\r\n", quoteStr(name)); err != nil {
				return
			}
		}
	}
	_ = writeOK(s.w, "LISTSCRIPTS completed.")
}

func (s *session) handlePutScript(ctx context.Context) {
	name, err := readString(s.r, nil, s.argLimit())
	if err != nil {
		s.argError(err, "Bad script name.")
		return
	}
	cont := func() error { return writeContinue(s.w) }
	src, err := readLastArg(s.r, cont, s.scriptLimit())
	if err != nil {
		s.argError(err, "Bad script content.")
		return
	}

	nameStr := string(name)
	if !s.writeAllowed(ctx, nameStr, src) {
		return
	}

	if err := s.store.SaveScript(ctx, s.username, s.homeDir, nameStr, src); err != nil {
		slog.Error("managesieve: put script", "sid", s.sid, "user", s.username, "script", nameStr, "err", err)
		s.storeRefusal(err, "Server error storing script.")
		return
	}
	slog.Info("managesieve: script stored", "sid", s.sid, "user", s.username, "script", nameStr, "bytes", len(src))
	_ = writeOK(s.w, "PUTSCRIPT completed.")
}

func (s *session) handleGetScript(ctx context.Context) {
	name, err := readLastArg(s.r, nil, s.argLimit())
	if err != nil {
		s.argError(err, "Bad script name.")
		return
	}

	nameStr := string(name)
	if !sieve.ValidScriptName(nameStr) {
		_ = writeNO(s.w, "", "Invalid script name.")
		return
	}
	src, found, err := s.store.GetScript(ctx, s.username, s.homeDir, nameStr)
	if err != nil {
		slog.Error("managesieve: get script", "sid", s.sid, "user", s.username, "script", nameStr, "err", err)
		_ = writeNO(s.w, "", "Server error retrieving script.")
		return
	}
	if !found {
		_ = writeNO(s.w, "NONEXISTENT", "Script does not exist.")
		return
	}
	if err := writeLiteral(s.w, src); err != nil {
		return
	}
	_, _ = s.w.WriteString(crlf)
	_ = writeOK(s.w, "GETSCRIPT completed.")
}

func (s *session) handleSetActive(ctx context.Context) {
	name, err := readLastArg(s.r, nil, s.argLimit())
	if err != nil {
		s.argError(err, "Bad script name.")
		return
	}

	nameStr := string(name)
	if nameStr == "" {
		if err := s.store.Deactivate(ctx, s.username, s.homeDir); err != nil {
			slog.Error("managesieve: deactivate", "sid", s.sid, "user", s.username, "err", err)
			s.storeRefusal(err, "Server error deactivating script.")
			return
		}
		slog.Info("managesieve: script deactivated", "sid", s.sid, "user", s.username)
		_ = writeOK(s.w, "SETACTIVE completed.")
		return
	}
	if !sieve.ValidScriptName(nameStr) {
		_ = writeNO(s.w, "", "Invalid script name.")
		return
	}

	if nameStr == s.store.DefaultScriptName() {
		_ = writeNO(s.w, "NONEXISTENT", "Script does not exist.")
		return
	}

	_, found, err := s.store.GetScript(ctx, s.username, s.homeDir, nameStr)
	if err != nil {
		slog.Error("managesieve: setactive check", "sid", s.sid, "user", s.username, "err", err)
		_ = writeNO(s.w, "", "Server error.")
		return
	}
	if !found {
		_ = writeNO(s.w, "NONEXISTENT", "Script does not exist.")
		return
	}

	if err := s.store.SetActive(ctx, s.username, s.homeDir, nameStr); err != nil {
		slog.Error("managesieve: set active", "sid", s.sid, "user", s.username, "script", nameStr, "err", err)
		s.storeRefusal(err, "Server error activating script.")
		return
	}
	slog.Info("managesieve: script activated", "sid", s.sid, "user", s.username, "script", nameStr)
	_ = writeOK(s.w, "SETACTIVE completed.")
}

func (s *session) handleDeleteScript(ctx context.Context) {
	name, err := readLastArg(s.r, nil, s.argLimit())
	if err != nil {
		s.argError(err, "Bad script name.")
		return
	}

	nameStr := string(name)
	if !sieve.ValidScriptName(nameStr) {
		_ = writeNO(s.w, "", "Invalid script name.")
		return
	}
	if nameStr == s.store.DefaultScriptName() {
		_ = writeNO(s.w, "", "Cannot delete reserved script.")
		return
	}

	_, found, err := s.store.GetScript(ctx, s.username, s.homeDir, nameStr)
	if err != nil {
		slog.Error("managesieve: delete check", "sid", s.sid, "user", s.username, "err", err)
		_ = writeNO(s.w, "", "Server error.")
		return
	}
	if !found {
		_ = writeNO(s.w, "NONEXISTENT", "Script does not exist.")
		return
	}

	active, err := s.store.ActiveScriptName(ctx, s.username, s.homeDir)
	if err != nil {
		slog.Error("managesieve: delete active check", "sid", s.sid, "user", s.username, "err", err)
		_ = writeNO(s.w, "", "Server error.")
		return
	}
	if active == nameStr {
		_ = writeNO(s.w, "ACTIVE", "Cannot delete the active script.")
		return
	}

	if err := s.store.DeleteScript(ctx, s.username, s.homeDir, nameStr); err != nil {
		slog.Error("managesieve: delete script", "sid", s.sid, "user", s.username, "script", nameStr, "err", err)
		s.storeRefusal(err, "Server error deleting script.")
		return
	}
	slog.Info("managesieve: script deleted", "sid", s.sid, "user", s.username, "script", nameStr)
	_ = writeOK(s.w, "DELETESCRIPT completed.")
}

func (s *session) handleCheckScript() {
	cont := func() error { return writeContinue(s.w) }
	src, err := readLastArg(s.r, cont, s.scriptLimit())
	if err != nil {
		s.argError(err, "Bad script content.")
		return
	}

	if !s.answerRefusal("", s.writeRules().CheckContent(src)) {
		return
	}
	_ = writeOK(s.w, "CHECKSCRIPT completed.")
}

// writeRules are the checks a script passes before PUTSCRIPT stores it, the
// ones the backend API runs.
func (s *session) writeRules() sieve.WriteRules {
	return sieve.WriteRules{
		Store:        s.store,
		Quota:        sieve.Quota{MaxSize: s.maxSize, MaxScripts: s.maxScripts, MaxStorage: s.maxStorage},
		Extensions:   s.allowedExtensions,
		MaxRedirects: s.maxRedirects,
	}
}

// writeAllowed runs writeRules and answers NO, with the RFC 5804 code, for a
// script that breaks one.
func (s *session) writeAllowed(ctx context.Context, name string, src []byte) bool {
	return s.answerRefusal(name, s.writeRules().Check(ctx, s.username, s.homeDir, name, src))
}

// answerRefusal answers NO for a refused script and reports whether err was nil.
func (s *session) answerRefusal(name string, err error) bool {
	var ce *sieve.CheckError
	switch {
	case err == nil:
		return true
	case !errors.As(err, &ce):
		slog.Error("managesieve: script check", "sid", s.sid, "user", s.username, "script", name, "err", err)
		_ = writeNO(s.w, "", "Server error checking quota.")
	case ce.Step == sieve.StepName:
		_ = writeNO(s.w, "", "Invalid script name.")
	case ce.Step == sieve.StepReserved:
		_ = writeNO(s.w, "", "Script name is reserved.")
	case ce.Step == sieve.StepQuota:
		s.quotaNO(ce.Quota)
	case ce.Step == sieve.StepCompile:
		_ = writeNO(s.w, "", fmt.Sprintf("Script error: %s", ce.Text))
	case ce.Step == sieve.StepForbidden:
		_ = writeNO(s.w, "FORBIDDEN", ucFirst(ce.Text)+".")
	default:
		_ = writeNO(s.w, "", "Script error: "+ce.Text+".")
	}
	return false
}

// quotaNO answers the quota code of qe.
func (s *session) quotaNO(qe *sieve.QuotaExceededError) {
	switch qe.Kind {
	case sieve.QuotaMaxScripts:
		_ = writeNO(s.w, "QUOTA/MAXSCRIPTS", ucFirst(qe.Error())+".")
	case sieve.QuotaMaxStorage:
		_ = writeNO(s.w, "QUOTA/MAXSTORAGE", ucFirst(qe.Error())+".")
	default:
		_ = writeNO(s.w, "QUOTA/MAXSIZE", ucFirst(qe.Error())+".")
	}
}

// withinQuota answers NO with the RFC 5804 quota code when the save would
// break a limit.
func (s *session) withinQuota(ctx context.Context, name string, size int) bool {
	err := sieve.CheckQuota(ctx, s.store, s.username, s.homeDir, name, size,
		sieve.Quota{MaxSize: s.maxSize, MaxScripts: s.maxScripts, MaxStorage: s.maxStorage})
	var qe *sieve.QuotaExceededError
	switch {
	case err == nil:
		return true
	case errors.As(err, &qe):
		s.quotaNO(qe)
	default:
		slog.Error("managesieve: quota check", "sid", s.sid, "user", s.username, "script", name, "err", err)
		_ = writeNO(s.w, "", "Server error checking quota.")
	}
	return false
}

func (s *session) handleHaveSpace(ctx context.Context) {
	name, err := readString(s.r, nil, s.argLimit())
	if err != nil {
		s.argError(err, "Invalid string for scriptname.")
		return
	}
	sizeArg, err := readAtom(s.r, int(s.maxLine))
	skipLine(s.r)
	if err != nil {
		_ = writeNO(s.w, "", "Invalid scriptsize argument.")
		return
	}
	size, err := strconv.ParseUint(sizeArg, 10, 63)
	if err != nil {
		_ = writeNO(s.w, "", "Invalid scriptsize argument.")
		return
	}
	nameStr := string(name)
	if !sieve.ValidScriptName(nameStr) {
		_ = writeNO(s.w, "", "Invalid script name.")
		return
	}
	if nameStr == s.store.DefaultScriptName() {
		_ = writeNO(s.w, "", "Script name is reserved.")
		return
	}
	if size == 0 {
		_ = writeNO(s.w, "", "Cannot upload empty script.")
		return
	}
	if !s.withinQuota(ctx, nameStr, int(size)) {
		return
	}
	_ = writeOK(s.w, "Putscript would succeed.")
}

func (s *session) handleRenameScript(ctx context.Context) {
	oldName, err := readString(s.r, nil, s.argLimit())
	if err != nil {
		s.argError(err, "Bad old script name.")
		return
	}
	newName, err := readLastArg(s.r, nil, s.argLimit())
	if err != nil {
		s.argError(err, "Bad new script name.")
		return
	}

	oldStr, newStr := string(oldName), string(newName)
	if !sieve.ValidScriptName(oldStr) || !sieve.ValidScriptName(newStr) {
		_ = writeNO(s.w, "", "Invalid script name.")
		return
	}

	if oldStr == s.store.DefaultScriptName() || newStr == s.store.DefaultScriptName() {
		_ = writeNO(s.w, "", "Script name is reserved.")
		return
	}

	_, found, err := s.store.GetScript(ctx, s.username, s.homeDir, oldStr)
	if err != nil {
		slog.Error("managesieve: rename get", "sid", s.sid, "user", s.username, "err", err)
		_ = writeNO(s.w, "", "Server error.")
		return
	}
	if !found {
		_ = writeNO(s.w, "NONEXISTENT", "Script does not exist.")
		return
	}

	if err := s.store.RenameScript(ctx, s.username, s.homeDir, oldStr, newStr); errors.Is(err, sieve.ErrScriptExists) {
		_ = writeNO(s.w, "ALREADYEXISTS", "Target script already exists.")
		return
	} else if err != nil {
		slog.Error("managesieve: rename script", "sid", s.sid, "user", s.username, "old", oldStr, "new", newStr, "err", err)
		s.storeRefusal(err, "Server error renaming script.")
		return
	}

	slog.Info("managesieve: script renamed", "sid", s.sid, "user", s.username, "old", oldStr, "new", newStr)
	_ = writeOK(s.w, "RENAMESCRIPT completed.")
}

func (s *session) handleNoop() {
	skipWS(s.r)
	b, err := s.r.ReadByte()
	if err != nil || b == '\r' || b == '\n' {
		if err == nil && b == '\r' {
			_, _ = s.r.ReadByte()
		}
		_ = writeOK(s.w, "")
		return
	}
	_ = s.r.UnreadByte()

	tag, err := readLastArg(s.r, nil, s.argLimit())
	if err != nil {
		var big *literalTooLarge
		if errors.As(err, &big) {
			s.argError(err, "")
			return
		}
		_ = writeOK(s.w, "")
		return
	}
	_ = writeOK(s.w, string(tag))
}

func ucFirst(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}
