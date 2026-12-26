package login

import (
	"net"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The leg to a backend carries login.backend_user_timeout as its
// TCP_USER_TIMEOUT and keepalive pace; 0 leaves the kernel's own.
func TestTheBackendLegCarriesTheUserTimeout(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	for _, tc := range []struct {
		ut         time.Duration
		user, idle int
	}{{20 * time.Second, 20000, 20}, {0, 0, 15}} {
		c, err := dialBackend(ln.Addr().String(), nil, time.Now().Add(5*time.Second), tc.ut)
		if err != nil {
			t.Fatal(err)
		}
		rc, err := c.(syscall.Conn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var user, idle int
		var e1, e2 error
		if err := rc.Control(func(fd uintptr) {
			user, e1 = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
			idle, e2 = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_KEEPIDLE)
		}); err != nil || e1 != nil || e2 != nil {
			t.Fatal(err, e1, e2)
		}
		_ = c.Close()
		if user != tc.user || idle != tc.idle {
			t.Errorf("user timeout %v: TCP_USER_TIMEOUT %d ms, TCP_KEEPIDLE %d; want %d, %d", tc.ut, user, idle, tc.user, tc.idle)
		}
	}
}
