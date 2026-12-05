package login

import (
	"bufio"
	"log/slog"
	"net"
	"testing"
	"time"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
)

// The backend gets the login password under user_key: password only, and
// only the user's own: not under any other mode, not for a master login, not
// for a mechanism relayed without one (MAILCRYPT §14.4).
func TestThePasswordReachesTheBackendOnlyInPasswordMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		on   bool
		pre  preamble
		want string
	}{
		{"password mode", true, preamble{username: "u@x", password: "secret"}, "secret"},
		{"another mode", false, preamble{username: "u@x", password: "secret"}, ""},
		{"a master login", true, preamble{username: "master", authzid: "u@x", password: "master-secret"}, ""},
		{"a relayed mechanism", true, preamble{username: "u@x", authResult: &authclient.AuthResult{Token: "t"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ln.Close() })
			got := make(chan loginproto.Preamble, 1)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				p, _ := loginproto.Parse(bufio.NewReader(c))
				got <- p
			}()
			s := &Server{opts: testOpts(Options{Protocol: ProtocolIMAP, BackendAddr: ln.Addr().String(), PasswordToBackend: tc.on})}
			pre := tc.pre
			_, _, _ = s.openBackendSession(&pre, &authclient.AuthResult{Token: "t"},
				"u@x", "", ln.Addr().String(), "192.0.2.1", "sid", time.Now().Add(3*time.Second), slog.Default())
			select {
			case p := <-got:
				if string(p.Password) != tc.want {
					t.Fatalf("the backend got password %q, want %q", p.Password, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no preamble reached the backend")
			}
		})
	}
}
