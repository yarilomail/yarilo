package config

import (
	"strings"
	"testing"
)

// The login bounds and paces moved into keys (docs-internal#486, #497): each
// is positive at load, backend_reroutes takes 0, and the director backoff
// floor may not pass its ceiling.
func TestLoginTimesAtLoad(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string // want "" loads
	}{
		{"pre_auth_timeout zero", "login:\n  pre_auth_timeout: 0\n", "login.pre_auth_timeout"},
		{"auth_handshake_poll_ms zero", "login:\n  auth_handshake_poll_ms: 0\n", "login.auth_handshake_poll_ms"},
		{"client_gone_grace zero", "login:\n  client_gone_grace: 0\n", "login.client_gone_grace"},
		{"director_lookup_timeout zero", "login:\n  director_lookup_timeout: 0\n", "login.director_lookup_timeout"},
		{"kick_reconnect_delay_ms zero", "login:\n  kick_reconnect_delay_ms: 0\n", "login.kick_reconnect_delay_ms"},
		{"preamble_read_timeout zero", "login:\n  preamble_read_timeout: 0\n", "login.preamble_read_timeout"},
		{"compress_quiet_ms zero", "login:\n  compress_quiet_ms: 0\n", "login.compress_quiet_ms"},
		{"compress_guard_refresh_ms zero", "login:\n  compress_guard_refresh_ms: 0\n", "login.compress_guard_refresh_ms"},
		{"backend_reroutes zero routes none", "login:\n  backend_reroutes: 0\n", ""},
		{"backend_reroutes negative", "login:\n  backend_reroutes: -1\n", "login.backend_reroutes"},
		{"backoff floor above the ceiling", "login:\n  director_reconnect_backoff_min: 61\n", "login.director_reconnect_backoff_min"},
		{"backoff floor at the ceiling", "login:\n  director_reconnect_backoff_min: 60\n", ""},
		{"sasl_exchange_ttl zero", "auth_service:\n  sasl_exchange_ttl: 0\n", "auth_service.sasl_exchange_ttl"},
		{"max_concurrent_requests zero", "auth_service:\n  max_concurrent_requests: 0\n", "auth_service.max_concurrent_requests"},
		{"startup_retry_delay_ms zero", "auth_service:\n  startup_retry_delay_ms: 0\n", "auth_service.startup_retry_delay_ms"},
		{"dial_check_timeout zero", "auth_service:\n  dial_check_timeout: 0\n", "auth_service.dial_check_timeout"},
		{"shared_acl_lookup_timeout zero", "protocol:\n  imap:\n    shared_acl_lookup_timeout: 0\n", "protocol.imap.shared_acl_lookup_timeout"},
		{"client_idle_timeout zero", "protocol:\n  submission:\n    client_idle_timeout: 0\n", "protocol.submission.client_idle_timeout"},
		{"write_timeout zero", "protocol:\n  submission:\n    write_timeout: 0\n", "protocol.submission.write_timeout"},
		{"userdb_lookup_timeout zero", "protocol:\n  lmtp:\n    userdb_lookup_timeout: 0\n", "protocol.lmtp.userdb_lookup_timeout"},
		{"compress_memory_share zero", "login:\n  compress_memory_share: 0\n", "login.compress_memory_share"},
		{"compress_memory_share above 1", "login:\n  compress_memory_share: 1.01\n", "login.compress_memory_share"},
		{"compress_memory_share 1", "login:\n  compress_memory_share: 1\n", ""},
		{"compress_memory_share half", "login:\n  compress_memory_share: 0.5\n", ""},
		{"master lookup timeout zero", "auth_client:\n  auth_client_master_lookup_timeout: 0\n", "auth_client.auth_client_master_lookup_timeout"},
		{"master lookup timeout negative", "auth_client:\n  auth_client_master_lookup_timeout: -1\n", "auth_client.auth_client_master_lookup_timeout"},
		{"master lookup timeout 1", "auth_client:\n  auth_client_master_lookup_timeout: 1\n", ""},
		{"rate_counter_timeout zero", "protocol:\n  lmtp:\n    rate_counter_timeout: 0\n", "protocol.lmtp.rate_counter_timeout"},
	} {
		_, err := loadYAML(t, tc.body)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.want != "" && err == nil:
			t.Errorf("%s: loaded", tc.name)
		case tc.want != "" && !strings.Contains(err.Error(), tc.want):
			t.Errorf("%s: %v, want it to name %s", tc.name, err, tc.want)
		}
	}
}
