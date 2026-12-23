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
