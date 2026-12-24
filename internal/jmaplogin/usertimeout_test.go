package jmaplogin

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The dialer takes backend_user_timeout as its keepalive idle and interval and
// sets the user timeout through Control on every platform; 0 is the plain
// dialer of before the key. The socket options themselves are read on Linux
// (usertimeout_linux_test.go).
func TestTheBackendDialerTakesTheUserTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	for _, tc := range []struct {
		name    string
		ut      time.Duration
		ka      net.KeepAliveConfig
		control bool
	}{
		{"20 s", 20 * time.Second, net.KeepAliveConfig{Enable: true, Idle: 20 * time.Second, Interval: 20 * time.Second}, true},
		{"off", 0, net.KeepAliveConfig{}, false},
	} {
		d := backendDialer{timeout: time.Second, userTimeout: tc.ut}
		nd := d.dialer()
		if nd.KeepAliveConfig != tc.ka || (nd.Control != nil) != tc.control {
			t.Errorf("%s: keepalive %+v control %v, want %+v and %v", tc.name, nd.KeepAliveConfig, nd.Control != nil, tc.ka, tc.control)
		}
		c, err := d.plain(context.Background(), "tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_ = c.Close()
	}
}
