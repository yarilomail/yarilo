package authclient

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Each auth_client setting the master client reads lands in its own field.
func TestSettingsComeFromTheConfig(t *testing.T) {
	got := SettingsFrom(config.AuthClientConfig{DialTimeout: 2, StartupBackoffMinMs: 3, StartupBackoffMaxMs: 4,
		PoolProbeDivisor: 5, PoolCloseWaitMs: 6})
	want := Settings{DialTimeout: 2 * time.Second, StartupBackoffMin: 3 * time.Millisecond,
		StartupBackoffMax: 4 * time.Millisecond, ProbeDivisor: 5, CloseWait: 6 * time.Millisecond}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// A dial timeout that is not positive is refused before any dial.
func TestDialRefusesANonPositiveTimeout(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		s := testSettings
		s.DialTimeout = d
		if _, err := Dial("127.0.0.1:1", nil, s); err == nil {
			t.Errorf("dial timeout %v: no error", d)
		}
	}
}

// The probe threshold follows the divisor: idle 300 s probes after 75 s at 4
// and after 150 s at 2.
func TestPoolProbeThresholdFollowsTheDivisor(t *testing.T) {
	for _, c := range []struct {
		div  int
		want time.Duration
	}{{4, 75 * time.Second}, {2, 150 * time.Second}} {
		s := testSettings
		s.ProbeDivisor = c.div
		if got := NewPool("127.0.0.1:1", nil, 1, 300*time.Second, s).probeThreshold(); got != c.want {
			t.Errorf("divisor %d: %v, want %v", c.div, got, c.want)
		}
	}
}

// DialWaiting paces its attempts by the startup backoff.
func TestMasterDialWaitingFollowsTheStartupBackoff(t *testing.T) {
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
		s := testSettings
		s.StartupBackoffMin, s.StartupBackoffMax = backoff, backoff
		if _, err := DialWaiting(t.Context(), ln.Addr().String(), nil, 300*time.Millisecond, s); err == nil {
			t.Fatal("a listener that drops every connection was dialled")
		}
		return n.Load()
	}
	if fast, slow := attempts(20*time.Millisecond), attempts(150*time.Millisecond); fast <= slow+2 {
		t.Errorf("a 20 ms backoff made %d attempts, a 150 ms one %d", fast, slow)
	}
}
