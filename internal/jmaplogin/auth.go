package jmaplogin

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/login"
)

// errUnauthorized is returned for every rejected credential. The cause is
// logged, never sent.
var errUnauthorized = errors.New("jmap-login: unauthorized")

// errTemporary is the auth service failing, not the credential.
var errTemporary = errors.New("jmap-login: authentication temporarily unavailable")

// errBadToken is a refused Bearer, answered with RFC 6750's invalid_token
// whatever refused it: telling a valid token apart would be an oracle.
var errBadToken = fmt.Errorf("%w: bearer token refused", errUnauthorized)

// authenticate resolves the request's credentials to a username. Bearer is
// tried first and a rejected token is never retried as Basic, which would
// report a token failure as a password one. No penalty accounting here:
// yarilo-auth applies it for every caller, and a second one double-counts.
func (s *Server) authenticate(r *http.Request, clientIP, peer, sessionID string) (Login, error) {
	scheme, cred, ok := parseAuthorization(r.Header.Get("Authorization"))
	if !ok {
		return Login{}, errUnauthorized
	}
	switch strings.ToLower(scheme) {
	case "bearer":
		// A token is a password to whoever reads it: the cleartext rule is Basic's.
		if s.opts.Tokens == nil || s.cleartextRefused(r) || !protocol.Allowed(s.opts.Mechanisms, protocol.MechOAuthBearer) {
			return Login{}, errBadToken
		}
		login, err := s.opts.Tokens.AuthenticateToken(cred, service, clientIP, localIPOf(r), sessionID)
		if err != nil {
			slog.Info("jmap-login: bearer rejected", "ip", clientIP, "peer", peer, "err", err)
			if errors.Is(err, errTemporary) {
				return Login{}, err
			}
			return Login{}, errBadToken
		}
		return login, nil
	case "basic":
		return s.authenticateBasic(r, cred, clientIP, peer, sessionID)
	}
	return Login{}, errUnauthorized
}

func (s *Server) authenticateBasic(r *http.Request, cred, clientIP, peer, sessionID string) (Login, error) {
	// Basic is a PLAIN login: refused here, before the auth service, when
	// auth.mechanisms does not list PLAIN (#2830).
	if s.opts.Auth == nil || !protocol.Allowed(s.opts.Mechanisms, protocol.MechPlain) {
		return Login{}, errUnauthorized
	}
	if s.cleartextRefused(r) {
		return Login{}, errUnauthorized
	}
	raw, err := base64.StdEncoding.DecodeString(cred)
	if err != nil {
		return Login{}, errUnauthorized
	}
	username, password, found := strings.Cut(string(raw), ":")
	if !found || username == "" {
		return Login{}, errUnauthorized
	}
	login, err := s.opts.Auth.Authenticate(username, password, service, clientIP, localIPOf(r), sessionID)
	if err != nil {
		slog.Info("jmap-login: basic rejected", "user", username, "ip", clientIP, "peer", peer, "err", err)
		if errors.Is(err, errTemporary) {
			return Login{}, err
		}
		return Login{}, errUnauthorized
	}
	if login.User == "" {
		login.User = username
	}
	// Only the user's own password opens the user's key: a master login
	// resolves to another user and carries the master's.
	if s.opts.PasswordToBackend && login.User == username {
		login.Password = []byte(password)
	}
	return login, nil
}

// parseAuthorization splits an Authorization header into scheme and credential.
func parseAuthorization(h string) (scheme, cred string, ok bool) {
	scheme, cred, ok = strings.Cut(strings.TrimSpace(h), " ")
	if !ok {
		return "", "", false
	}
	cred = strings.TrimSpace(cred)
	return scheme, cred, cred != ""
}

// localIPOf is the address the request arrived at, for a query's %l (#2227).
// cleartextRefused applies the login proxies' cleartext rule to a request.
func (s *Server) cleartextRefused(r *http.Request) bool {
	if r.TLS != nil {
		return false
	}
	var c net.Conn
	if st, ok := r.Context().Value(ctxKey{}).(*connState); ok {
		c = st.conn
	}
	if !login.CleartextRefused(c, !s.opts.DisablePlainAuth, s.opts.TrustedNets) {
		return false
	}
	slog.Info("jmap-login: Login failed: Cleartext authentication disabled", "ip", hostOnly(r.RemoteAddr))
	return true
}

func localIPOf(r *http.Request) string {
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok {
		return a.IP.String()
	}
	return ""
}
