package managesieve

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
)

// goneListener fails every Accept and counts its closes.
type goneListener struct {
	net.Listener
	closed atomic.Int32
}

func (l *goneListener) Accept() (net.Conn, error) { return nil, errors.New("listener gone") }
func (l *goneListener) Close() error              { l.closed.Add(1); return nil }

// When ServeManageSieve returns, it closes what it wrapped, so the wrapper's
// auth client does not outlive it (#3084).
func TestServeClosesItsListenerWhenItReturns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		authAddr string
	}{
		{"no preamble", ""},
		{"preamble listener", "127.0.0.1:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln := &goneListener{}
			srv := New(Options{MaxScriptSize: 100, MaxScripts: 3, MaxStorage: 500, AuthAddr: tc.authAddr})
			if err := srv.ServeManageSieve(context.Background(), ln); err == nil {
				t.Fatal("ServeManageSieve returned no error from a failing Accept")
			}
			if n := ln.closed.Load(); n != 1 {
				t.Errorf("the listener was closed %d times, want 1", n)
			}
		})
	}
}
