package pop3

import (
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

// When Serve returns, it closes what it wrapped, so the wrapper's auth
// client does not outlive it (#3084).
func TestServeClosesItsListenerWhenItReturns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		authAddr string
	}{
		{"no preamble", ""},
		{"preamble listener", "127.0.0.1:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := newTestOpts(t, &mockAuth{}, &mockMailbox{}, &mockIndex{})
			opts.AuthAddr = tc.authAddr
			ln := &goneListener{}
			if err := New(opts).Serve(ln); err == nil {
				t.Fatal("Serve returned no error from a failing Accept")
			}
			if n := ln.closed.Load(); n != 1 {
				t.Errorf("the listener was closed %d times, want 1", n)
			}
		})
	}
}
