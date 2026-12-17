package client

import (
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Each auth_client setting lands in its own Options field, in its unit.
func TestOptionsComeFromTheSettings(t *testing.T) {
	c := config.AuthClientConfig{VerifyTimeout: 2, RequestTimeout: 3, DialTimeout: 4, WriteTimeout: 6,
		KeepAliveIdle: 7, KeepAliveInterval: 8, KeepAliveCount: 9,
		ReconnectBackoffMinMs: 10, ReconnectBackoffMaxMs: 11, StartupBackoffMinMs: 12, StartupBackoffMaxMs: 13}
	want := Options{VerifyTimeout: 2 * time.Second, RequestTimeout: 3 * time.Second, DialTimeout: 4 * time.Second,
		WriteTimeout: 6 * time.Second, KeepAliveIdle: 7 * time.Second, KeepAliveInterval: 8 * time.Second, KeepAliveCount: 9,
		ReconnectBackoffMin: 10 * time.Millisecond, ReconnectBackoffMax: 11 * time.Millisecond,
		StartupBackoffMin: 12 * time.Millisecond, StartupBackoffMax: 13 * time.Millisecond}
	if got := OptionsFrom(c); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// New refuses Options with a field that is not positive, or a backoff whose
// minimum is above its maximum, before it dials.
func TestNewRefusesOptionsItCannotUse(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*Options)
		want string
	}{
		{"zero verify timeout", func(o *Options) { o.VerifyTimeout = 0 }, "verify timeout"},
		{"negative dial timeout", func(o *Options) { o.DialTimeout = -time.Second }, "dial timeout"},
		{"zero keepalive count", func(o *Options) { o.KeepAliveCount = 0 }, "keepalive count"},
		{"reconnect min above max", func(o *Options) { o.ReconnectBackoffMin = 2 * o.ReconnectBackoffMax }, "minimum is above"},
		{"startup min above max", func(o *Options) { o.StartupBackoffMin = 2 * o.StartupBackoffMax }, "minimum is above"},
	} {
		o := testOptions
		c.set(&o)
		if _, err := New("127.0.0.1:1", nil, o); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error naming %q", c.name, err, c.want)
		}
	}
}

// DialWaiting paces its attempts by the startup backoff: against a listener
// that drops every connection, a 20 ms backoff makes more attempts in 300 ms
// than a 150 ms one.
func TestDialWaitingFollowsTheStartupBackoff(t *testing.T) {
	attempts := func(backoff time.Duration) int64 {
		ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close() //nolint:errcheck
		var n atomic.Int64
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				n.Add(1)
				c.Close() //nolint:errcheck
			}
		}()
		o := testOptions
		o.StartupBackoffMin, o.StartupBackoffMax = backoff, backoff
		if _, err := DialWaiting(t.Context(), ln.Addr().String(), nil, 300*time.Millisecond, o); err == nil {
			t.Fatal("a listener that drops every connection was dialled")
		}
		return n.Load()
	}
	if fast, slow := attempts(20*time.Millisecond), attempts(150*time.Millisecond); fast <= slow+2 {
		t.Errorf("a 20 ms backoff made %d attempts, a 150 ms one %d", fast, slow)
	}
}
