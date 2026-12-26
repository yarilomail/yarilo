package jmaplogin

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// handshakeAuth is fakeAuth behind an auth service whose handshake says what
// it runs: answered is whether one came, plain whether it lists PLAIN.
type handshakeAuth struct {
	fakeAuth
	n               *atomic.Int32
	answered, plain bool
}

func (c handshakeAuth) Authenticate(username, password, s, ip, lip, sid string) (Login, error) {
	c.n.Add(1)
	return c.fakeAuth.Authenticate(username, password, s, ip, lip, sid)
}
func (c handshakeAuth) OffersPasswords() bool { return c.plain }
func (c handshakeAuth) Answered() bool        { return c.answered }

// Basic is a PLAIN login and follows the auth service's handshake: without
// PLAIN in it the challenge names no Basic and a Basic request is 401 before
// the service is asked; with it, as before; with no handshake yet, 503 and no
// challenge composed from a guess (#2830).
func TestJMAPBasicFollowsTheHandshake(t *testing.T) {
	for _, tc := range []struct {
		name            string
		answered, plain bool
		want            int
		basic, called   bool
	}{
		{"PLAIN not announced", true, false, http.StatusUnauthorized, false, false},
		{"PLAIN announced", true, true, http.StatusOK, true, true},
		{"no handshake yet", false, false, http.StatusServiceUnavailable, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var n atomic.Int32
			base := startProxy(t, Options{Auth: handshakeAuth{fakeAuth{users: map[string]string{"u1": "pw"}}, &n, tc.answered, tc.plain}})
			do := func(auth string) *http.Response { //nolint:bodyclose // closed inside, before returning
				req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/.well-known/jmap", nil)
				if auth != "" {
					req.Header.Set("Authorization", auth)
				}
				resp, err := keepAliveClient().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close() //nolint:errcheck
				return resp
			}
			if resp := do(basic("u1", "pw")); resp.StatusCode != tc.want { //nolint:bodyclose // closed in do
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.want)
			}
			if (n.Load() > 0) != tc.called {
				t.Fatalf("the auth service was asked %d times", n.Load())
			}
			resp := do("") //nolint:bodyclose // closed in do
			challenge := strings.Join(resp.Header.Values("WWW-Authenticate"), ", ")
			if strings.Contains(challenge, "Basic") != tc.basic {
				t.Fatalf("challenge %q (status %d), Basic wanted %v", challenge, resp.StatusCode, tc.basic)
			}
			if !tc.answered && (challenge != "" || resp.StatusCode != http.StatusServiceUnavailable) {
				t.Fatalf("before a handshake: %d with challenge %q", resp.StatusCode, challenge)
			}
		})
	}
}

type onlyU1 struct{}

func (onlyU1) Authenticate(u, p, _, _ string) (*protocol.AuthResponse, error) {
	if u == "u1" && p == "pw" {
		return &protocol.AuthResponse{Result: protocol.AuthOK, Username: u}, nil
	}
	return &protocol.AuthResponse{Result: protocol.AuthFail}, nil
}

// jmap-login follows a live auth service, not one that answered once: with
// the service gone a password login is 503 with no challenge while a ticket,
// checked here, still opens the WebSocket; back with a list without PLAIN,
// Basic is no longer offered (#2830).
func TestJMAPFollowsALiveAuthService(t *testing.T) {
	o := authtest.NewOutage(t, onlyU1{})
	o.Start([]string{"PLAIN"})
	cl, err := authclient.Dial(o.Addr, nil, authclient.OptionsFrom(config.Defaults().AuthClient))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() }) //nolint:errcheck
	base := startProxy(t, Options{Auth: NewAuthService(cl), WebSocketTicketKey: "test-key", WebSocketTicketTTL: time.Minute})
	ticket := issueTicket(t, base)

	o.Stop()
	waitFor(t, func() bool { return len(cl.Mechanisms()) == 0 })
	if r := send(t, http.MethodGet, base+"/.well-known/jmap", basic("u1", "pw")); r.status != http.StatusServiceUnavailable ||
		len(r.header.Values("WWW-Authenticate")) != 0 {
		t.Fatalf("a password login with the service gone: %d, challenge %q", r.status, r.header.Values("WWW-Authenticate"))
	}
	if r := send(t, http.MethodGet, base+jmapcore.WebSocketPath+"?ticket="+ticket, ""); r.status != http.StatusOK || r.header.Get("Echo-"+hdrUser) != "u1" {
		t.Fatalf("a valid ticket with the service gone: %d as %q", r.status, r.header.Get("Echo-"+hdrUser))
	}

	o.Start([]string{"LOGIN"})
	waitFor(t, func() bool { return len(cl.Mechanisms()) > 0 })
	r := send(t, http.MethodGet, base+"/.well-known/jmap", "")
	if r.status != http.StatusUnauthorized || strings.Contains(strings.Join(r.header.Values("WWW-Authenticate"), ","), "Basic") {
		t.Fatalf("back without PLAIN: %d, challenge %q", r.status, r.header.Values("WWW-Authenticate"))
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("the client did not follow the service")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
