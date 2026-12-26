package backendsock

import (
	"net"
	"testing"
	"time"
)

// The user timeout is the keepalive idle and interval and is set through
// Control; 0 is the plain dialer. A connection made with it works.
func TestDialerTakesTheUserTimeout(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	for _, tc := range []struct {
		name    string
		ut      time.Duration
		ka      net.KeepAliveConfig
		control bool
	}{
		{"20 s", 20 * time.Second, net.KeepAliveConfig{Enable: true, Idle: 20 * time.Second, Interval: 20 * time.Second}, true},
		{"3 s", 3 * time.Second, net.KeepAliveConfig{Enable: true, Idle: 3 * time.Second, Interval: 3 * time.Second}, true},
		{"off", 0, net.KeepAliveConfig{}, false},
	} {
		d := Dialer(tc.ut)
		if d.KeepAliveConfig != tc.ka || (d.Control != nil) != tc.control {
			t.Errorf("%s: keepalive %+v control %v, want %+v and %v", tc.name, d.KeepAliveConfig, d.Control != nil, tc.ka, tc.control)
		}
		c, err := d.DialContext(t.Context(), "tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_ = c.Close()
	}
}
