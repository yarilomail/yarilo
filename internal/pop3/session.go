package pop3

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-sasl"

	authrelay "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/oauth2"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/lineio"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

const maxBadCmds = 20

// idleTimeout is a var so a test can shorten it.
var idleTimeout = 10 * time.Minute

type pop3State int

const (
	stateAuth  pop3State = iota
	stateTrans           // authenticated, mailbox open
	stateDone
	statePreAuth // preamble received; mailbox setup pending
)

type session struct {
	// loginPassword is the password a login brought, kept only until the
	// user key is opened (user_key: password); keyRelease lets that key go.
	loginPassword      []byte
	keyRelease         func()
	srv                *Server
	conn               net.Conn
	br                 *bufio.Reader
	state              pop3State
	onTLS              bool
	remoteIP           net.IP   // real client IP; overridden by PreambleConn.RemoteAddr
	preAuthUser        string   // username from preamble; consumed in serve()
	preAuthHome        string   // userdb-resolved home from preamble
	preAuthMail        string   // userdb-resolved mail_location from preamble
	preAuthGroups      []string // userdb-resolved groups from preamble
	preAuthQuotaRules  []string // userdb-resolved quota rules from preamble
	preAuthVolatileDir string   // userdb-resolved volatile dir from preamble
	preAuthIndexDir    string   // userdb-resolved index dir from preamble
	preAuthControlDir  string   // userdb-resolved control dir from preamble
	preAuthAltDir      string   // userdb-resolved alt dir from preamble
	preAuthMailPath    string   // userdb-resolved mail root from preamble
	preAuthInboxPath   string   // userdb-resolved inbox path from preamble
	sid                string   // cross-service correlation ID from login-proxy

	// set after successful login
	sessionLockFile string // path to dotlock file; "" when not held
	lockToken       string // this hold of the dotlock: another hold has another
	limitIP         string // IP used for ConnLimit.Acquire; released in releaseLock
	cloneHeld       bool   // QuotaClone.Acquire taken at login; released in releaseLock
	pendingUser     string // temporary storage of USER arg before PASS arrives
	userInfo        *mailbox.UserInfo
	box             mailbox.Box
	folder          *mailbox.Folder
	msgs            []*mailbox.MessageMeta
	deleted         []bool
	seenMsgs        []bool // tracks messages fetched via RETR this session
	uidls           []string
	lastMsg         int  // highest seq number RETR'd (RFC 1460 LAST)
	markedCorrupt   bool // INBOX already flagged FSCKD this session; gate repeat marks

	badCmds int

	// The multiplexed stream to a login pod that resumes sessions: nil on a
	// plain one. rw buffers a reply until endReply.
	mux *loginproto.PreambleConn
	rw  *bufio.Writer
	end *endWriter
	// snapOn says the login pod keeps the listing and the marks; resume is
	// the snapshot this session opens from, cont the reply it goes on with.
	snapOn, resumed bool
	resume          []byte
	cont            *loginproto.FetchCont
}

func (s *Server) newSession(conn net.Conn) *session {
	ip := net.IPv4zero
	if tcp, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		ip = tcp.IP
	}
	sess := &session{
		srv:      s,
		conn:     conn,
		br:       bufio.NewReaderSize(conn, 4096),
		state:    stateAuth,
		remoteIP: ip,
	}
	if pc, ok := conn.(*loginproto.PreambleConn); ok {
		sess.preAuthUser = pc.Username
		sess.preAuthHome = pc.Home
		sess.preAuthMail = pc.MailLoc
		sess.preAuthGroups = pc.Groups
		sess.preAuthQuotaRules = pc.QuotaRules
		sess.preAuthVolatileDir = pc.VolatileDir
		sess.preAuthIndexDir = pc.IndexDir
		sess.preAuthControlDir = pc.ControlDir
		sess.preAuthAltDir = pc.AltDir
		sess.preAuthMailPath = pc.MailPath
		sess.preAuthInboxPath = pc.InboxPath
		sess.sid = pc.SessionID
		sess.loginPassword = pc.TakePassword()
		sess.state = statePreAuth
		if pc.Muxed() {
			sess.useMux(pc)
			sess.snapOn, sess.resume, sess.cont = pc.Snap, pc.Resume, pc.Cont
			sess.resumed = len(pc.Resume) > 0
		}
	}
	return sess
}

func (s *session) serve() {
	defer s.conn.Close()
	defer s.releaseLock()

	s.setDeadline()
	if s.state == statePreAuth {
		// Before the greeting, as the IMAP path does: the proxy answers the
		// client with this first line, so it must be the session's state (#1776).
		if !s.completePreAuth() {
			s.endReply()
			return
		}
		s.announce()
	}
	s.ok("yarilo POP3 server ready")
	s.endReply()
	if s.cont != nil {
		s.continueReply()
	}

	for s.state != stateDone {
		line, err := s.readLine()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				s.endSession("idle")
			}
			break
		}
		s.setDeadline()
		s.dispatch(line)
		if s.badCmds >= maxBadCmds {
			s.writeErr("too many errors, closing")
			s.endReply(loginproto.ControlEnd + " bad_commands")
			break
		}
		s.endReply()
	}
	if s.state == stateTrans {
		s.applyReadMarks()
	}
	s.autoexpunge()
}

// applyReadMarks ends a session that saw no QUIT: the reads are kept, the
// deletions are not, as RFC 1939 §6 has no UPDATE state without QUIT (#3055).
func (s *session) applyReadMarks() {
	if s.srv.opts.NoFlagUpdates {
		return
	}
	adds := make(map[uint32][]string)
	for i, seen := range s.seenMsgs {
		if seen {
			adds[s.msgs[i].UID] = []string{`\Seen`}
		}
	}
	flags := s.writeFlagBatch(adds)
	slog.Debug("pop3: read marks without quit",
		"sid", s.sid, "user", s.userInfo.Username,
		"seen_updates", flags.applied,
		"index_refused", flags.indexRefused, "store_refused", flags.storeRefused)
}

func (s *session) dispatch(line string) {
	cmd, arg, _ := strings.Cut(line, " ")
	cmd = strings.ToUpper(strings.TrimSpace(cmd))
	arg = strings.TrimSpace(arg)

	// arg omitted: USER/PASS carry credentials in the clear
	user := s.preAuthUser
	if s.userInfo != nil {
		user = s.userInfo.Username
	}
	slog.Debug("pop3: command", "sid", s.sid, "user", user, "cmd", cmd)

	switch s.state {
	case stateAuth:
		s.handleAuth(cmd, arg)
	case stateTrans:
		s.handleTrans(cmd, arg)
	}
}

