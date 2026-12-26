package jmaplogin

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// A login is logged at Info with the client address the warden and the limits
// use, here the one a trusted proxy's header names: once per connection, and
// again when that address changes on it.
func TestSuccessfulLoginIsLoggedOncePerConnection(t *testing.T) {
	var buf syncBuffer
	prev := slog.Default()
	// As logging.Setup tags every line: the login line must not tag it again.
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)).With("service", "jmap-login"))
	t.Cleanup(func() { slog.SetDefault(prev) })
	base := startProxy(t, Options{Warden: &fakeWarden{}, Auth: &addrAuth{}, ClientIPHeader: "CF-Connecting-IP",
		HAProxyTrustedNets: cidrs(t, "127.0.0.0/8")})
	for _, source := range []string{"203.0.113.7", "203.0.113.8"} {
		c := proxiedClient("")
		for range 2 {
			getWith(t, c, base, http.Header{"Cf-Connecting-Ip": {source}})
		}
		c.CloseIdleConnections()
	}
	pooled := proxiedClient("")
	for _, source := range []string{"203.0.113.9", "203.0.113.9", "203.0.113.10"} {
		getWith(t, pooled, base, http.Header{"Cf-Connecting-Ip": {source}})
	}
	var lines []string
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, `msg="login: auth"`) {
			lines = append(lines, l)
		}
	}
	if len(lines) != 4 {
		t.Fatalf("%d login lines, want 4 (two connections, then two addresses on one):\n%s", len(lines), buf.String())
	}
	for i, want := range []string{"remote_ip=203.0.113.7", "remote_ip=203.0.113.8", "remote_ip=203.0.113.9", "remote_ip=203.0.113.10"} {
		for _, field := range []string{want, "service=jmap-login", "user=u1", "mech=basic", "result=ok", "peer=127.0.0.1"} {
			if !strings.Contains(lines[i], field) {
				t.Errorf("line %d %q lacks %s", i, lines[i], field)
			}
		}
		if n := strings.Count(lines[i], "service="); n != 1 {
			t.Errorf("line %d names service %d times, want once: %s", i, n, lines[i])
		}
	}
}

// The request that asks for a WebSocket ticket is a login too.
func TestTicketRequestLoginIsLogged(t *testing.T) {
	var buf syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	base := startTicketProxy(t, time.Minute)
	if got := send(t, http.MethodPost, base+jmapcore.WebSocketTicketPath, basic("u1", "pw")); got.status != http.StatusOK {
		t.Fatalf("ticket request: %d", got.status)
	}
	out := buf.String()
	if !strings.Contains(out, `msg="login: auth"`) || !strings.Contains(out, "mech=basic") || !strings.Contains(out, "remote_ip=127.0.0.1") {
		t.Errorf("no login line for the ticket request:\n%s", out)
	}
}
