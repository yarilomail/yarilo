package protocol

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"

	"github.com/emersion/go-sasl"
)

// SASL mechanisms this service runs itself. A session relays the bytes; it
// does not read a verifier, which is what keeps the passdb out of it (#1733).
const (
	MechPlain           = "PLAIN"
	MechLogin           = "LOGIN"
	MechScramSha1       = "SCRAM-SHA-1"
	MechScramSha1Plus   = "SCRAM-SHA-1-PLUS"
	MechScramSha256     = "SCRAM-SHA-256"
	MechScramSha256Plus = "SCRAM-SHA-256-PLUS"
)

// saslExchange is one multi-step SASL conversation, held per connection and
// keyed by the request id the session chose.
type saslExchange struct {
	mech string
	// deadline is when this conversation is dropped unfinished.
	deadline time.Time
	// server runs the mechanism; username is filled by the lookup closure, the
	// only place the name appears before the exchange finishes.
	server   sasl.Server
	username string
	// given is the name as the client sent it; username is canonical.
	given   string
	service string
	rip     string
	lip     string
	session string
	client  clientConn
	// unknown is a lookup no passdb answered; refused, a policy refusal and
	// its message. policy is what the policy did, for the log.
	unknown bool
	refused bool
	refusal string
	policy  policyOutcome
	// oauthDB is set on an OAuth login; oauthRefused once its refusal was
	// sent and only the client's acknowledgement is awaited.
	oauthDB      OAuth2Passdb
	oauthRefused bool
	// password is a PLAIN or LOGIN login whose credentials follow the AUTH
	// line; loginUser is the name a LOGIN client sent first.
	password  bool
	loginUser *string
}

// exchanges holds the in-flight conversations of one connection. A conversation
// spans several commands, so it cannot live in a handler's stack.
type exchanges struct {
	mu  sync.Mutex
	m   map[string]*saslExchange
	ttl time.Duration
	now func() time.Time
}

// newExchanges keeps an unfinished conversation for ttl
// (auth_service.sasl_exchange_ttl); 0 keeps it until it ends. The relay's
// connection is one per mail process, so what is held on it is held that long
// (#1733).
func newExchanges(ttl time.Duration) *exchanges {
	return &exchanges{m: map[string]*saslExchange{}, ttl: ttl, now: time.Now}
}

func (e *exchanges) put(id string, x *saslExchange) {
	e.mu.Lock()
	defer e.mu.Unlock()
	x.deadline = e.now().Add(e.ttl)
	e.expireLocked()
	e.m[id] = x
}

// expireLocked drops conversations past their deadline. Done on every touch
// rather than by a sweeper: the map is small and the cost is bounded by it.
func (e *exchanges) expireLocked() {
	if e.ttl <= 0 {
		return
	}
	now := e.now()
	for id, x := range e.m {
		if now.After(x.deadline) {
			delete(e.m, id)
		}
	}
}

// take returns a live conversation and extends it: a client still stepping
// through one is not the client this deadline is aimed at.
func (e *exchanges) take(id string) (*saslExchange, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.expireLocked()
	x, ok := e.m[id]
	if ok {
		x.deadline = e.now().Add(e.ttl)
	}
	return x, ok
}

func (e *exchanges) drop(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.m, id)
}

// scramMechanisms names what the chain's drivers can serve at all: whether a
// user has a verifier is read during the exchange, not at the handshake.
func (s *Server) scramMechanisms() []string {
	if s.noSCRAM {
		return nil
	}
	var out []string
	if s.chainHasSCRAM(false) {
		out = append(out, MechScramSha1, MechScramSha1Plus)
	}
	if s.chainHasSCRAM(true) {
		out = append(out, MechScramSha256, MechScramSha256Plus)
	}
	return out
}

func (s *Server) chainHasSCRAM(sha256 bool) bool {
	for _, db := range s.passdbs {
		if sha256 {
			if _, ok := db.(SCRAMSha256Lookup); ok {
				return true
			}
			continue
		}
		if _, ok := db.(SCRAMSha1Lookup); ok {
			return true
		}
	}
	return false
}

