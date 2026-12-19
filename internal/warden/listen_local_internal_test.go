package warden

import (
	"net"
	"testing"
)

// listenLocal binds a loopback port for a test server to Serve. The test keeps
// it bound: closing it and letting the server bind the address again would let
// a test of another package take the port in between (#2932).
func listenLocal(t *testing.T) net.Listener {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}
