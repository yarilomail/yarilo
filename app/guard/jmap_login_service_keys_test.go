package guard_test

import (
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// The jmap-login times and sizes render as the chart's values say: the
// defaults load as config.Defaults(), values of their own reach the config,
// and an explicit 0 of a required key renders a configuration the pod refuses.
func TestJMAPLoginServiceKeysReachTheConfig(t *testing.T) {
	t.Parallel()
	const on = "components:\n  jmapLogin:\n    enabled: true\n"
	out, err := renderWith(t, on)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	d := config.Defaults()
	cfg := loadRendered(t, out)
	if got, want := jmapLoginKeys(cfg), jmapLoginKeys(d); got != want {
		t.Fatalf("defaults: %v, want %v", got, want)
	}

	out, err = renderWith(t, on+`    http_read_header_timeout: 11
    http_timeout: 72
    http_idle_timeout: 13
    backend_idle_conn_timeout: 14
    backend_response_header_timeout: 15
    backend_idle_conns: 16
    backend_retry_window: 17
    push_reconnect_window: 18
    shutdown_poll_ms: 19
    kick_retry_ms: 20
    cors_max_age: 21
    backend_dial_timeout: 9
    push_backend_ping: 8
    push_backend_silence: 23
    backend_user_timeout: 6
general:
  shutdown_timeout: 22
`)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	want := [16]int{11, 72, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 9, 8, 23, 6}
	if got := jmapLoginKeys(loadRendered(t, out)); got != want {
		t.Fatalf("set: %v, want %v", got, want)
	}

	// The two windows and the user timeout are off at 0; the rest are refused.
	out, err = renderWith(t, on+"    backend_retry_window: 0\n    push_reconnect_window: 0\n    backend_user_timeout: 0\n")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	if got := loadRendered(t, out).JMAPLoginService; got.BackendRetryWindow != 0 || got.PushReconnectWindow != 0 || got.BackendUserTimeout != 0 {
		t.Fatalf("0 loaded as %d, %d and %d", got.BackendRetryWindow, got.PushReconnectWindow, got.BackendUserTimeout)
	}
	for _, key := range []string{"http_timeout", "backend_idle_conns", "kick_retry_ms", "cors_max_age", "backend_dial_timeout", "push_backend_ping", "push_backend_silence"} {
		out, err = renderWith(t, on+"    "+key+": 0\n")
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, out)
		}
		if err := loadRenderedErr(t, out); err == nil || !strings.Contains(err.Error(), "jmap_login_service."+key) {
			t.Errorf("%s 0 loaded: %v", key, err)
		}
	}
}

func jmapLoginKeys(c *config.Config) [16]int {
	j := c.JMAPLoginService
	return [16]int{
		j.HTTPReadHeaderTimeout, j.HTTPTimeout, j.HTTPIdleTimeout, j.BackendIdleConnTimeout,
		j.BackendResponseHeaderTimeout, j.BackendIdleConns, j.BackendRetryWindow, j.PushReconnectWindow,
		j.ShutdownPollMs, j.KickRetryMs, j.CORSMaxAge, c.General.ShutdownTimeout, j.BackendDialTimeout,
		j.PushBackendPing, j.PushBackendSilence, j.BackendUserTimeout,
	}
}