// startSCRAM begins a SCRAM conversation. cbData is the channel binding the
// session holds: it terminates TLS, so the bytes can only come from there.
func (s *Server) startSCRAM(mech string, cbData []byte, v sqlvars.Vars) (*saslExchange, error) {
	// A mechanism not offered is not served, whatever the client chose.
	if !slices.Contains(s.scramMechanisms(), mech) {
		return nil, fmt.Errorf("mechanism %q is not offered", mech)
	}
	chain := &chainAuthenticator{chain: s.passdbs}
	x := &saslExchange{mech: mech}
	// The verifier is looked up with the request's values: a protocol rule in
	// the password query holds for SCRAM as it does for a password (#2227).
	lookup := func(user string, sha256 bool) (*sasl.ScramCredentials, error) {
		x.given, x.username = user, canonicalUser(s.usernameFormat, user)
		user = x.username
		// The check runs where the credentials are looked up, as for a
		// password: a SCRAM login is judged like any other.
		if s.policy != nil && s.policyMode.CheckBefore {
			if d := s.policyCheck("before", x.policyRequest(), x.client.noPenalty, &x.policy); d.Reject {
				x.refused, x.refusal = true, d.Message
				return nil, errPolicyRefused
			}
		}
		creds, err := chain.lookupSCRAMFor(user, v, sha256)
		x.unknown = err == nil && creds == nil
		return creds, err
	}
	sha256Lookup := func(user string) (*sasl.ScramCredentials, error) { return lookup(user, true) }
	sha1Lookup := func(user string) (*sasl.ScramCredentials, error) { return lookup(user, false) }
	switch mech {
	case MechScramSha256:
		x.server = sasl.NewScramSha256Server(sha256Lookup)
	case MechScramSha256Plus:
		if len(cbData) == 0 {
			return nil, fmt.Errorf("%s needs channel binding data", mech)
		}
		x.server = sasl.NewScramSha256PlusServer(sha256Lookup, sasl.ScramServerOptions{ChannelBindingData: cbData})
	case MechScramSha1:
		x.server = sasl.NewScramSha1Server(sha1Lookup)
	case MechScramSha1Plus:
		if len(cbData) == 0 {
			return nil, fmt.Errorf("%s needs channel binding data", mech)
		}
		x.server = sasl.NewScramSha1PlusServer(sha1Lookup, sasl.ScramServerOptions{ChannelBindingData: cbData})
	default:
		return nil, fmt.Errorf("mechanism %q is not a SCRAM one", mech)
	}
	return x, nil
}

var errPolicyRefused = errors.New("auth: refused by the policy server")

// policyRequest is the exchange as the policy server sees it; SCRAM carries no
// password, so pwhash is over the user alone.
func (x *saslExchange) policyRequest() PolicyRequest {
	vars := policyVars{user: x.username, original: x.given, service: x.service, rip: x.rip,
		lip: x.lip, session: x.session, mechanism: x.mech, cpid: x.client.cpid, cc: x.client}
	return PolicyRequest{
		Username: x.username, RemoteIP: x.rip, LocalIP: x.lip, Service: x.service,
		SessionID: x.session, TLS: x.client.secured == "tls", DeviceID: x.client.clientID,
		Vars: vars.table(),
	}
}

// step runs one round of the conversation and says what the wire should carry.
func (x *saslExchange) step(response []byte) (challenge []byte, done bool, err error) {
	return x.server.Next(response)
}

// user is the name the exchange authenticated, known only once the client's
// first message has been read.
func (x *saslExchange) user() string { return x.username }

func decodeResp(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(s)
}

func encodeChallenge(b []byte) string {
	return base64.StdEncoding.EncodeToString(b)
}

// writeContinue sends the server's challenge for a conversation still running.
func writeContinue(conn net.Conn, id string, challenge []byte) {
	fmt.Fprintf(conn, "CONT\t%s\t%s\n", id, encodeChallenge(challenge))
}

func isSCRAM(mech string) bool { return strings.HasPrefix(mech, "SCRAM-") }

// beginSCRAM starts a conversation the session relays. The reply is a CONT
// challenge, or the same OK/FAIL a PLAIN login ends with.
func (s *Server) beginSCRAM(conn net.Conn, live *exchanges, id, mech, service, resp, cbind, rip, lip, sessionID string, cc clientConn) string {
	cbData, err := decodeResp(cbind)
	if err != nil {
		fmt.Fprintf(conn, "FAIL\t%s\treason=bad-credentials\n", id)
		return "bad_request"
	}
	x, err := s.startSCRAM(mech, cbData, sqlvars.Vars{Service: service, RemoteIP: rip, LocalIP: lip})
	if err != nil {
		fmt.Fprintf(conn, "FAIL\t%s\treason=%s\n", id, err)
		return "bad_request"
	}
	x.service, x.rip, x.lip, x.session, x.client = service, rip, lip, sessionID, cc
	first, err := decodeResp(resp)
	if err != nil {
		fmt.Fprintf(conn, "FAIL\t%s\treason=bad-credentials\n", id)
		return "bad_request"
	}
	live.put(id, x)
	return s.advanceSCRAM(conn, live, id, x, first)
}

// handleContinue carries one client response into a conversation already open.
func (s *Server) handleContinue(conn net.Conn, live *exchanges, fields []string) string {
	if len(fields) < 2 {
		return "bad_request"
	}
	id := fields[1]
	x, ok := live.take(id)
	if !ok {
		fmt.Fprintf(conn, "FAIL\t%s\treason=no-such-exchange\n", id)
		return "bad_request"
	}
	var raw string
	if len(fields) > 2 {
		raw = fields[2]
	}
	response, err := decodeResp(raw)
	if err != nil {
		live.drop(id)
		fmt.Fprintf(conn, "FAIL\t%s\treason=bad-credentials\n", id)
		return "bad_request"
	}
	if x.password {
		return s.continuePassword(conn, live, id, x, response)
	}
	if x.oauthDB != nil {
		return s.continueOAuth(conn, live, id, x, response)
	}
	return s.advanceSCRAM(conn, live, id, x, response)
}

