package config

import (
	"fmt"
	"strings"
	"testing"
)

// yamlAt writes value at a dotted path.
func yamlAt(path, value string) string {
	var b strings.Builder
	parts := strings.Split(path, ".")
	for i, p := range parts {
		b.WriteString(strings.Repeat("  ", i) + p + ":")
		if i == len(parts)-1 {
			b.WriteString(" " + value)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// An off key: left out it keeps Defaults(), an explicit 0 loads as 0 (off), 7
// as 7 (or the value probe names), and a negative value is refused by name.
func TestZeroTurnsTheSettingOff(t *testing.T) {
	// 7 for each key, or the value probe names for a key bounded below 7.
	probe := map[string]int{"auth_client.auth_client_pool_idle_timeout": 300,
		// May not be below jmap_login_service.push_reconnect_window's default 120.
		"protocol.jmap.jmap_websocket_timeout": 120,
		// Must exceed backend_dial_timeout 5 plus backend_user_timeout 20.
		"jmap_login_service.backend_retry_window": 26,
		// Must exceed readiness_touch_interval 5 plus login.backend_user_timeout 20.
		"login.backend_resume_window": 26,
		// Must stay below sieve_scripts_lock_ttl's default 5.
		"sieve.sieve_scripts_lock_wait": 4}
	keys := offKeys(&Config{})
	if len(keys) < 65 {
		t.Fatalf("only %d keys: the table lost rows", len(keys))
	}
	for i, key := range keys {
		t.Run(key.path, func(t *testing.T) {
			field := func(cfg *Config) int { return *offKeys(cfg)[i].v }
			cfg, err := loadYAML(t, "mode: single\n")
			if err != nil {
				t.Fatal(err)
			}
			if got, want := field(cfg), field(Defaults()); got != want {
				t.Errorf("left out, it loads as %d, want the default %d", got, want)
			}
			seven := 7
			if v, ok := probe[key.path]; ok {
				seven = v
			}
			for _, v := range []int{0, seven} {
				cfg, err := loadYAML(t, yamlAt(key.path, fmt.Sprint(v)))
				if err != nil {
					t.Fatalf("%d: %v", v, err)
				}
				if got := field(cfg); got != v {
					t.Errorf("%d loads as %d", v, got)
				}
			}
			_, err = loadYAML(t, yamlAt(key.path, "-1"))
			if err == nil || !strings.Contains(err.Error(), key.path) {
				t.Errorf("-1 was not refused naming %s: %v", key.path, err)
			}
		})
	}
}

// The table above tests the keys it holds; this one must stay in it (#3140).
func TestANegativeJoinReadyWaitIsRefused(t *testing.T) {
	const key = "director_service.join_ready_wait"
	if _, err := loadYAML(t, yamlAt(key, "-1")); err == nil || !strings.Contains(err.Error(), key) {
		t.Errorf("-1 was not refused naming %s: %v", key, err)
	}
}

// A required key: left out it keeps its positive default, 7 loads (or the
// value probe names for a key bounded below 7), and an explicit 0 or a
// negative value is refused by name.
func TestARequiredKeyHasNoOff(t *testing.T) {
	probe := map[string]int{"auth.cache.backend_lookup_timeout": 4,
		// RFC 1939 §3: not below 600.
		"protocol.pop3.pop3_idle_timeout": 601,
		// Must exceed fts_search_poll_interval_ms's default 250.
		"fts.fts_search_stall_timeout_ms":                  251,
		"auth_client.auth_client_reconnect_backoff_max_ms": 7000, "auth_client.auth_client_startup_backoff_max_ms": 7000,
		// May not be below backend_register.reconnect_backoff_min_ms's default 1000.
		"backend_register.reconnect_backoff_max_ms": 7000,
		// Waits that must exceed storage.mail_lock_ttl's default 30.
		"storage.mail_lock_wait": 31, "backend_api.index_rebuild_lock_wait": 31,
		// Waits that must exceed their own lease's default.
		"backend_api.crypt_job_lock_wait": 61, "storage.mdbox_rebuild_lock_wait": 91,
		"backend_api.user_lock_wait": 31,
		// May not be above director_service.peer_write_deadline's default 5.
		"director_service.peer_quit_write_deadline": 4,
		// Must exceed warden_service.sweep_interval's default 15.
		"warden_service.session_ttl": 91,
		// Must exceed backend_retry_window's 45 and backend_response_header_timeout's 50.
		"jmap_login_service.http_timeout": 51,
		// Must exceed jmap_login_service.backend_user_timeout's default 20.
		"jmap_login_service.backend_response_header_timeout": 21,
		// Must exceed jmap_login_service.push_backend_ping's default 10.
		"jmap_login_service.push_backend_silence": 11}
	keys := requiredKeys(&Config{})
	if len(keys) < 50 {
		t.Fatalf("only %d keys: the table lost rows", len(keys))
	}
	for i, key := range keys {
		t.Run(key.path, func(t *testing.T) {
			field := func(cfg *Config) int { return *requiredKeys(cfg)[i].v }
			cfg, err := loadYAML(t, "mode: single\n")
			if err != nil {
				t.Fatalf("left out: %v", err)
			}
			if got := field(cfg); got <= 0 || got != field(Defaults()) {
				t.Errorf("left out, it loads as %d, want the positive default %d", got, field(Defaults()))
			}
			want := 7
			if v, ok := probe[key.path]; ok {
				want = v
			}
			if cfg, err = loadYAML(t, yamlAt(key.path, fmt.Sprint(want))); err != nil {
				t.Fatal(err)
			}
			if got := field(cfg); got != want {
				t.Errorf("%d loads as %d", want, got)
			}
			for _, v := range []string{"0", "-1"} {
				if _, err := loadYAML(t, yamlAt(key.path, v)); err == nil || !strings.Contains(err.Error(), key.path) {
					t.Errorf("%s was not refused naming %s: %v", v, key.path, err)
				}
			}
		})
	}
}

// A list entry that leaves a numeric key out takes its default; an explicit 0
// is kept (#2167 review: vhosts 0 is "no traffic").
func TestAListEntryKeepsItsDefaultsWhenItSaysNothing(t *testing.T) {
	cfg, err := loadYAML(t, `
director_service:
  mail_servers:
    - {host: a, port: 143}
    - {host: b, port: 143, vhosts: 0}
quota:
  quota_warnings:
    - {quota_warning_name: w1}
    - {quota_warning_name: w2, quota_warning_percentage: 80}
auth:
  oauth2:
    - {oauth2_mode: local_jwt, oauth2_jwks_url: "https://idp/jwks"}
    - {oauth2_mode: local_jwt, oauth2_jwks_url: "https://idp/jwks", oauth2_http_timeout_ms: 900, oauth2_token_expire_grace_seconds: 0}
`)
	if err != nil {
		t.Fatal(err)
	}
	ms, w, o := cfg.DirectorService.MailServers, cfg.Quota.Warnings, cfg.Auth.OAuth2
	rows := []struct {
		name      string
		got, want int
	}{
		{"mail_servers[0].vhosts", ms[0].Vhosts, 100},
		{"mail_servers[1].vhosts", ms[1].Vhosts, 0},
		{"quota_warnings[0].percentage", w[0].Percentage, 100},
		{"quota_warnings[1].percentage", w[1].Percentage, 80},
		{"oauth2[0].http_timeout_ms", o[0].HTTPTimeoutMs, 5000},
		{"oauth2[0].token_expire_grace_seconds", o[0].TokenExpireGraceSeconds, 60},
		{"oauth2[1].http_timeout_ms", o[1].HTTPTimeoutMs, 900},
		{"oauth2[1].token_expire_grace_seconds", o[1].TokenExpireGraceSeconds, 0},
	}
	for _, r := range rows {
		if r.got != r.want {
			t.Errorf("%s = %d, want %d", r.name, r.got, r.want)
		}
	}
}

// lmtp_user_concurrency_limit keeps its 2.4.1 meaning: -1 is unlimited, 0 is
// refused while LMTP runs.
func TestLMTPConcurrencyKeepsItsReleasedMeaning(t *testing.T) {
	const lmtp = "services:\n  lmtp:\n    enabled: true\n    port: 24\n"
	if _, err := loadYAML(t, lmtp+"protocol:\n  lmtp:\n    lmtp_user_concurrency_limit: -1\n"); err != nil {
		t.Errorf("-1 refused: %v", err)
	}
	if _, err := loadYAML(t, lmtp+"protocol:\n  lmtp:\n    lmtp_user_concurrency_limit: 0\n"); err == nil {
		t.Error("0 was accepted")
	}
}

// A passdb entry's pool settings: unset stays nil (the driver's default), 0
// stays 0, a negative value is refused by name.
func TestPassdbPoolZeroIsOff(t *testing.T) {
	cfg, err := loadYAML(t, "auth:\n  passdb:\n    - driver: static\n      static_password: x\n      max_open_conns: 0\n      conn_max_lifetime: 30\n")
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Auth.Passdb[0]
	if p.MaxOpenConns == nil || *p.MaxOpenConns != 0 || p.ConnMaxLifetime == nil || *p.ConnMaxLifetime != 30 || p.MaxIdleConns != nil {
		t.Errorf("pool = %v %v %v; want 0, 30, unset", p.MaxOpenConns, p.ConnMaxLifetime, p.MaxIdleConns)
	}
	if _, err := loadYAML(t, "auth:\n  passdb:\n    - driver: static\n      static_password: x\n      conn_max_idle_time: -1\n"); err == nil ||
		!strings.Contains(err.Error(), "auth.passdb[0].conn_max_idle_time") {
		t.Errorf("a negative pool setting was not refused by name: %v", err)
	}
}

// A size of nothing is refused where no size has no meaning.
func TestASizeOfNothingIsRefused(t *testing.T) {
	for _, key := range []string{"storage.mdbox_rotate_size", "fts.fts_detection_sample_bytes"} {
		for _, v := range []string{`"0"`, `"0M"`} {
			if _, err := loadYAML(t, yamlAt(key, v)); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("%s %s was not refused: %v", key, v, err)
			}
		}
		if _, err := loadYAML(t, yamlAt(key, `"20M"`)); err != nil {
			t.Errorf("%s 20M refused: %v", key, err)
		}
	}
}

// A conversation limit above what one stored member list holds is refused;
// the most it holds loads.
func TestAThreadLimitPastOneMemberListIsRefused(t *testing.T) {
	const key = "threading.threading_max_thread"
	cases := []struct {
		value   int
		refused bool
	}{{MaxThreadMembers, false}, {MaxThreadMembers + 1, true}}
	for _, c := range cases {
		_, err := loadYAML(t, yamlAt(key, fmt.Sprint(c.value)))
		if refused := err != nil && strings.Contains(err.Error(), key); refused != c.refused {
			t.Errorf("%d: %v, want refused %v", c.value, err, c.refused)
		}
	}
}

// backend_lookup_timeout must stay below auth_client_verify_timeout, both
// settings: below it loads, at it or above it is refused by name, and a
// raised verify timeout lets a longer lookup timeout load.
func TestBackendLookupTimeoutStaysBelowTheVerifyTimeout(t *testing.T) {
	const key = "auth.cache.backend_lookup_timeout"
	for _, c := range []struct {
		lookup, verify int
		ok             bool
	}{{4, 5, true}, {5, 5, false}, {6, 5, false}, {6, 10, true}, {9, 9, false}} {
		yaml := fmt.Sprintf("auth:\n  cache:\n    backend_lookup_timeout: %d\nauth_client:\n  auth_client_verify_timeout: %d\n", c.lookup, c.verify)
		_, err := loadYAML(t, yaml)
		switch {
		case c.ok && err != nil:
			t.Errorf("%d below %d: %v", c.lookup, c.verify, err)
		case !c.ok && (err == nil || !strings.Contains(err.Error(), key)):
			t.Errorf("%d with verify %d was not refused naming %s: %v", c.lookup, c.verify, key, err)
		}
	}
}

// A backoff minimum above its maximum is refused by name; equal loads.
func TestAuthClientBackoffMinimumStaysAtOrBelowItsMaximum(t *testing.T) {
	for _, pair := range []string{"reconnect", "startup"} {
		for _, c := range []struct {
			min, max int
			ok       bool
		}{{300, 300, true}, {300, 299, false}} {
			yaml := fmt.Sprintf("auth_client:\n  auth_client_%s_backoff_min_ms: %d\n  auth_client_%s_backoff_max_ms: %d\n", pair, c.min, pair, c.max)
			_, err := loadYAML(t, yaml)
			name := "auth_client_" + pair + "_backoff_min_ms"
			switch {
			case c.ok && err != nil:
				t.Errorf("%s %d/%d: %v", pair, c.min, c.max, err)
			case !c.ok && (err == nil || !strings.Contains(err.Error(), name)):
				t.Errorf("%s %d/%d was not refused naming %s: %v", pair, c.min, c.max, name, err)
			}
		}
	}
}

// The director's ring pairs: the reconnect backoff's minimum may equal its
// maximum but not pass it, and the QUIT's write deadline may equal the
// ordinary write deadline but not pass it. Each refusal names the key that
// is over.
func TestDirectorRingPairsStayInOrder(t *testing.T) {
	for _, c := range []struct {
		small, big string
		a, b       int
		ok         bool
	}{
		{"peer_reconnect_backoff_min", "peer_reconnect_backoff_max", 9, 9, true},
		{"peer_reconnect_backoff_min", "peer_reconnect_backoff_max", 9, 8, false},
		{"peer_quit_write_deadline", "peer_write_deadline", 3, 3, true},
		{"peer_quit_write_deadline", "peer_write_deadline", 4, 3, false},
	} {
		yaml := fmt.Sprintf("director_service:\n  %s: %d\n  %s: %d\n", c.small, c.a, c.big, c.b)
		_, err := loadYAML(t, yaml)
		name := "director_service." + c.small
		switch {
		case c.ok && err != nil:
			t.Errorf("%s %d, %s %d: %v", c.small, c.a, c.big, c.b, err)
		case !c.ok && (err == nil || !strings.Contains(err.Error(), name)):
			t.Errorf("%s %d over %s %d was not refused naming %s: %v", c.small, c.a, c.big, c.b, name, err)
		}
	}
}

// A backend's default ring weight is a ring weight: 100 loads, 101 is refused
// by name.
func TestTheDefaultBackendWeightStaysInTheRingsRange(t *testing.T) {
	if _, err := loadYAML(t, "director_service:\n  backend_default_vhosts: 100\n"); err != nil {
		t.Errorf("100: %v", err)
	}
	if _, err := loadYAML(t, "director_service:\n  backend_default_vhosts: 101\n"); err == nil || !strings.Contains(err.Error(), "director_service.backend_default_vhosts") {
		t.Errorf("101 was not refused naming the key: %v", err)
	}
}

// auth_client_pool_probe_after must stay below a pool idle timeout that is
// on; with eviction off (0) any positive value loads.
func TestPoolProbeAfterStaysBelowTheIdleTimeout(t *testing.T) {
	const key = "auth_client.auth_client_pool_probe_after"
	for _, c := range []struct {
		after, idle int
		ok          bool
	}{{75, 300, true}, {300, 300, false}, {400, 300, false}, {400, 0, true}} {
		yaml := fmt.Sprintf("auth_client:\n  auth_client_pool_probe_after: %d\n  auth_client_pool_idle_timeout: %d\n", c.after, c.idle)
		_, err := loadYAML(t, yaml)
		switch {
		case c.ok && err != nil:
			t.Errorf("%d with idle %d: %v", c.after, c.idle, err)
		case !c.ok && (err == nil || !strings.Contains(err.Error(), key)):
			t.Errorf("%d with idle %d was not refused naming %s: %v", c.after, c.idle, key, err)
		}
	}
}
