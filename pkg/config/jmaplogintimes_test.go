package config

import (
	"strings"
	"testing"
)

// Each jmap-login rule refuses at load, one value changed from the defaults,
// and names both keys of its pair; values just inside load.
func TestJMAPLoginTimesOutOfOrderAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"dial timeout not below the retry window", "jmap_login_service:\n  backend_dial_timeout: 45\n",
			[]string{"jmap_login_service.backend_dial_timeout", "jmap_login_service.backend_retry_window"}},
		{"retry window not above the dial timeout", "jmap_login_service:\n  backend_retry_window: 5\n",
			[]string{"jmap_login_service.backend_dial_timeout", "jmap_login_service.backend_retry_window"}},
		{"backend expire not below the retry window, director routing",
			"jmap_login_service:\n  director_addr: director:9090\ndirector_service:\n  backend_expire: 45\n",
			[]string{"director_service.backend_expire", "jmap_login_service.backend_retry_window"}},
		{"retry window not above backend expire, director routing",
			"jmap_login_service:\n  director_addr: director:9090\n  backend_retry_window: 30\n",
			[]string{"director_service.backend_expire", "jmap_login_service.backend_retry_window"}},
		{"silence not above the backend ping", "jmap_login_service:\n  push_backend_silence: 10\n",
			[]string{"jmap_login_service.push_backend_silence", "jmap_login_service.push_backend_ping"}},
		{"backend ping not below the silence", "jmap_login_service:\n  push_backend_ping: 25\n",
			[]string{"jmap_login_service.push_backend_silence", "jmap_login_service.push_backend_ping"}},
		{"retry window not below the request timeout", "jmap_login_service:\n  backend_retry_window: 60\n",
			[]string{"jmap_login_service.backend_retry_window", "jmap_login_service.http_timeout"}},
		{"request timeout not above the retry window", "jmap_login_service:\n  http_timeout: 30\n",
			[]string{"jmap_login_service.backend_retry_window", "jmap_login_service.http_timeout"}},
		{"push window over the websocket timeout", "jmap_login_service:\n  push_reconnect_window: 1801\n",
			[]string{"jmap_login_service.push_reconnect_window", "protocol.jmap.jmap_websocket_timeout"}},
		{"websocket timeout under the push window", "protocol:\n  jmap:\n    jmap_websocket_timeout: 119\n",
			[]string{"jmap_login_service.push_reconnect_window", "protocol.jmap.jmap_websocket_timeout"}},
	} {
		_, err := loadYAML(t, tc.body)
		if err == nil {
			t.Errorf("%s: loaded", tc.name)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %v, want it to name %q", tc.name, err, w)
			}
		}
	}
	for _, body := range []string{
		"jmap_login_service:\n  backend_retry_window: 59\n  push_reconnect_window: 1800\n",
		// A backend expire at or above the window is fine with a fixed backend.
		"jmap_login_service:\n  backend_addr: backend:8443\n  backend_retry_window: 30\ndirector_service:\n  backend_expire: 40\n",
		// A fixed backend wins over a director address, so it is not checked either.
		"jmap_login_service:\n  backend_addr: backend:8443\n  director_addr: director:9090\n  backend_retry_window: 30\ndirector_service:\n  backend_expire: 40\n",
		// The window off: a dial timeout and a backend expire above 0 pass.
		"jmap_login_service:\n  director_addr: director:9090\n  backend_retry_window: 0\n  backend_dial_timeout: 5\n",
		// The silence just above the ping.
		"jmap_login_service:\n  push_backend_ping: 24\n",
		// Just inside the chain.
		"jmap_login_service:\n  director_addr: director:9090\n  backend_retry_window: 31\n  backend_dial_timeout: 30\n",
		// A websocket timeout of 0 never closes a silent client: no bound.
		"jmap_login_service:\n  push_reconnect_window: 5000\nprotocol:\n  jmap:\n    jmap_websocket_timeout: 0\n",
		// Both windows off.
		"jmap_login_service:\n  backend_retry_window: 0\n  push_reconnect_window: 0\n",
	} {
		if _, err := loadYAML(t, body); err != nil {
			t.Errorf("%q: %v", body, err)
		}
	}
}
