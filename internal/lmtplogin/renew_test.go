package lmtplogin

import (
	"context"
	"net"
	"testing"
	"time"

	ymaster "github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/config"

	"github.com/yarilomail/yarilo/v2/internal/warden"
)

// shortTTL is the session TTL of the test warden: long enough for a renewal
// round trip, short enough that a transaction outlives it several times.
const shortTTL = 600 * time.Millisecond

func lmtpSessions(srv *warden.Server) int {
	n := 0
	for _, s := range srv.Sessions() {
		if s.Service == "lmtp" {
			n++
		}
	}
	return n
}

// A delivery whose transaction lives past the session TTL keeps its session,
// and with it its place under the user's concurrency limit, and gives it back
// when the transaction ends (#2820).
func TestALongLMTPTransactionStaysCounted(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := warden.NewServer(0, warden.WithSessionTTL(shortTTL), warden.WithSweepInterval(50*time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Serve(ctx, ln) //nolint:errcheck

	_, backendAddr := newStubBackend(t)
	proxyAddr := startLMTPLogin(t, testOpts(Options{
		Hostname:          "test.local",
		BackendAddr:       backendAddr,
		AuthMasterAddr:    startTestAuth(t),
		AuthMasterClient:  ymaster.SettingsFrom(config.Defaults().AuthClient),
		WardenAddr:        ln.Addr().String(),
		WardenDialTimeout: time.Second,
		ConcurrencyLimit:  1,
	}))

	first := dialMTA(t, proxyAddr)
	first.lmtpHandshake(t)
	first.mailFrom(t, "sender@example.com")
	first.rcpt(t, "charlie@example.com")

	time.Sleep(3 * shortTTL)
	if n := lmtpSessions(srv); n != 1 {
		t.Fatalf("%d lmtp sessions after three TTLs in an open transaction, want 1", n)
	}
	second := dialMTA(t, proxyAddr)
	second.lmtpHandshake(t)
	second.mailFrom(t, "sender@example.com")
	if code := second.tryRcpt(t, "charlie@example.com"); code != 451 {
		t.Fatalf("a second delivery at a limit of 1 got %d after three TTLs, want 451", code)
	}

	first.send(t, "RSET")
	if n := lmtpSessions(srv); n != 0 {
		t.Fatalf("%d lmtp sessions after the transaction ended, want 0", n)
	}
	if code := second.tryRcpt(t, "charlie@example.com"); code != 250 {
		t.Fatalf("a delivery after the first ended got %d, want 250", code)
	}
}