// ---- AUTH state ------------------------------------------------------------

func (s *session) handleAuth(cmd, arg string) {
	switch cmd {
	case "CAPA":
		s.sendCapa()
	case "USER":
		s.cmdUser(arg)
	case "PASS":
		s.cmdPass(arg)
	case "AUTH":
		s.cmdSASLAuth(arg)
	case "QUIT":
		s.ok("yarilo signing off")
		s.state = stateDone
	case "STLS":
		s.cmdSTLS()
	default:
		s.badCmd()
	}
}

func (s *session) cmdUser(arg string) {
	if !s.offers("PLAIN") {
		s.writeErr("USER is disabled: PLAIN is not offered")
		return
	}
	if arg == "" {
		s.writeErr("missing username")
		return
	}
	s.pendingUser = arg
	s.ok("send PASS")
}

func (s *session) cmdPass(arg string) {
	if s.pendingUser == "" {
		s.writeErr("USER required before PASS")
		return
	}
	username := s.pendingUser
	s.pendingUser = ""
	s.finishAuth("", username, arg)
}

// cmdSASLAuth handles "AUTH <mech> [<base64-init>]" (RFC 5034).
func (s *session) cmdSASLAuth(arg string) {
	parts := strings.SplitN(arg, " ", 2)
	if len(parts) == 0 || parts[0] == "" {
		s.writeErr("missing mechanism")
		return
	}
	mech := strings.ToUpper(parts[0])
	if !s.offers(mech) {
		s.writeErr("unsupported mechanism")
		return
	}
	switch mech {
	case "PLAIN":
		s.handleSASLPlain(parts)
	case "OAUTHBEARER":
		if !s.srv.opts.OAuth2Enabled {
			s.writeErr("unsupported mechanism")
			return
		}
		s.handleSASLOAuthBearer(parts)
	case "XOAUTH2":
		if !s.srv.opts.OAuth2Enabled {
			s.writeErr("unsupported mechanism")
			return
		}
		s.handleSASLXOAuth2(parts)
	case "SCRAM-SHA-256":
		s.handleSASLScram(parts, false, s.scramSha256Builder())
	case "SCRAM-SHA-256-PLUS":
		s.handleSASLScram(parts, true, s.scramSha256Builder())
	case "SCRAM-SHA-1":
		s.handleSASLScram(parts, false, s.scramSha1Builder())
	case "SCRAM-SHA-1-PLUS":
		s.handleSASLScram(parts, true, s.scramSha1Builder())
	default:
		s.writeErr("unsupported mechanism")
	}
}

// onSuccessFn takes the whole answer: a session resolves storage from it, and
// a name alone sends it to the global mail location (#1890).
type onSuccessFn func(*protocol.AuthResponse) error

// errNoAuthService is what a session answers when no auth service is wired: a
// startup check refuses that config, so reaching it is a bug, not a state.
var errNoAuthService = errors.New("pop3: no auth service configured")

// scramBuilder wires one digest family (SHA-1 or SHA-256) for handleSASLScram.
type scramBuilder struct {
	supported bool
	nonPlus   func(onSuccess onSuccessFn) sasl.Server
	plus      func(cb []byte, onSuccess onSuccessFn) sasl.Server
}

func (s *session) scramSha256Builder() scramBuilder {
	return s.relayBuilder(sasl.ScramSha256, sasl.ScramSha256Plus)
}

// relayBuilder runs the mechanism in the auth service when a relay is
// configured, and says so: the session then holds no verifier at all (#1733).
func (s *session) relayBuilder(mech, plusMech string) scramBuilder {
	relay := s.srv.opts.AuthRelay
	if relay == nil {
		return scramBuilder{}
	}
	announced := map[string]bool{}
	for _, m := range relay.Mechanisms() {
		announced[m] = true
	}
	if !announced[mech] {
		return scramBuilder{}
	}
	build := func(m string, cb []byte, f onSuccessFn) sasl.Server {
		srv := authrelay.NewRelayServer(relay, m, "pop3", s.remoteIP.String(), loginproto.LocalIP(s.conn), s.sid, cb)
		srv.OnSuccess = func(res *authrelay.AuthResult) error { return f(res.Response()) }
		return srv
	}
	return scramBuilder{
		supported: true,
		nonPlus:   func(f onSuccessFn) sasl.Server { return build(mech, nil, f) },
		plus:      func(cb []byte, f onSuccessFn) sasl.Server { return build(plusMech, cb, f) },
	}
}

func (s *session) scramSha1Builder() scramBuilder {
	return s.relayBuilder(sasl.ScramSha1, sasl.ScramSha1Plus)
}

// handleSASLScram handles AUTH SCRAM-SHA-{1,256}[-PLUS] (RFC 5802 / RFC 7677).
func (s *session) handleSASLScram(parts []string, plus bool, b scramBuilder) {
	if !b.supported {
		s.writeErr("unsupported mechanism")
		return
	}
	var cb []byte
	if plus {
		cb = s.tlsExporter()
		if cb == nil {
			s.writeErr("channel binding unavailable")
			return
		}
	}

	// capture the SCRAM-verified username for completeAuthenticated
	var (
		verified  *protocol.AuthResponse
		completed bool
	)
	onSuccess := func(res *protocol.AuthResponse) error {
		verified = res
		completed = true
		return nil
	}
	var saslSrv sasl.Server
	if plus {
		saslSrv = b.plus(cb, onSuccess)
	} else {
		saslSrv = b.nonPlus(onSuccess)
	}

	// An exchange the client abandons frees the service's half at once, rather
	// than waiting out its deadline there (#1733).
	if relayed, ok := saslSrv.(*authrelay.RelayServer); ok {
		defer relayed.Cancel()
	}
	if err := s.driveSASL(parts, saslSrv); err != nil {
		if errors.Is(err, errSASLAnswered) {
			return
		}
		if d := s.srv.opts.FailureDelay; d > 0 {
			time.Sleep(d)
		}
		s.writeErr("authentication failed")
		return
	}
	if !completed {
		// defensive: driveSASL returned nil without a success callback
		s.writeErr("authentication failed")
		return
	}
	s.completeAuthenticated(verified)
}

