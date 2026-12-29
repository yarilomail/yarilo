package protocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"

	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// LiveSessions says whether a session is still one of a user's live
// sessions: warden's list, which a kick, a logout and a session gone silent
// all leave.
type LiveSessions interface {
	Live(user, sessionID string) (bool, error)
}

// resumeConf is what RESUME needs; nil when the service issues no tickets.
type resumeConf struct {
	key      []byte
	sessions LiveSessions
	// services are the login services whose session survival is on: only
	// their sessions get a ticket and are resumed.
	services map[string]bool
}

// WithResume makes the service issue a resume ticket with each session token
// of the named services and answer RESUME for them (docs-internal#635 §4.4):
// a login pod whose backend went away opens the session again without the
// client's password.
func WithResume(key []byte, sessions LiveSessions, services ...string) ServerOption {
	return func(s *Server) {
		if len(key) == 0 || sessions == nil || len(services) == 0 {
			return
		}
		on := make(map[string]bool, len(services))
		for _, svc := range services {
			on[svc] = true
		}
		s.resume = &resumeConf{key: key, sessions: sessions, services: on}
	}
}

// resumeTicket binds a session to its user and to the peer identity it was
// issued to; the identity is the role's certificate, so any login pod of the
// role can present it and no other role.
func (r *resumeConf) ticket(user, sessionID, peer string) string {
	m := hmac.New(sha256.New, r.key)
	for _, f := range []string{user, sessionID, peer} {
		var n [binary.MaxVarintLen64]byte
		m.Write(n[:binary.PutUvarint(n[:], uint64(len(f)))])
		m.Write([]byte(f))
	}
	return hex.EncodeToString(m.Sum(nil))
}

// resumeField is the ticket field of an AUTH OK line; empty when the service
// issues none, or none for this login service.
func (s *Server) resumeField(conn net.Conn, user, sessionID, service string) string {
	if s.resume == nil || sessionID == "" || !s.resume.services[service] {
		return ""
	}
	return "\tresume=" + s.resume.ticket(user, sessionID, peerIdentity(conn))
}

// peerIdentity names the client certificate of an mTLS connection: its
// common name, else its DNS names. A chart-made certificate's common name is
// its role; one from cert-manager carries the role's names. Empty without a
// certificate.
func peerIdentity(conn net.Conn) string {
	type unwrapper interface{ NetConn() net.Conn }
	for conn != nil {
		if sc, ok := conn.(*syncConn); ok {
			conn = sc.Conn
			continue
		}
		tc, ok := conn.(*tls.Conn)
		if !ok {
			if u, ok := conn.(unwrapper); ok {
				conn = u.NetConn()
				continue
			}
			return ""
		}
		certs := tc.ConnectionState().PeerCertificates
		if len(certs) == 0 {
			return ""
		}
		if cn := certs[0].Subject.CommonName; cn != "" {
			return "cn:" + cn
		}
		names := slices.Clone(certs[0].DNSNames)
		slices.Sort(names)
		return "dns:" + strings.Join(names, ",")
	}
	return ""
}

// handleResume answers RESUME with a new one-time session token for a session
// whose backend went away:
//
//	RESUME <id> user=<u> session=<sid> ticket=<t> service=<s> [rip=<ip>] [lip=<ip>]
//	→ OK <id> token=<tok>  |  FAIL <id> reason=<why>
//
// The ticket must be the one issued to this peer's role for this user and
// session, the session must still be live in warden, and the user must still
// pass the passdb as a login would, looked up without a password.
func (s *Server) handleResume(conn net.Conn, fields []string) string {
	id := parseID(fields)
	fail := func(result, reason string) string {
		fmt.Fprintf(conn, "FAIL\t%s\treason=%s\n", id, escapeReason(reason))
		return result
	}
	if s.resume == nil || s.tokenStore == nil {
		return fail("unsupported", "resume not configured")
	}
	var user, sid, ticket string
	var v sqlvars.Vars
	for _, f := range fields[min(len(fields), 2):] {
		k, val, _ := strings.Cut(f, "=")
		switch k {
		case "user":
			user = canonicalUser(s.usernameFormat, val)
		case "session":
			sid = val
		case "ticket":
			ticket = val
		case "service":
			v.Service = val
		case "rip":
			v.RemoteIP = val
		case "lip":
			v.LocalIP = val
		}
	}
	if user == "" || sid == "" || ticket == "" || v.Service == "" {
		return fail("bad_request", "RESUME requires user, session, ticket and service")
	}
	if !s.resume.services[v.Service] {
		slog.Info("auth: resume refused, the service resumes no sessions", "user", user, "sid", sid, "service", v.Service)
		return fail("service", "service")
	}
	want := s.resume.ticket(user, sid, peerIdentity(conn))
	if !hmac.Equal([]byte(ticket), []byte(want)) {
		slog.Warn("auth: resume refused, the ticket does not hold for this peer", "user", user, "sid", sid)
		return fail("ticket", "ticket")
	}
	live, err := s.resume.sessions.Live(user, sid)
	if err != nil {
		return fail("tempfail", "session list: "+err.Error())
	}
	if !live {
		slog.Info("auth: resume refused, the session is gone", "user", user, "sid", sid)
		return fail("gone", "session gone")
	}
	a, err := LookupPassdbChain(s.passdbs, user, v)
	if err != nil {
		return fail("tempfail", "passdb: "+err.Error())
	}
	if a == nil {
		slog.Info("auth: resume refused, the passdb does not admit the user", "user", user, "sid", sid, "service", v.Service)
		return fail("refused", "user not admitted")
	}
	if IsTruthy(a.Fields["nologin"]) {
		slog.Info("auth: resume refused, nologin", "user", user, "sid", sid)
		return fail("refused", "nologin")
	}
	if nets := a.Fields["allow_nets"]; nets != "" && !allowNetsContain(nets, v.RemoteIP) {
		slog.Info("auth: resume refused, the client is outside allow_nets", "user", user, "sid", sid)
		return fail("refused", "allow_nets")
	}
	tok, err := s.tokenStore.Issue(user, sid, v.Service)
	if err != nil {
		return fail("tempfail", "token: "+err.Error())
	}
	slog.Info("auth: resume ok", "user", user, "sid", sid, "proto", v.Service)
	fmt.Fprintf(conn, "OK\t%s\ttoken=%s\n", id, tok)
	return "ok"
}

// allowNetsContain is the login pod's allow_nets rule: comma-separated
// CIDRs, an entry that does not parse matching nothing.
func allowNetsContain(nets, ip string) bool {
	addr := net.ParseIP(ip)
	if addr == nil {
		return false
	}
	for _, n := range strings.Split(nets, ",") {
		if _, cidr, err := net.ParseCIDR(strings.TrimSpace(n)); err == nil && cidr.Contains(addr) {
			return true
		}
	}
	return false
}
