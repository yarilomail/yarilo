package jmaplogin

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/warden"
)

// AuthService is the auth service seen by this proxy: Basic as a password
// login, Bearer as OAUTHBEARER, both with this proxy's service name (#2228).
type AuthService struct{ cl *authclient.Client }

// NewAuthService wraps the auth client the binary dialled.
func NewAuthService(cl *authclient.Client) AuthService { return AuthService{cl: cl} }

// Authenticate satisfies PasswordAuthenticator.
func (a AuthService) Authenticate(username, password, svc, remoteIP, localIP, sessionID string) (Login, error) {
	// JMAP is served over HTTPS only.
	res, err := a.cl.AuthenticateAs("", username, password, svc, remoteIP, localIP, sessionID, authclient.TLS())
	if err != nil {
		return Login{}, classify(err)
	}
	return accepted(res)
}

// AuthenticateToken satisfies TokenAuthenticator. The token names the user, so
// the exchange carries no authzid and the service answers with the name.
func (a AuthService) AuthenticateToken(token, svc, remoteIP, localIP, sessionID string) (Login, error) {
	if strings.ContainsAny(token, "\x01\r\n") {
		return Login{}, errUnauthorized
	}
	initial := []byte("n,,\x01auth=Bearer " + token + "\x01\x01")
	x, step, err := a.cl.BeginSASL(protocol.MechOAuthBearer, svc, remoteIP, localIP, sessionID, nil, initial, authclient.TLS())
	if err != nil {
		return Login{}, classify(err)
	}
	if !step.Done {
		// A refused token is answered with an error document first; the
		// acknowledgement ends the exchange (RFC 7628 §3.2.2).
		if step, err = x.Next([]byte{1}); err != nil {
			return Login{}, classify(err)
		}
		if !step.Done {
			x.Cancel()
			return Login{}, errUnauthorized
		}
	}
	return accepted(step.Result)
}

// OffersTokens reports whether the service runs OAUTHBEARER now; the client
// refreshes its mechanisms on every handshake, a reconnect included.
func (a AuthService) OffersTokens() bool {
	return slices.Contains(a.cl.Mechanisms(), protocol.MechOAuthBearer)
}

// OffersPasswords reports whether the service runs PLAIN now: Basic is a
// password login (auth.mechanisms, #2830).
func (a AuthService) OffersPasswords() bool {
	return slices.Contains(a.cl.Mechanisms(), protocol.MechPlain)
}

// Answered reports whether the service has announced its mechanisms: until
// it has, no challenge is composed (#2830).
func (a AuthService) Answered() bool { return len(a.cl.Mechanisms()) > 0 }

func accepted(res *authclient.AuthResult) (Login, error) {
	if res == nil || res.Username == "" {
		return Login{}, errUnauthorized
	}
	if res.Nologin {
		return Login{}, fmt.Errorf("%w: login disabled for %s", errUnauthorized, res.Username)
	}
	return Login{User: res.Username, Limits: warden.UserLimits{UserIP: res.MaxUserIPConnections, User: res.MaxUserConnections}}, nil
}

// classify keeps a passdb outage apart from a refusal: the client should retry
// the same credential, not be asked for another.
func classify(err error) error {
	if errors.Is(err, authclient.ErrTempFail) {
		return fmt.Errorf("%w: %w", errTemporary, err)
	}
	return fmt.Errorf("%w: %w", errUnauthorized, err)
}