// tlsExporter returns the 32-byte RFC 9266 channel-binding material,
// or nil for non-TLS or pre-TLS-1.3 connections.
func (s *session) tlsExporter() []byte {
	netConn := s.conn
	tc, ok := netConn.(*tls.Conn)
	if !ok {
		return nil
	}
	state := tc.ConnectionState()
	if state.Version < tls.VersionTLS13 {
		return nil
	}
	out, err := state.ExportKeyingMaterial("EXPORTER-Channel-Binding", nil, 32)
	if err != nil {
		return nil
	}
	return out
}

// errSASLAnswered is an exchange that ended with the client already told why.
var errSASLAnswered = errors.New("pop3: sasl exchange already answered")

// driveSASL runs the multi-round SASL exchange: writes "+ <base64>"
// continuations, reads client responses, returns nil on success.
func (s *session) driveSASL(parts []string, srv sasl.Server) error {
	// The initial response is optional in POP3 SASL; without it the client
	// sends it after the empty challenge (RFC 5034 §4).
	payload, ok := s.readSASLPayload(parts)
	if !ok {
		return errSASLAnswered
	}
	resp, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return err
	}
	for {
		challenge, done, err := srv.Next(resp)
		if err != nil {
			return err
		}
		if done {
			// POP3 cannot deliver post-success SASL data, so the final
			// v=ServerSignature challenge is dropped. The one +OK is the
			// caller's, once the mailbox is open.
			_ = challenge
			return nil
		}
		fmt.Fprintf(s.conn, "+ %s\r\n",
			base64.StdEncoding.EncodeToString(challenge))
		line, err := lineio.ReadLine(s.br, lineio.MaxClient)
		if err != nil {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "*" {
			return fmt.Errorf("authentication cancelled")
		}
		decoded, err := base64.StdEncoding.DecodeString(line)
		if err != nil {
			return err
		}
		resp = decoded
	}
}

// handleSASLPlain handles AUTH PLAIN: decodes the NUL-separated
// authzid/authid/password tuple and dispatches via finishAuth.
func (s *session) handleSASLPlain(parts []string) {
	if s.srv.opts.DisablePlainAuth && !s.onTLS {
		s.writeErr("plaintext authentication disabled, use STLS first")
		return
	}
	payload, ok := s.readSASLPayload(parts)
	if !ok {
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		s.writeErr("invalid base64")
		return
	}
	fields := strings.SplitN(string(decoded), "\x00", 3)
	if len(fields) != 3 {
		s.writeErr("invalid PLAIN response")
		return
	}
	// fields: authzid, authid, password
	s.finishAuth(fields[0], fields[1], fields[2])
}

// handleSASLOAuthBearer handles AUTH OAUTHBEARER (RFC 7628).
// GS2 parsing and the JSON error blob live in go-sasl.
func (s *session) handleSASLOAuthBearer(parts []string) {
	payload, ok := s.readSASLPayload(parts)
	if !ok {
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		s.writeErr("invalid base64")
		return
	}
	srv := oauth2.NewOAuthBearerSASLServer(func(opts sasl.OAuthBearerOptions) *sasl.OAuthBearerError {
		s.finishAuth("", opts.Username, opts.Token)
		return nil
	})
	if _, _, err := srv.Next(decoded); err != nil {
		// err means malformed input only; backend rejection is already
		// answered on the wire by finishAuth
		if d := s.srv.opts.FailureDelay; d > 0 {
			time.Sleep(d)
		}
		s.writeErr("invalid OAUTHBEARER response")
		return
	}
}

// handleSASLXOAuth2 handles AUTH XOAUTH2
// (user=X\x01auth=Bearer T\x01\x01, no GS2 envelope).
func (s *session) handleSASLXOAuth2(parts []string) {
	payload, ok := s.readSASLPayload(parts)
	if !ok {
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		s.writeErr("invalid base64")
		return
	}
	srv := oauth2.NewXOAuth2SASLServer(func(opts sasl.XOAuth2Options) *sasl.OAuthBearerError {
		s.finishAuth("", opts.Username, opts.Token)
		return nil
	})
	if _, _, err := srv.Next(decoded); err != nil {
		if d := s.srv.opts.FailureDelay; d > 0 {
			time.Sleep(d)
		}
		s.writeErr("invalid XOAUTH2 response")
		return
	}
}

// readSASLPayload returns the base64 SASL initial response, prompting
// with "+ \r\n" when the AUTH line carried none.
func (s *session) readSASLPayload(parts []string) (string, bool) {
	if len(parts) == 2 {
		return parts[1], true
	}
	fmt.Fprintf(s.conn, "+ \r\n")
	line, err := lineio.ReadLine(s.br, lineio.MaxClient)
	if err != nil {
		return "", false
	}
	payload := strings.TrimRight(line, "\r\n")
	if payload == "*" {
		s.writeErr("authentication cancelled")
		return "", false
	}
	return payload, true
}

// finishAuth authenticates and completes session setup.
// authzid carries the master-user impersonation target (RFC 4616);
// USER/PASS passes "".
func (s *session) finishAuth(authzid, username, password string) {
	if s.srv.opts.DisablePlainAuth && !s.onTLS {
		s.writeErr("plaintext authentication disabled, use STLS first")
		return
	}
	res, err := s.authenticate(authzid, username, password)
	if err != nil || res == nil || res.Result != protocol.AuthOK {
		// delay so unknown-user and wrong-password take the same time
		if d := s.srv.opts.FailureDelay; d > 0 {
			time.Sleep(d)
		}
		slog.Info("pop3: auth failed", "sid", s.sid, "user", username, "remoteIP", s.remoteIP, "result", "fail")
		s.writeErr("authentication failed")
		return
	}
	// A master login carries the master's password, which opens no user key;
	// the auth answer says it is one, whether by authzid or by separator.
	if !protocol.Impersonated(res.Fields) && (authzid == "" || authzid == username) {
		s.loginPassword = []byte(password)
	}
	s.completeAuthenticated(res)
}

// completeAuthenticated runs post-verify session setup and writes +OK.
func (s *session) completeAuthenticated(res *protocol.AuthResponse) {
	if !s.setupSession(res) {
		return
	}
	s.state = stateTrans
	s.ok(fmt.Sprintf("logged in, %d messages", len(s.msgs)))
}

