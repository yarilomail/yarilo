package login

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/sockaddr"
)

// closeSignal is a listener that says when it has been closed.
type closeSignal struct {
	net.Listener
	once   sync.Once
	closed chan struct{}
}

func (l *closeSignal) Close() error {
	err := l.Listener.Close()
	l.once.Do(func() { close(l.closed) })
	return err
}

// startAuthService serves srv on addr as yarilo-auth does and returns the
// function that stops it. The stop returns once Serve has returned and the
// listener is closed: Serve closes it on a goroutine of its own and can
// return before that goroutine ran, so its return alone does not say a dial
// is refused. Close the clients' connections first: Serve waits for the
// ones it is serving.
func startAuthService(t *testing.T, srv *protocol.Server, addr string) (stop func()) {
	t.Helper()
	ln, err := srv.Listen(addr, sockaddr.Perm{Mode: 0o600}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cl := &closeSignal{Listener: ln, closed: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		srv.Serve(ctx, cl) //nolint:errcheck
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			<-served
			<-cl.closed
		})
	}
	t.Cleanup(stop)
	return stop
}
