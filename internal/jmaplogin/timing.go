package jmaplogin

import (
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Timing is jmap-login's time and pool settings, from jmap_login_service and
// the keys it shares with other services.
type Timing struct {
	ReadHeaderTimeout time.Duration
	Timeout           time.Duration
	IdleTimeout       time.Duration

	BackendIdleConnTimeout       time.Duration
	BackendResponseHeaderTimeout time.Duration
	BackendIdleConns             int
	BackendDialTimeout           time.Duration
	// BackendUserTimeout bounds unacknowledged or untaken data on a backend
	// connection and sets its keepalive; 0 leaves the kernel's own.
	BackendUserTimeout time.Duration

	// SessionSurvival is protocol.jmap.session_survival.enabled: false
	// sends each request once, with no 100 Continue hold, and closes a push
	// stream whose backend went away; the windows are then 0.
	SessionSurvival bool
	// RetryPause is the wait between attempts after the second, which
	// follows the first at once.
	RetryWindow time.Duration
	PushWindow  time.Duration
	RetryPause  time.Duration

	// PushBackendPing is how often a push stream's backend leg is asked for a
	// sign of life; past PushBackendSilence without one it is taken as lost.
	PushBackendPing    time.Duration
	PushBackendSilence time.Duration

	ShutdownTimeout time.Duration
	ShutdownPoll    time.Duration

	// KickRetry is the pause before a dropped kick source is dialled again;
	// CORSMaxAge how long a browser may keep a preflight answer.
	KickRetry  time.Duration
	CORSMaxAge time.Duration

	// Pings go at half WebSocketTimeout; MaxConcurrentRequests bounds one
	// WebSocket's requests in flight and queued.
	WebSocketTimeout      time.Duration
	MaxConcurrentRequests int
}

// TimingFrom reads Timing from a loaded config.
func TimingFrom(c *config.Config) Timing {
	j := c.JMAPLoginService
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	on := c.Protocol.JMAP.SessionSurvival.Enabled
	window := func(n int) time.Duration {
		if !on {
			return 0
		}
		return sec(n)
	}
	return Timing{
		SessionSurvival:              on,
		ReadHeaderTimeout:            sec(j.HTTPReadHeaderTimeout),
		Timeout:                      sec(j.HTTPTimeout),
		IdleTimeout:                  sec(j.HTTPIdleTimeout),
		BackendIdleConnTimeout:       sec(j.BackendIdleConnTimeout),
		BackendResponseHeaderTimeout: sec(j.BackendResponseHeaderTimeout),
		BackendIdleConns:             j.BackendIdleConns,
		BackendDialTimeout:           sec(j.BackendDialTimeout),
		BackendUserTimeout:           sec(j.BackendUserTimeout),
		RetryWindow:                  window(j.BackendRetryWindow),
		PushWindow:                   window(j.PushReconnectWindow),
		RetryPause:                   sec(c.BackendRegister.ReadinessTouchInterval),
		PushBackendPing:              sec(j.PushBackendPing),
		PushBackendSilence:           sec(j.PushBackendSilence),
		ShutdownTimeout:              sec(c.General.ShutdownTimeout),
		ShutdownPoll:                 time.Duration(j.ShutdownPollMs) * time.Millisecond,
		KickRetry:                    time.Duration(j.KickRetryMs) * time.Millisecond,
		CORSMaxAge:                   sec(j.CORSMaxAge),
		WebSocketTimeout:             sec(c.Protocol.JMAP.WebSocketTimeout),
		MaxConcurrentRequests:        c.Protocol.JMAP.MaxConcurrentRequests,
	}
}
