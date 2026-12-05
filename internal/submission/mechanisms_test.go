package submission

import (
	"net"
	"strings"
	"testing"

	"github.com/emersion/go-sasl"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	"github.com/yarilomail/yarilo/v2/internal/submission/proxy"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// A backend serving logins itself offers auth.mechanisms: the EHLO AUTH line
// carries only the list, and AUTH with a mechanism outside it is refused as
// unknown (#2830).
func TestTheSubmissionBackendOffersAuthMechanisms(t *testing.T) {
	srv := New(Options{
		Config:     config.SubmissionProtocolConfig{Hostname: "mx.example.com", MaxMsgSize: 1 << 20},
		AuthRelay:  authtest.RelayTo(t, authtest.PlainOnly(oauthBearerAuth{user: "alice@example.com", token: "t"})),
		Proxy:      proxy.New(buildStubRelay(t), "mx.example.com"),
		Mechanisms: []string{"PLAIN"},
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln, nil) }()
	t.Cleanup(func() { ln.Close() })
	c := dialSMTP(t, ln.Addr().String())
	defer c.Close()
	if _, params := c.Extension("AUTH"); strings.TrimSpace(params) != "PLAIN" {
		t.Fatalf("EHLO AUTH %q, want PLAIN alone", params)
	}
	err = c.Auth(sasl.NewLoginClient("alice@example.com", "x"))
	if err == nil || !strings.Contains(err.Error(), "504") {
		t.Fatalf("AUTH LOGIN outside the list: %v", err)
	}
}