// completePreAuth sets up the session for a login-pod pre-authenticated
// connection. Sends no wire response: the login pod already answered
// "+OK Logged in" and discards the backend greeting.
func (s *session) completePreAuth() bool {
	res := &protocol.AuthResponse{
		Result:      protocol.AuthOK,
		Username:    s.preAuthUser,
		Home:        s.preAuthHome,
		MailLoc:     s.preAuthMail,
		Groups:      s.preAuthGroups,
		QuotaRules:  s.preAuthQuotaRules,
		VolatileDir: s.preAuthVolatileDir,
		IndexDir:    s.preAuthIndexDir,
		ControlDir:  s.preAuthControlDir,
		AltDir:      s.preAuthAltDir,
		MailPath:    s.preAuthMailPath,
		InboxPath:   s.preAuthInboxPath,
	}
	ok := s.setupSession(res)
	if ok {
		s.state = stateTrans
	}
	return ok
}

// setupSession resolves UserInfo, acquires limits/locks, opens storage
// handles, and loads the mailbox. On failure writes -ERR and returns false.
func (s *session) setupSession(res *protocol.AuthResponse) bool {
	resolver := s.srv.opts.Resolver
	if resolver == nil {
		resolver = &mailbox.Resolver{}
	}
	userInfo, err := resolver.UserInfo(res.Username, res.Home)
	if err != nil {
		slog.Warn("pop3: login refused", "sid", s.sid, "user", res.Username, "err", err)
		s.writeErr("[AUTH] Authentication failed.")
		return false
	}
	userInfo.Groups = res.Groups
	userInfo.QuotaRules = res.QuotaRules
	if s.sid == "" {
		// No id from the proxy: mint one rather than lock anonymously (#1670).
		s.sid = locks.NewID()
	}
	userInfo.SessionID = s.sid
	locErr, drvErr := mailbox.ApplyUserdb(userInfo, mailbox.UserdbOverrides{
		VolatileDir:  res.VolatileDir,
		IndexDir:     res.IndexDir,
		ControlDir:   res.ControlDir,
		AltDir:       res.AltDir,
		MailPath:     res.MailPath,
		InboxPath:    res.InboxPath,
		MailLocation: res.MailLoc,
		Driver:       res.MailboxFormat,
	})
	if locErr != nil {
		slog.Warn("pop3: mail_location parse failed; using global mailbox backend",
			"user", userInfo.Username, "mail_location", res.MailLoc, "err", locErr)
	}
	if drvErr != nil {
		slog.Warn("pop3: userdb named a storage driver we do not have; using the one from mail_location",
			"user", userInfo.Username, "mail_driver", res.MailboxFormat, "err", drvErr)
	}

	if lim := s.srv.opts.ConnLimit; lim != nil {
		ip := s.remoteIP.String()
		if !lim.Acquire(userInfo.Username, ip) {
			slog.Warn("pop3: connection limit reached", "sid", s.sid, "user", userInfo.Username, "ip", ip, "result", "fail")
			s.writeErr("too many simultaneous connections")
			return false
		}
		s.limitIP = ip
	}

	personalBox := mailbox.SelectPersonalBackend(s.srv.opts.Mailbox, s.srv.opts.MailboxByDriver, userInfo.Driver)
	box := personalBox.OpenUser(userInfo)
	idx := s.srv.opts.Index.OpenUser(userInfo)

	if err := box.Init(); err != nil {
		slog.Error("pop3: mailbox init", "user", userInfo.Username, "err", err)
		s.releaseConnLimit(userInfo.Username)
		s.writeErr("internal error")
		return false
	}

	// dotlock after Init so the home directory exists on disk
	if s.srv.opts.LockSession && !s.acquireDotlock(userInfo.Home) {
		s.releaseConnLimit(userInfo.Username)
		// RFC 2449 response code, advertised in CAPA as RESP-CODES: a client
		// reading it retries instead of asking for the password again.
		s.writeErr("[IN-USE] mailbox already in use, try again later")
		return false
	}

	s.userInfo = userInfo
	s.box = mailboxbase.Open(box, idx)
	s.unlockUserKey()

	if err := s.loadMailbox(); err != nil {
		// The whole login is rolled back, the session lock included: a retry on
		// this connection would otherwise meet a lock its own attempt left.
		s.releaseLock()
		if errors.Is(err, errResumeRefused) {
			slog.Info("pop3: resume refused", "sid", s.sid, "user", userInfo.Username, "err", err)
			s.writeErr("[SYS/TEMP] session cannot be resumed here")
			return false
		}
		s.writeErr("internal error")
		return false
	}
	master, _ := res.Fields.Get("master_user")
	slog.Info("pop3: login",
		"sid", s.sid,
		"user", userInfo.Username,
		"master_user", master,
		"remoteIP", s.remoteIP,
		"messages", len(s.msgs),
		"result", "ok",
	)
	// The quota mirror flushes a user's pending value when their last session
	// closes, and QUIT's deletion is the last thing this one does.
	s.srv.opts.QuotaClone.Acquire(userInfo.Username)
	s.cloneHeld = true
	return true
}

// authenticate runs a password login in the auth service. authzid is the
// impersonation target: empty for an ordinary login, the master's target else.
func (s *session) authenticate(authzid, username, password string) (*protocol.AuthResponse, error) {
	relay := s.srv.opts.AuthRelay
	if relay == nil {
		return nil, errNoAuthService
	}
	res, err := relay.AuthenticateAs(authzid, username, password, "pop3", s.remoteIP.String(), loginproto.LocalIP(s.conn), s.sid)
	if err != nil {
		return &protocol.AuthResponse{Result: protocol.AuthFail}, nil
	}
	return res.Response(), nil
}

