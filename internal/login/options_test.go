package login

import (
	"context"
	"net"
	"testing"
	"time"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// testOpts fills what a test leaves unset with the chart's values: the package
// substitutes nothing, the config and these tests do.
func testOpts(o Options) Options {
	if o.Timing == (Timing{}) {
		o.Timing = TimingFrom(config.Defaults().Login)
	}
	if o.ProxyTimeout == 0 {
		o.ProxyTimeout = time.Duration(config.Defaults().Login.LoginProxyTimeout) * time.Second
	}
	if o.GreetingTimeout == 0 {
		o.GreetingTimeout = time.Duration(config.Defaults().Login.LoginGreetingTimeout) * time.Second
	}
	if o.AuthClient == (authclient.Options{}) {
		o.AuthClient = authclient.OptionsFrom(config.Defaults().AuthClient)
	}
	if o.TransientRetryBackoff == 0 {
		o.TransientRetryBackoff = time.Duration(config.Defaults().Login.TransientRetryBackoffMs) * time.Millisecond
	}
	if o.AuthMaxAttempts == 0 {
		o.AuthMaxAttempts = 3
	}
	if o.WardenConns == 0 {
		o.WardenConns = 4
	}
	if o.DirectorDialTimeout == 0 {
		o.DirectorDialTimeout = time.Duration(config.Defaults().DirectorService.PeerDialTimeout) * time.Second
	}
	if o.SieveMaxInvalidCmds == 0 {
		o.SieveMaxInvalidCmds = 3
	}
	if o.LookupHoldMax == 0 {
		o.LookupHoldMax = 20
	}
	if o.LookupHoldBackoff == 0 {
		o.LookupHoldBackoff = 150 * time.Millisecond
	}
	if o.SessionSyncInterval == 0 {
		o.SessionSyncInterval = 30 * time.Second
	}
	if o.ProxyTimeout == 0 {
		o.ProxyTimeout = 30 * time.Second
	}
	if o.HAProxyTimeout == 0 {
		o.HAProxyTimeout = 3 * time.Second
	}
	return o
}

// newServer is New over testOpts, shut down when the test ends: a server left
// running keeps its auth client and its sessions, and the next test or the
// next -count round runs among them (#3084).
func newServer(t *testing.T, o Options) *Server {
	t.Helper()
	s := New(testOpts(o))
	shutdownAtEnd(t, s)
	return s
}

// startSession runs one session on conn, as Serve would, and ends the test
// only after it has returned: closing conn first ends it. A session left
// running keeps an auth client that no Shutdown closes (#3084).
func startSession(t *testing.T, s *Server, conn net.Conn) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleConn(conn)
	}()
	// A proxied session waits ClientGoneGrace for what its backend still owes.
	limit := s.opts.Timing.ClientGoneGrace + 5*time.Second
	t.Cleanup(func() {
		_ = conn.Close()
		select {
		case <-done:
		case <-time.After(limit):
			t.Errorf("the session on %v did not end within %v of its connection closing", conn.LocalAddr(), limit)
		}
	})
}

// shutdownAtEnd shuts down a server a test built itself, when the test ends.
// A session still live then would end inside a later test and move the
// process-wide session gauge that test reads (#3089), so it fails this one.
func shutdownAtEnd(t *testing.T, s *Server) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("sessions still live 2 s into the shutdown at the end of the test: %v", err)
		}
	})
}
