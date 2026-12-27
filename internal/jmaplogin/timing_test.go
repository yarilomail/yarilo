package jmaplogin

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Every key lands in its own field, in its own unit.
func TestTimingTakesEachKeyInItsUnit(t *testing.T) {
	c := config.Defaults()
	j := &c.JMAPLoginService
	j.HTTPReadHeaderTimeout, j.HTTPTimeout, j.HTTPIdleTimeout = 1, 2, 3
	j.BackendIdleConnTimeout, j.BackendResponseHeaderTimeout, j.BackendIdleConns = 4, 5, 6
	j.BackendRetryWindow, j.PushReconnectWindow = 7, 8
	j.ShutdownPollMs, j.KickRetryMs, j.CORSMaxAge = 9, 10, 11
	j.BackendDialTimeout, j.BackendUserTimeout = 16, 19
	j.PushBackendPing, j.PushBackendSilence = 17, 18
	c.BackendRegister.ReadinessTouchInterval = 12
	c.General.ShutdownTimeout = 13
	c.Protocol.JMAP.WebSocketTimeout, c.Protocol.JMAP.MaxConcurrentRequests = 14, 15
	got := TimingFrom(c)
	s, ms := time.Second, time.Millisecond
	want := Timing{
		ReadHeaderTimeout: 1 * s, Timeout: 2 * s, IdleTimeout: 3 * s,
		BackendIdleConnTimeout: 4 * s, BackendResponseHeaderTimeout: 5 * s, BackendIdleConns: 6,
		BackendDialTimeout: 16 * s, BackendUserTimeout: 19 * s, PushBackendPing: 17 * s, PushBackendSilence: 18 * s,
		SessionSurvival: true,
		RetryWindow:     7 * s, PushWindow: 8 * s, RetryPause: 12 * s,
		ShutdownTimeout: 13 * s, ShutdownPoll: 9 * ms,
		KickRetry: 10 * ms, CORSMaxAge: 11 * s,
		WebSocketTimeout: 14 * s, MaxConcurrentRequests: 15,
	}
	if got != want {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}