func (s *session) loadMailbox() error {
	folder, err := s.box.Folder("INBOX", uint32(time.Now().Unix()))
	if err != nil {
		slog.Error("pop3: open folder", "user", s.userInfo.Username, "err", err)
		return err
	}
	// heal a corrupt-flagged dbox folder at login so a POP3-only mailbox
	// does not stay broken waiting for an IMAP SELECT
	if folder.Fsckd && s.srv.opts.DboxReactiveRebuild {
		{
			// no FTS client here: expunged UIDs leave FTS ghost documents
			// until the next rescan. Heal runs at most once per session
			// (at login), so no retry bound is needed.
			if expunged, herr := s.box.HealCorrupt(folder); herr != nil {
				slog.Warn("pop3: dbox reactive heal failed", "user", s.userInfo.Username, "err", herr)
			} else if len(expunged) > 0 {
				slog.Info("pop3: dbox reactive heal", "user", s.userInfo.Username, "expunged", len(expunged))
				if refreshed, rerr := s.box.Folder("INBOX", 0); rerr == nil {
					folder = refreshed
				}
			}
		}
	}
	// The login snapshot answers this session and nothing else: DELE/QUIT
	// address UIDs taken from it, never positions in a fresh index, so a
	// snapshot one delivery behind narrows the session's view and cannot
	// misdirect a deletion (#1249).
	msgs, err := s.box.Messages(folder.ID, mailbox.SeqSet{})
	if err != nil {
		slog.Error("pop3: get messages", "user", s.userInfo.Username, "err", err)
		return err
	}
	s.box.FillResponseSizes(folder.Name, msgs)
	var savedUIDLs map[uint32]string
	if s.srv.opts.SaveUIDL {
		if saved, err := s.box.POP3UIDLs(folder.ID); err != nil {
			slog.Warn("pop3: load saved uidls", "user", s.userInfo.Username, "err", err)
		} else {
			savedUIDLs = saved
		}
	}
	s.folder = folder
	if s.resumed {
		if err := s.restore(folder, msgs); err != nil {
			return err
		}
	} else {
		s.msgs = msgs
		s.deleted = make([]bool, len(msgs))
		s.seenMsgs = make([]bool, len(msgs))
	}
	s.computeUIDLs(savedUIDLs)
	return nil
}

// computeUIDLs pre-builds the UIDL string for every message, by the rules a
// tool reads them with too (InboxUIDLs).
func (s *session) computeUIDLs(saved map[uint32]string) {
	s.uidls = makeUIDLs(s.srv.opts.uidlSettings(), s.folder.UIDValidity, s.msgs, saved,
		uidlReader{open: s.fetchINBOX, name: s.storedName})
}

// storedName is what the driver calls this message on disk. %f and %m are the
// two variables that read it, and the record no longer carries one (#1700).
func (s *session) storedName(m *mailbox.MessageMeta) string {
	name, err := s.box.MessagePath("INBOX", m)
	if err != nil {
		return ""
	}
	return name
}

// formatUIDL formats a UIDL string from opts.UIDLFormat.
func (s *session) formatUIDL(m *mailbox.MessageMeta) string {
	var v uint32
	if s.folder != nil {
		v = s.folder.UIDValidity
	}
	return formatUIDL(s.srv.opts.UIDLFormat, v, m, s.storedName)
}

func appendFlag(flags []string, flag string) []string {
	for _, f := range flags {
		if strings.EqualFold(f, flag) {
			return flags
		}
	}
	out := make([]string, len(flags)+1)
	copy(out, flags)
	out[len(flags)] = flag
	return out
}

// hasFlagFold matches the way appendFlag and removeFlag compare: a flag name is
// case-insensitive.
func hasFlagFold(flags []string, flag string) bool {
	for _, f := range flags {
		if strings.EqualFold(f, flag) {
			return true
		}
	}
	return false
}

func removeFlag(flags []string, flag string) []string {
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		if !strings.EqualFold(f, flag) {
			out = append(out, f)
		}
	}
	return out
}

func (s *session) cmdSTLS() {
	if s.onTLS {
		s.writeErr("already on TLS")
		return
	}
	if s.srv.opts.TLSConfig == nil {
		s.writeErr("STLS not available")
		return
	}
	s.ok("Begin TLS negotiation")
	tlsConn := tls.Server(s.conn, s.srv.opts.TLSConfig)
	if err := tlsConn.HandshakeContext(context.Background()); err != nil {
		slog.Info("pop3: TLS handshake failed", "err", err)
		s.state = stateDone
		return
	}
	s.conn = tlsConn
	s.br = bufio.NewReader(tlsConn)
	s.onTLS = true
	s.pendingUser = "" // RFC 2595 §4: reset state after TLS upgrade
}

// ---- TRANSACTION state -----------------------------------------------------

func (s *session) handleTrans(cmd, arg string) {
	switch cmd {
	case "CAPA":
		s.sendCapa()
	case "STAT":
		s.cmdStat()
	case "LIST":
		s.cmdList(arg)
	case "RETR":
		s.cmdRetr(arg)
	case "DELE":
		s.cmdDele(arg)
	case "NOOP":
		s.ok("done")
	case "RSET":
		s.cmdRset()
	case "TOP":
		s.cmdTop(arg)
	case "UIDL":
		s.cmdUidl(arg)
	case "LAST":
		s.cmdLast()
	case "QUIT":
		s.cmdQuit()
	default:
		s.badCmd()
	}
}

func (s *session) cmdStat() {
	count, total := s.countActive()
	s.ok(fmt.Sprintf("%d %d", count, total))
}

func (s *session) cmdList(arg string) {
	if arg != "" {
		idx, ok := s.parseMsgNum(arg)
		if !ok {
			return
		}
		s.ok(fmt.Sprintf("%d %d", idx+1, s.msgs[idx].RFC822Size()))
		return
	}
	count, total := s.countActive()
	s.ok(fmt.Sprintf("%d messages (%d octets)", count, total))
	for i, m := range s.msgs {
		if !s.deleted[i] {
			fmt.Fprintf(s.out(), "%d %d\r\n", i+1, m.RFC822Size())
		}
	}
	s.writeDot()
}

// fetchINBOX reads a message body and flags the folder for a reactive heal if
// the read tripped over corrupt sdbox storage (missing/truncated/bad file).
func (s *session) fetchINBOX(m *mailbox.MessageMeta) (io.ReadCloser, error) {
	rc, err := s.box.OpenMessage("INBOX", m)
	// flag once per session: one mark heals every missing record on the
	// next open, so a RETR loop over a corrupt mailbox pays no per-message cost
	if err != nil && !s.markedCorrupt && s.box.MarkCorruptOnFetchErr("INBOX", err) {
		s.markedCorrupt = true
	}
	return rc, err
}

