package jmaplogin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// upgradeBackend is a WebSocket backend that echoes every message.
func upgradeBackend(t *testing.T) string {
	t.Helper()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{wsSubprotocol}})
		if err != nil {
			return
		}
		defer c.CloseNow() //nolint:errcheck
		for {
			typ, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if c.Write(r.Context(), typ, b) != nil {
				return
			}
		}
	}))
	t.Cleanup(b.Close)
	return b.Listener.Addr().String()
}

// testTLS returns a server config and a client config that trusts it.
func testTLS(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	ts := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(ts.Close)
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	return ts.TLS.Clone(), &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
}

// openUpgrade opens a WebSocket through the proxy; a non-nil client config
// dials TLS.
func openUpgrade(t *testing.T, base string, client *tls.Config) *websocket.Conn {
	t.Helper()
	u := "ws://" + strings.TrimPrefix(base, "http://") + "/jmap/ws/"
	tr := &http.Transport{}
	if client != nil {
		u = "wss://" + strings.TrimPrefix(base, "http://") + "/jmap/ws/"
		tr.TLSClientConfig = client
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{ //nolint:bodyclose // the library owns the handshake response and nils its body
		HTTPClient:   &http.Client{Transport: tr},
		HTTPHeader:   http.Header{"Authorization": {basic("u1", "pw")}},
		Subprotocols: []string{wsSubprotocol},
	})
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("websocket through the proxy: %v (status %d)", err, code)
	}
	t.Cleanup(func() { c.CloseNow() }) //nolint:errcheck
	return c
}

func echoes(c *websocket.Conn) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if c.Write(ctx, websocket.MessageText, []byte(`{"ping":1}`)) != nil {
		return false
	}
	_, b, err := c.Read(ctx)
	return err == nil && string(b) == `{"ping":1}`
}

// closedWithin reports whether the peer closes c within the wait.
func closedWithin(c *websocket.Conn, within time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	_, _, err := c.Read(ctx)
	return err != nil && ctx.Err() == nil
}

func eventually(cond func() bool) bool {
	for i := 0; i < 100; i++ {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// An upgraded connection stays accounted while it is open and is released
// when it closes, in clear and under TLS.
func TestAnUpgradedConnectionStaysAccounted(t *testing.T) {
	serverTLS, clientTLS := testTLS(t)
	for _, tc := range []struct {
		name           string
		server, client *tls.Config
	}{
		{"clear", nil, nil},
		{"tls", serverTLS, clientTLS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &fakeWarden{}
			_, base := startServer(t, Options{Router: StaticRouter{Addr: upgradeBackend(t)}, Warden: w, ExtTLS: tc.server})
			c := openUpgrade(t, base, tc.client)
			if !echoes(c) {
				t.Fatal("the upgraded connection does not carry bytes")
			}
			if n := w.countOp("connect"); n != 1 {
				t.Fatalf("%d connects, want 1", n)
			}
			if n := w.countOp("disconnect"); n != 0 {
				t.Errorf("%d disconnects while the connection is open, want 0", n)
			}
			_ = c.CloseNow()
			if !eventually(func() bool { return w.countOp("disconnect") == 1 }) {
				t.Errorf("%d disconnects after the close, want 1", w.countOp("disconnect"))
			}
		})
	}
}

// A kick, by session or by user, closes an upgraded connection.
func TestAKickEndsAnUpgradedConnection(t *testing.T) {
	for _, tc := range []struct {
		name string
		kick func(s *Server, id string) bool
	}{
		{"by session", func(s *Server, id string) bool { return s.kickSession(id) }},
		{"by user", func(s *Server, _ string) bool { return s.kickUser("u1", "admin") == 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &fakeWarden{}
			s, base := startServer(t, Options{Router: StaticRouter{Addr: upgradeBackend(t)}, Warden: w})
			c := openUpgrade(t, base, nil)
			if !echoes(c) {
				t.Fatal("the upgraded connection does not carry bytes")
			}
			calls := w.snapshot()
			if len(calls) == 0 {
				t.Fatal("the connection was never accounted")
			}
			if !tc.kick(s, calls[0].id) {
				t.Fatal("the kick found no connection")
			}
			if !closedWithin(c, time.Second) {
				t.Error("the upgraded connection outlived the kick")
			}
			if !eventually(func() bool { return w.countOp("disconnect") == 1 }) {
				t.Errorf("%d disconnects after the kick, want 1", w.countOp("disconnect"))
			}
		})
	}
}