// advanceSCRAM runs one round and answers the wire. A finished exchange leaves
// nothing behind: the id is free again, and a late CONT finds no conversation.
func (s *Server) advanceSCRAM(conn net.Conn, live *exchanges, id string, x *saslExchange, response []byte) string {
	challenge, done, err := x.step(response)
	if err != nil {
		live.drop(id)
		if s.failureDelay > 0 {
			time.Sleep(s.failureDelay)
		}
		slog.Info("auth: sasl exchange failed", append([]any{
			"sid", x.session, "proto", x.service, "mech", x.mech, "user", x.user(), "result", "fail"},
			x.policy.logAttrs()...)...)
		refuseWith(x.refusal, plainReject)(conn, id)
		if x.username != "" {
			req := x.policyRequest()
			switch {
			case x.refused:
				req.FailType = "policy"
			case x.unknown:
				req.FailType = "account"
			default:
				req.FailType = "credentials"
			}
			s.policyReport(req, false, x.refused)
		}
		return "fail"
	}
	if !done {
		writeContinue(conn, id, challenge)
		return "cont"
	}
	live.drop(id)
	user := x.user()
	vars := sqlvars.Vars{Service: x.service, RemoteIP: x.rip, LocalIP: x.lip}
	if out := s.refuseByUserdb(conn, id, x.session, user, vars, plainReject); out != "" {
		return out
	}
	if s.policy != nil && s.policyMode.CheckAfter {
		if d := s.policyCheck("after", x.policyRequest(), x.client.noPenalty, &x.policy); d.Reject {
			if s.failureDelay > 0 {
				time.Sleep(s.failureDelay)
			}
			refuseWith(d.Message, plainReject)(conn, id)
			req := x.policyRequest()
			req.FailType = "policy"
			s.policyReport(req, false, true)
			return "fail"
		}
	}
	// The same reply the password path sends, token included: a session
	// without one cannot open a backend, whatever proved the identity.
	reply := withOriginalUser(buildAuthOK(id, &AuthResponse{Result: AuthOK, Username: user}), &AuthResponse{Username: user}, x.given, "")
	reply += "\tsession=" + x.session + "\tservice=" + x.service
	if s.tokenStore != nil && x.session != "" {
		if tok, terr := s.tokenStore.Issue(user, x.session, x.service); terr == nil {
			reply += "\ttoken=" + tok + s.resumeField(conn, user, x.session, x.service)
		} else {
			slog.Warn("auth: token issue failed", "err", terr, "mech", x.mech)
		}
	}
	if len(challenge) > 0 {
		// The server-final travels with the verdict: a client verifying the
		// signature needs both, and a second round trip buys nothing.
		reply += "\tresp=" + encodeChallenge(challenge)
	}
	fmt.Fprintln(conn, reply)
	slog.Info("auth: sasl exchange succeeded", append([]any{
		"sid", x.session, "proto", x.service, "mech", x.mech, "user", user, "result", "ok"},
		x.policy.logAttrs()...)...)
	s.policyReport(x.policyRequest(), true, false)
	return "ok"
}

// beginPassword opens a PLAIN or LOGIN login sent without an initial
// response: PLAIN gets an empty challenge, LOGIN is asked for the name.
func (s *Server) beginPassword(conn net.Conn, live *exchanges, id, mech, service, rip, lip, session string, cc clientConn) string {
	live.put(id, &saslExchange{mech: mech, service: service, rip: rip, lip: lip, session: session, client: cc, password: true})
	var challenge []byte
	if mech == MechLogin {
		challenge = []byte("Username:")
	}
	writeContinue(conn, id, challenge)
	return "cont"
}

// continuePassword takes the credentials of a login beginPassword opened and
// judges them as a login that brought them on the AUTH line.
func (s *Server) continuePassword(conn net.Conn, live *exchanges, id string, x *saslExchange, response []byte) string {
	if x.mech == MechLogin && x.loginUser == nil {
		name := string(response)
		x.loginUser = &name
		writeContinue(conn, id, []byte("Password:"))
		return "cont"
	}
	live.drop(id)
	var authzid, authid, password string
	if x.mech == MechLogin {
		authid, password = *x.loginUser, string(response)
	} else {
		var ok bool
		if authzid, authid, password, ok = parsePlain(MechPlain, string(response)); !ok {
			slog.Debug("auth: bad SASL response format", "id", id, "mech", x.mech)
			fmt.Fprintf(conn, "FAIL\t%s\treason=bad-credentials\n", id)
			return "bad_request"
		}
	}
	if strings.ContainsRune(authid+password, 0) {
		fmt.Fprintf(conn, "FAIL\t%s\treason=bad-credentials\n", id)
		return "bad_request"
	}
	remoteIP := x.rip
	if remoteIP == "" {
		remoteIP = connRemoteIP(conn)
	}
	return s.authenticatePassword(conn, id, x.service, remoteIP, x.lip, x.session, x.client, authzid, authid, password, false, plainReject)
}