func (s *session) cmdRetr(arg string) {
	idx, ok := s.parseMsgNum(arg)
	if !ok {
		return
	}
	m := s.msgs[idx]
	rc, err := s.fetchINBOX(m)
	if errors.Is(err, mailcrypt.ErrUserKeyLocked) {
		// RFC 3206: a state the user ends by logging in with the password.
		s.writeErr("[SYS/TEMP] message key locked: log in with your password")
		return
	}
	if err != nil {
		slog.Error("pop3: fetch", "user", s.userInfo.Username, "uid", m.UID, "err", err)
		s.writeErr("unable to fetch message")
		return
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		s.writeErr("read error")
		return
	}
	if !s.seenMsgs[idx] {
		s.mark(fmt.Sprintf("seen %d", idx+1))
	}
	s.seenMsgs[idx] = true
	if idx+1 > s.lastMsg {
		s.mark(fmt.Sprintf("last %d", idx+1))
		s.lastMsg = idx + 1
	}
	s.ok(fmt.Sprintf("%d octets", len(data)))
	writeMultiLine(s.out(), data)
}

func (s *session) cmdDele(arg string) {
	idx, ok := s.parseMsgNum(arg)
	if !ok {
		return
	}
	s.mark(fmt.Sprintf("del %d", idx+1))
	s.deleted[idx] = true
	s.ok(fmt.Sprintf("message %d deleted", idx+1))
}

func (s *session) cmdRset() {
	tRset := time.Now()
	s.mark("rset")
	if s.srv.opts.EnableLast {
		s.mark("last 0")
	}
	// The session's own reads are forgotten either way; the mailbox-wide clear
	// belongs to LAST, which has to report zero after a reset.
	for i := range s.seenMsgs {
		s.seenMsgs[i] = false
	}
	if s.srv.opts.EnableLast {
		s.clearSeenForLast()
		s.lastMsg = 0
	}
	for i := range s.deleted {
		s.deleted[i] = false
	}
	count, _ := s.countActive()
	slog.Debug("pop3: rset timing", "total_ms", time.Since(tRset).Milliseconds())
	s.ok(fmt.Sprintf("maildrop has %d messages", count))
}

