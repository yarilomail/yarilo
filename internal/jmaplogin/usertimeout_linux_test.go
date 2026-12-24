package jmaplogin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// sockopts reads the options backend_user_timeout sets, from the socket under
// a plain or a TLS connection.
func sockopts(t *testing.T, c net.Conn) (userMs, keepalive, idle, intvl int) {
	t.Helper()
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	rc, err := c.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var gerr error
	if err := rc.Control(func(fd uintptr) {
		get := func(level, opt int) int {
			v, err := unix.GetsockoptInt(int(fd), level, opt)
			if err != nil && gerr == nil {
				gerr = err
			}
			return v
		}
		userMs = get(unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
		keepalive = get(unix.SOL_SOCKET, unix.SO_KEEPALIVE)
		idle = get(unix.IPPROTO_TCP, unix.TCP_KEEPIDLE)
		intvl = get(unix.IPPROTO_TCP, unix.TCP_KEEPINTVL)
	}); err != nil {
		t.Fatal(err)
	}
	if gerr != nil {
		t.Fatal(gerr)
	}
	return userMs, keepalive, idle, intvl
}

// Every backend connection, plain or TLS, carries the user timeout and a
// keepalive at the same pace; 0 leaves the user timeout at the kernel's 0 and
// the keepalive at Go's own 15 s, as before the key.
func TestTheBackendSocketCarriesTheUserTimeout(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	addr := srv.Listener.Addr().String()
	for _, tc := range []struct {
		name                 string
		ut                   time.Duration
		withTLS              bool
		user, ka, idle, intv int
	}{
		{"plain, 20 s", 20 * time.Second, false, 20000, 1, 20, 20},
		{"TLS, 20 s", 20 * time.Second, true, 20000, 1, 20, 20},
		{"plain, 7 s", 7 * time.Second, false, 7000, 1, 7, 7},
		{"plain, off", 0, false, 0, 1, 15, 15},
		{"TLS, off", 0, true, 0, 1, 15, 15},
	} {
		d := backendDialer{timeout: 5 * time.Second, userTimeout: tc.ut,
			tls: &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}}
		dial := d.plain
		if tc.withTLS {
			dial = d.withTLS
		}
		c, err := dial(context.Background(), "tcp", addr)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		user, ka, idle, intv := sockopts(t, c)
		_ = c.Close()
		if user != tc.user || ka != tc.ka || idle != tc.idle || intv != tc.intv {
			t.Errorf("%s: TCP_USER_TIMEOUT %d ms, SO_KEEPALIVE %d, TCP_KEEPIDLE %d, TCP_KEEPINTVL %d; want %d, %d, %d, %d",
				tc.name, user, ka, idle, intv, tc.user, tc.ka, tc.idle, tc.intv)
		}
	}
}
