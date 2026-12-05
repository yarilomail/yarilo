package jmaplogin

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// countingAuth is fakeAuth that counts the logins it is asked for.
type countingAuth struct {
	fakeAuth
	n *atomic.Int32
}

func (c countingAuth) Authenticate(username, password, s, ip, lip, sid string) (Login, error) {
	c.n.Add(1)
	return c.fakeAuth.Authenticate(username, password, s, ip, lip, sid)
}

// Basic is a PLAIN login: with PLAIN outside auth.mechanisms the challenge
// names no Basic and a Basic request is refused 401 before the auth service;
// with PLAIN listed, as before (#2830).
func TestJMAPBasicFollowsAuthMechanisms(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mechs []string
		want  int
		basic bool // Basic in the challenge
	}{
		{"PLAIN not listed", []string{"SCRAM-SHA-256"}, http.StatusUnauthorized, false},
		{"PLAIN listed", []string{"PLAIN"}, http.StatusOK, true},
		{"unset", nil, http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var n atomic.Int32
			base := startProxy(t, Options{Mechanisms: tc.mechs,
				Auth: countingAuth{fakeAuth{users: map[string]string{"u1": "pw"}}, &n}})
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/.well-known/jmap", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", basic("u1", "pw"))
			resp, err := keepAliveClient().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close() //nolint:errcheck
			if resp.StatusCode != tc.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.want)
			}
			if !tc.basic && n.Load() != 0 {
				t.Fatalf("the auth service was asked %d times for a Basic login outside the list", n.Load())
			}
			req2, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/.well-known/jmap", nil)
			resp2, err := keepAliveClient().Do(req2)
			if err != nil {
				t.Fatal(err)
			}
			resp2.Body.Close() //nolint:errcheck
			challenge := strings.Join(resp2.Header.Values("WWW-Authenticate"), ", ")
			if strings.Contains(challenge, "Basic") != tc.basic {
				t.Fatalf("challenge %q, Basic wanted %v", challenge, tc.basic)
			}
		})
	}
}

// Bearer is OAUTHBEARER: outside auth.mechanisms the challenge names no
// Bearer, and a Bearer request is refused before the token is checked (#2830).
func TestJMAPBearerFollowsAuthMechanisms(t *testing.T) {
	base := startProxy(t, Options{Mechanisms: []string{"PLAIN"}, Tokens: outage{}})
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/.well-known/jmap", nil)
	req.Header.Set("Authorization", "Bearer some-token")
	resp, err := keepAliveClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close() //nolint:errcheck
	// outage answers every token with a temporary failure: 401, not 503,
	// says the token was never sent to it.
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a Bearer outside the list: %d", resp.StatusCode)
	}
	if c := strings.Join(resp.Header.Values("WWW-Authenticate"), ", "); strings.Contains(c, "Bearer") {
		t.Fatalf("challenge %q offers Bearer outside the list", c)
	}
}