func (s *session) cmdTop(arg string) {
	parts := strings.Fields(arg)
	if len(parts) != 2 {
		s.writeErr("usage: TOP <msg> <lines>")
		return
	}
	idx, ok := s.parseMsgNum(parts[0])
	if !ok {
		return
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil || n < 0 {
		s.writeErr("invalid line count")
		return
	}
	m := s.msgs[idx]
	rc, err := s.fetchINBOX(m)
	if errors.Is(err, mailcrypt.ErrUserKeyLocked) {
		// RFC 3206: a state the user ends by logging in with the password.
		s.writeErr("[SYS/TEMP] message key locked: log in with your password")
		return
	}
	if err != nil {
		s.writeErr("unable to fetch message")
		return
	}
	defer rc.Close()
	// A body that does not read to its end is not served in part: TOP
	// answers as RETR does.
	data, err := io.ReadAll(rc)
	if err != nil {
		slog.Error("pop3: top read", "user", s.userInfo.Username, "uid", m.UID, "err", err)
		s.writeErr("read error")
		return
	}
	s.ok("")
	writeTopLines(s.out(), data, n)
}

func (s *session) cmdUidl(arg string) {
	if arg != "" {
		idx, ok := s.parseMsgNum(arg)
		if !ok {
			return
		}
		s.ok(fmt.Sprintf("%d %s", idx+1, s.uidls[idx]))
		return
	}
	s.ok("")
	for i := range s.msgs {
		if !s.deleted[i] {
			fmt.Fprintf(s.out(), "%d %s\r\n", i+1, s.uidls[i])
		}
	}
	s.writeDot()
}

func (s *session) cmdLast() {
	if !s.srv.opts.EnableLast {
		s.badCmd()
		return
	}
	s.ok(fmt.Sprintf("%d", s.lastMsg))
}

// cmdQuit applies \Seen flags (unless NoFlagUpdates) and commits deletions.
func (s *session) cmdQuit() {
	tQuit := time.Now()
	var deletedCount int
	// One batch for the session: \Seen for what was read, plus the deleted mark
	// when deletion is a flag. A message being deleted is not marked read.
	adds := make(map[uint32][]string, len(s.msgs))
	if !s.srv.opts.NoFlagUpdates {
		for i, seen := range s.seenMsgs {
			if seen && !s.deleted[i] {
				adds[s.msgs[i].UID] = []string{`\Seen`}
			}
		}
	}

	if s.srv.opts.SaveUIDL {
		uidlMap := make(map[uint32]string, len(s.msgs))
		for i, m := range s.msgs {
			if !s.deleted[i] {
				uidlMap[m.UID] = s.uidls[i]
			}
		}
		if err := s.box.SavePOP3UIDLs(s.folder.ID, uidlMap); err != nil {
			slog.Warn("pop3: save uidls", "user", s.userInfo.Username, "err", err)
		}
	}

	var errCount int
	var flags flagBatchResult
	if s.srv.opts.DeleteType == "flag" {
		deletedFlag := s.srv.opts.DeletedFlag
		if deletedFlag == "" {
			deletedFlag = "$POP3Deleted"
		}
		for i, del := range s.deleted {
			if !del {
				continue
			}
			adds[s.msgs[i].UID] = append(adds[s.msgs[i].UID], deletedFlag)
			deletedCount++
		}
		flags = s.writeFlagBatch(adds)
	} else {
		flags = s.writeFlagBatch(adds)
		for _, del := range s.deleted {
			if del {
				deletedCount++
			}
		}
		errCount = s.expungeDeleted()
	}

	// release locks before sending +OK so the next session can acquire
	// them as soon as it reads our response
	s.releaseLock()

	slog.Debug("pop3: quit timing",
		"user", s.userInfo.Username,
		"seen_updates", flags.applied, "deleted", deletedCount,
		"index_refused", flags.indexRefused, "store_refused", flags.storeRefused,
		"total_ms", time.Since(tQuit).Milliseconds())

	if errCount > 0 {
		s.writeErr(fmt.Sprintf("%d message(s) could not be deleted", errCount))
	} else {
		s.ok("yarilo signing off")
	}
	s.state = stateDone
}

// flagBatchResult is what one settling pass did: what landed, and which half
// refused the rest -- the store's refusal is the case #1780 is about.
type flagBatchResult struct {
	applied      int
	indexRefused int
	storeRefused int
}

// writeFlagBatch settles the session's flag changes: the index takes each, the
// store takes them all at once -- one folder lock, and the name carries it (#1780).
func (s *session) writeFlagBatch(adds map[uint32][]string) flagBatchResult {
	var res flagBatchResult
	if len(adds) == 0 {
		return res
	}
	writes := make([]mailbox.FlagWrite, 0, len(adds))
	failed := make([]uint32, 0)
	for _, m := range s.msgs {
		add, ok := adds[m.UID]
		if !ok {
			continue
		}
		if err := s.box.UpdateFlags(s.folder.ID, m.UID, mailbox.FlagsUpdate{Mode: mailbox.FlagsAdd, Flags: add}); err != nil {
			failed = append(failed, m.UID)
			continue
		}
		for _, f := range add {
			m.Flags = appendFlag(m.Flags, f)
		}
		res.applied++
		name, err := s.box.MessagePath("INBOX", m)
		if err != nil || name == "" {
			continue
		}
		writes = append(writes, mailbox.FlagWrite{
			UID: m.UID, Filename: name, Flags: m.Flags, Keywords: m.Keywords,
		})
	}
	stored := s.box.WriteFlags(s.folder, "INBOX", writes)
	res.indexRefused, res.storeRefused = s.reportFlagFailures("pop3: flags not recorded", failed, stored)
	return res
}

// reportFlagFailures names both halves in one line: what the index refused and
// what the store did not take, the second being the case #1780 is about.
func (s *session) reportFlagFailures(msg string, index []uint32, stored []mailbox.FlagWriteResult) (indexRefused, storeRefused int) {
	notStored := make([]uint32, 0, len(stored))
	for _, res := range stored {
		if res.Err != nil {
			notStored = append(notStored, res.UID)
		}
	}
	if len(index) == 0 && len(notStored) == 0 {
		return 0, 0
	}
	slog.Error(msg, "user", s.userInfo.Username,
		"index_refused", index, "store_refused", notStored,
		"count", len(index)+len(notStored))
	return len(index), len(notStored)
}

// clearSeenForLast drops \Seen from the whole mailbox, which is what LAST after
// RSET has to report zero (RFC 1460). Under pop3_enable_last only.
func (s *session) clearSeenForLast() {
	writes := make([]mailbox.FlagWrite, 0, len(s.msgs))
	failed := make([]uint32, 0)
	for _, m := range s.msgs {
		if !hasFlagFold(m.Flags, `\Seen`) {
			continue
		}
		// Clear the one flag rather than declare the set: the snapshot in hand
		// is a session old, and another writer's changes are not ours to drop (#1250).
		if err := s.box.UpdateFlags(s.folder.ID, m.UID, mailbox.FlagsUpdate{Mode: mailbox.FlagsRemove, Flags: []string{`\Seen`}}); err != nil {
			failed = append(failed, m.UID)
			continue
		}
		m.Flags = removeFlag(m.Flags, `\Seen`)
		name, err := s.box.MessagePath("INBOX", m)
		if err != nil || name == "" {
			continue
		}
		writes = append(writes, mailbox.FlagWrite{
			UID: m.UID, Filename: name, Flags: m.Flags, Keywords: m.Keywords,
		})
	}
	stored := s.box.WriteFlags(s.folder, "INBOX", writes)
	s.reportFlagFailures("pop3: seen not cleared", failed, stored)
}

func (s *session) expungeDeleted() int {
	marked := make([]*mailbox.MessageMeta, 0, len(s.msgs))
	for i, m := range s.msgs {
		if s.deleted[i] {
			marked = append(marked, m)
		}
	}
	ops := mailops.New(s.mailopsConfig(), s.box, s.userInfo)
	_, failed, _ := ops.ExpungeMarked(s.box, s.folder, "INBOX", marked)
	return failed
}

// mailopsConfig is this server's wiring of the mutation layer.
func (s *session) mailopsConfig() mailops.Config {
	o := s.srv.opts
	return mailops.Config{
		Protocol:     "pop3",
		Locker:       o.Locker,
		FTS:          o.FTSClient,
		FTSAutoindex: o.FTSAutoindex,
		FTSMaxRecent: o.FTSMaxRecent,
		Quota: mailops.QuotaConfig{
			Engine: o.QuotaEngine,
			Policy: o.QuotaPolicy,
			Warner: o.QuotaWarner,
			Clone:  o.QuotaClone,
		},
	}
}

// ---- helpers ---------------------------------------------------------------

func (s *session) sendCapa() {
	s.ok("capability list follows")
	fmt.Fprintf(s.out(), "TOP\r\nUIDL\r\nRESP-CODES\r\nPIPELINING\r\nAUTH-RESP-CODE\r\n")
	// USER/PASS is a PLAIN login; auth.mechanisms decides both (#2830).
	if s.offers("PLAIN") {
		fmt.Fprintf(s.out(), "USER\r\nSASL PLAIN\r\n")
	}
	if s.srv.opts.EnableLast {
		fmt.Fprintf(s.out(), "LAST\r\n")
	}
	if s.srv.opts.TLSConfig != nil && !s.onTLS {
		fmt.Fprintf(s.out(), "STLS\r\n")
	}
	s.writeDot()
}

func (s *session) countActive() (count int, total int64) {
	for i, m := range s.msgs {
		if !s.deleted[i] {
			count++
			total += int64(m.RFC822Size())
		}
	}
	return count, total
}

func (s *session) parseMsgNum(arg string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(arg))
	if err != nil || n < 1 || n > len(s.msgs) {
		s.writeErr(fmt.Sprintf("no such message, only %d messages in maildrop", len(s.msgs)))
		return 0, false
	}
	idx := n - 1
	if s.deleted[idx] {
		s.writeErr("message deleted")
		return 0, false
	}
	return idx, true
}

func (s *session) releaseLock() {
	if s.keyRelease != nil {
		s.keyRelease()
		s.keyRelease = nil
	}
	if s.sessionLockFile != "" {
		// A resume on another backend may have taken the lock over (#652 §4.2).
		if s.holdsDotlock(s.sessionLockFile) {
			os.Remove(s.sessionLockFile) //nolint:errcheck
		}
		s.sessionLockFile = ""
	}
	if s.userInfo != nil {
		s.releaseConnLimit(s.userInfo.Username)
		if s.cloneHeld {
			s.srv.opts.QuotaClone.Release(s.userInfo.Username)
			s.cloneHeld = false
		}
	}
	if s.box != nil {
		s.box.Close()
		s.box = nil
	}
}

