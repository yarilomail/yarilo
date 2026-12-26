package jmaplogin

import (
	"net"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// bindZero has Serve bind port 0 and hand over the address it got, so no
// test frees a port for the server to bind again.
func bindZero(opts *Options) <-chan net.Addr {
	bound := make(chan net.Addr, 1)
	opts.Addr = "127.0.0.1:0"
	opts.OnListen = func(a net.Addr) { bound <- a }
	if opts.Timing == (Timing{}) {
		opts.Timing = TimingFrom(config.Defaults())
	}
	return bound
}

// boundAddr waits for the address bindZero hands over, or for Serve to fail.
func boundAddr(t *testing.T, bound <-chan net.Addr, served <-chan error) string {
	t.Helper()
	select {
	case a := <-bound:
		return a.String()
	case err := <-served:
		t.Fatalf("serve: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the server never bound its port")
	}
	return ""
}
