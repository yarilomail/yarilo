package backendsock

import (
	"net"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The socket carries the user timeout and the keepalive pace; 0 leaves the
// kernel's 0 and Go's own 15 s keepalive.
func TestTheSocketCarriesTheUserTimeout(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	for _, tc := range []struct {
		name                 string
		ut                   time.Duration
		user, ka, idle, intv int
	}{
		{"20 s", 20 * time.Second, 20000, 1, 20, 20},
		{"7 s", 7 * time.Second, 7000, 1, 7, 7},
		{"off", 0, 0, 1, 15, 15},
	} {
		c, err := Dialer(tc.ut).DialContext(t.Context(), "tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		rc, err := c.(syscall.Conn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var user, ka, idle, intv int
		var gerr error
		get := func(fd uintptr, level, opt int) int {
			v, err := unix.GetsockoptInt(int(fd), level, opt)
			if err != nil && gerr == nil {
				gerr = err
			}
			return v
		}
		if err := rc.Control(func(fd uintptr) {
			user = get(fd, unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
			ka = get(fd, unix.SOL_SOCKET, unix.SO_KEEPALIVE)
			idle = get(fd, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE)
			intv = get(fd, unix.IPPROTO_TCP, unix.TCP_KEEPINTVL)
		}); err != nil || gerr != nil {
			t.Fatal(err, gerr)
		}
		_ = c.Close()
		if user != tc.user || ka != tc.ka || idle != tc.idle || intv != tc.intv {
			t.Errorf("%s: TCP_USER_TIMEOUT %d ms, SO_KEEPALIVE %d, TCP_KEEPIDLE %d, TCP_KEEPINTVL %d; want %d, %d, %d, %d",
				tc.name, user, ka, idle, intv, tc.user, tc.ka, tc.idle, tc.intv)
		}
	}
}
