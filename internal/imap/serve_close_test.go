package imap_test

import (
	"errors"
	"net"
	"sync/atomic"
	"testing"

	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// goneListener fails every Accept and counts its closes.
type goneListener struct {
	net.Listener
	closed atomic.Int32
}

func (l *goneListener) Accept() (net.Conn, error) { return nil, errors.New("listener gone") }
func (l *goneListener) Close() error              { l.closed.Add(1); return nil }
func (l *goneListener) Addr() net.Addr            { return &net.TCPAddr{} }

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
			srv := imapserver.New(imapserver.Options{
				Mailbox:  maildir.New(),
				Index:    file.New(),
				Resolver: &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"},
				AuthAddr: tc.authAddr,
			})
			ln := &goneListener{}
			if err := srv.Serve(ln); err == nil {
				t.Fatal("Serve returned no error from a failing Accept")
			}
			if n := ln.closed.Load(); n < 1 {
				t.Error("Serve returned with its listener open")
			}
		})
	}
}