// releaseConnLimit gives back the per-user@IP slot this session took.
func (s *session) releaseConnLimit(username string) {
	if s.limitIP == "" || s.srv.opts.ConnLimit == nil {
		return
	}
	s.srv.opts.ConnLimit.Release(username, s.limitIP)
	s.limitIP = ""
}

// acquireDotlock creates $HOME/yarilo-pop3-session.lock with the pid and the
// session id. A lock older than idleTimeout is stale and gets stolen; a resume
// takes over the lock its own session left on the last backend (#652 §4.2).
func (s *session) acquireDotlock(home string) bool {
	if err := os.MkdirAll(home, 0o700); err != nil {
		slog.Warn("pop3: dotlock mkdir", "home", home, "err", err)
		return false
	}
	lockPath := filepath.Join(home, "yarilo-pop3-session.lock")
	if s.createDotlock(lockPath) {
		return true
	}
	info, err := os.Stat(lockPath)
	switch {
	case err != nil:
		return false
	case s.resumed && s.dotlockOwner(lockPath):
		slog.Info("pop3: session lock taken over by its resume", "sid", s.sid, "path", lockPath)
	case time.Since(info.ModTime()) < idleTimeout:
		return false
	}
	if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return s.createDotlock(lockPath)
}

func (s *session) createDotlock(lockPath string) bool {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if !errors.Is(err, os.ErrExist) {
			slog.Warn("pop3: dotlock create", "path", lockPath, "err", err)
		}
		return false
	}
	s.lockToken = locks.NewID()
	fmt.Fprintf(f, "%d %s %s\n", os.Getpid(), s.sid, s.lockToken) //nolint:errcheck
	f.Close()
	s.sessionLockFile = lockPath
	return true
}

// dotlockOwner says the lock at lockPath is this session's, from any backend.
func (s *session) dotlockOwner(lockPath string) bool {
	f := dotlockFields(lockPath)
	return s.sid != "" && len(f) >= 2 && f[1] == s.sid
}

// holdsDotlock says the lock at lockPath is this hold's: the session's on
// this backend, not a resume of it elsewhere.
func (s *session) holdsDotlock(lockPath string) bool {
	f := dotlockFields(lockPath)
	return len(f) == 3 && f[2] == s.lockToken
}

func dotlockFields(lockPath string) []string {
	b, err := os.ReadFile(lockPath)
	if err != nil {
		return nil
	}
	return strings.Fields(string(b))
}

func (s *session) setDeadline() {
	s.conn.SetDeadline(time.Now().Add(idleTimeout)) //nolint:errcheck
}

func (s *session) ok(msg string) {
	fmt.Fprintf(s.out(), "+OK %s\r\n", msg)
}

func (s *session) writeErr(msg string) {
	fmt.Fprintf(s.out(), "-ERR %s\r\n", msg)
}

func (s *session) writeDot() {
	s.out().Write([]byte(".\r\n")) //nolint:errcheck
}

func (s *session) badCmd() {
	s.badCmds++
	s.writeErr("unknown command")
}

func (s *session) readLine() (string, error) {
	line, err := lineio.ReadLine(s.br, lineio.MaxClient)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func writeMultiLine(w io.Writer, data []byte) {
	lines := bytes.Split(data, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	for _, line := range lines {
		line = bytes.TrimRight(line, "\r")
		if bytes.HasPrefix(line, []byte(".")) {
			w.Write([]byte(".")) //nolint:errcheck
		}
		w.Write(line)           //nolint:errcheck
		w.Write([]byte("\r\n")) //nolint:errcheck
	}
	w.Write([]byte(".\r\n")) //nolint:errcheck
}

func writeTopLines(w io.Writer, data []byte, n int) {
	var headers, body []byte
	if idx := bytes.Index(data, []byte("\r\n\r\n")); idx >= 0 {
		headers = data[:idx]
		body = data[idx+4:]
	} else if idx := bytes.Index(data, []byte("\n\n")); idx >= 0 {
		headers = data[:idx]
		body = data[idx+2:]
	} else {
		headers = data
	}

	writeDotLines(w, headers)
	w.Write([]byte("\r\n")) //nolint:errcheck

	bodyLines := bytes.Split(body, []byte("\n"))
	if len(bodyLines) > 0 && len(bodyLines[len(bodyLines)-1]) == 0 {
		bodyLines = bodyLines[:len(bodyLines)-1]
	}
	for i, line := range bodyLines {
		if i >= n {
			break
		}
		line = bytes.TrimRight(line, "\r")
		if bytes.HasPrefix(line, []byte(".")) {
			w.Write([]byte(".")) //nolint:errcheck
		}
		w.Write(line)           //nolint:errcheck
		w.Write([]byte("\r\n")) //nolint:errcheck
	}
	w.Write([]byte(".\r\n")) //nolint:errcheck
}

func writeDotLines(w io.Writer, data []byte) {
	lines := bytes.Split(data, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	for _, line := range lines {
		line = bytes.TrimRight(line, "\r")
		if bytes.HasPrefix(line, []byte(".")) {
			w.Write([]byte(".")) //nolint:errcheck
		}
		w.Write(line)           //nolint:errcheck
		w.Write([]byte("\r\n")) //nolint:errcheck
	}
}

// unlockUserKey opens the user's key with the login password under
// user_key: password, held until the session ends, and drops the password
// (MAILCRYPT §14.4). A password that does not open the key leaves the session
// open: RETR of an encrypted message answers -ERR [SYS/TEMP] message key
// locked.
func (s *session) unlockUserKey() {
	pw := s.loginPassword
	s.loginPassword = nil
	if len(pw) == 0 {
		return
	}
	release, err := mailops.New(s.mailopsConfig(), s.box, s.userInfo).UnlockUserKey(s.box, pw)
	clear(pw)
	s.keyRelease = release
	switch {
	case errors.Is(err, keyfile.ErrWrongPassword):
		slog.Info("pop3: the login password does not open the user's mail key; reading stays locked",
			"sid", s.sid, "user", s.userInfo.Username)
	case err != nil:
		slog.Warn("pop3: the user's mail key was not opened", "sid", s.sid, "user", s.userInfo.Username, "err", err)
	}
}

// offers reports whether mech may be offered and run here: auth.mechanisms
// decides, as it does in the auth service and the login proxies (#2830).
func (s *session) offers(mech string) bool { return protocol.Allowed(s.srv.opts.Mechanisms, mech) }
