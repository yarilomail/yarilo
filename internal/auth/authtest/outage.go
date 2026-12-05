package authtest

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
)

// Outage runs the auth service on one address that a test can stop, its
// connections included, as a pod that went away, and start again with
// another auth.mechanisms.
type Outage struct {
	Addr string

	t      *testing.T
	chain  []protocol.Passdb
	mu     sync.Mutex
	ln     net.Listener
	conns  []net.Conn
	cancel context.CancelFunc
}

// NewOutage reserves an address for the service; nothing listens until Start.
func NewOutage(t *testing.T, auth protocol.Authenticator) *Outage {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("authtest: listen: %v", err)
	}
	o := &Outage{Addr: ln.Addr().String(), t: t, chain: []protocol.Passdb{chainEntry(auth)}}
	ln.Close() //nolint:errcheck
	t.Cleanup(o.Stop)
	return o
}

// Start serves the address with auth.mechanisms set to mechs (nil: unset).
func (o *Outage) Start(mechs []string) {
	o.t.Helper()
	var ln net.Listener
	var err error
	for range 50 {
		if ln, err = new(net.ListenConfig).Listen(context.Background(), "tcp", o.Addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		o.t.Fatalf("authtest: listen %s: %v", o.Addr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	o.mu.Lock()
	o.ln, o.cancel = ln, cancel
	o.mu.Unlock()
	go protocol.NewServer(o.chain, protocol.WithMechanisms(mechs)).Serve(ctx, tracked{ln, o}) //nolint:errcheck
}

// Stop closes the listener and every connection the service accepted.
func (o *Outage) Stop() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cancel != nil {
		o.cancel()
		o.ln.Close() //nolint:errcheck
		o.cancel = nil
	}
	for _, c := range o.conns {
		c.Close() //nolint:errcheck
	}
	o.conns = nil
}

type tracked struct {
	net.Listener
	o *Outage
}

func (l tracked) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.o.mu.Lock()
		l.o.conns = append(l.o.conns, c)
		l.o.mu.Unlock()
	}
	return c, err
}
