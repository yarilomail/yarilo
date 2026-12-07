package config

import (
	"bytes"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The loader takes folder keys only as §14.1 and §14.4 allow them.
func TestFolderKeysAreCheckedAtLoad(t *testing.T) {
	ok := MailCryptConfig{Write: "age", Keys: "folder", KeyType: "x25519", UserKey: "server",
		ServerPublicKey: "/k/pub", ServerPrivateKeys: "/k/priv", PrivateKeys: "/g/priv"}
	none := func(m *MailCryptConfig) { m.UserKey = "none"; m.ServerPublicKey = "" }
	password := func(m *MailCryptConfig) { m.UserKey = "password"; m.PasswordDerivations = 4 }
	redis := map[string]DictConfig{"metadata": {Driver: "redis"}}
	fileAt := func(path string) map[string]DictConfig {
		return map[string]DictConfig{"metadata": {Driver: "file", Settings: map[string]any{"path": path}}}
	}
	for _, tc := range []struct {
		name  string
		edit  func(*MailCryptConfig)
		want  string // "" accepts
		dicts map[string]DictConfig
		noTLS bool
	}{
		{"folder with server keys", func(*MailCryptConfig) {}, "", nil, false},
		{"folder under none", func(m *MailCryptConfig) { m.UserKey = "none"; m.ServerPublicKey = "" }, "", nil, false},
		{"global as before", func(m *MailCryptConfig) { *m = MailCryptConfig{Write: "age", Keys: "global", PublicKey: "/g/pub"} }, "", nil, false},
		{"an unknown keys", func(m *MailCryptConfig) { m.Keys = "user" }, "neither global nor folder", nil, false},
		{"folder without age", func(m *MailCryptConfig) { m.Write = "off" }, "needs write: age", nil, false},
		{"folder beside a global public key", func(m *MailCryptConfig) { m.PublicKey = "/g/pub" }, "set public_key", nil, false},
		{"an unknown key type", func(m *MailCryptConfig) { m.KeyType = "rsa" }, "neither x25519 nor hybrid", nil, false},
		{"an unknown user key", func(m *MailCryptConfig) { m.UserKey = "token" }, "none of server, none and password", nil, false},
		{"password mode", password, "", nil, false},
		{"password mode sized from memory", func(m *MailCryptConfig) { password(m); m.PasswordDerivations = 0 }, "", nil, false},
		{"password mode with a negative bound", func(m *MailCryptConfig) { password(m); m.PasswordDerivations = -1 }, "password_derivations", nil, false},
		{"password mode without internal TLS", password, "internal_tls disabled", nil, true},
		{"server mode without internal TLS", func(*MailCryptConfig) {}, "", nil, true},
		{"server without its keys", func(m *MailCryptConfig) { m.ServerPrivateKeys = "" }, "needs server_public_key", nil, false},
		{"none without a metadata dict", none, "there is none", map[string]DictConfig{}, false},
		{"none with a file dict under the mail root", none, "under storage.maildir_root", fileAt("/var/mail/meta/%u.json"), false},
		{"none with a file dict in the home", none, "in the user's home", fileAt("%h/metadata.json"), false},
		{"none with a file dict off the mail volume", none, "", fileAt("/var/lib/yarilo/meta/%u.json"), false},
		{"server with no metadata dict", func(*MailCryptConfig) {}, "", map[string]DictConfig{}, false},
		{"password with a public namespace and the server key", func(m *MailCryptConfig) { password(m); m.PublicNamespace = "Public/" }, "", nil, false},
		{"password with a public namespace, no server key", func(m *MailCryptConfig) {
			password(m)
			m.PublicNamespace, m.ServerPrivateKeys = "Public/", ""
		}, `password with the public namespace "Public/" needs storage.mail_crypt.server_public_key and server_private_keys`, nil, false},
		{"password without a public namespace or a server key", func(m *MailCryptConfig) { password(m); m.ServerPrivateKeys = "" }, "", nil, false},
	} {
		m := ok
		tc.edit(&m)
		if tc.dicts == nil {
			tc.dicts = redis
		}
		cfg := &Config{Dicts: tc.dicts, Storage: StorageConfig{MailCrypt: m, MaildirRoot: "/var/mail"},
			InternalTLS: InternalTLSConfig{Enabled: !tc.noTLS}}
		err := checkFolderKeys(m)
		if err == nil {
			err = checkUserKeyStore(cfg)
		}
		if err == nil {
			err = checkPasswordMode(cfg)
		}
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err %v, want one saying %q", tc.name, err, tc.want)
		}
	}
}

// Under user_key: password an OAuth2 login brings no password, so its user
// could never read their mail: refused at load (MAILCRYPT §14.4).
func TestPasswordModeRefusesOAuth2(t *testing.T) {
	m := MailCryptConfig{Write: "age", Keys: "folder", KeyType: "x25519", UserKey: "password", PasswordDerivations: 2}
	cfg := &Config{Storage: StorageConfig{MailCrypt: m}, InternalTLS: InternalTLSConfig{Enabled: true}}
	if err := checkPasswordMode(cfg); err != nil {
		t.Fatalf("password mode alone: %v", err)
	}
	cfg.Auth.OAuth2 = []OAuth2Entry{{}}
	if err := checkPasswordMode(cfg); err == nil || !strings.Contains(err.Error(), "auth.oauth2") {
		t.Fatalf("password mode with OAuth2: %v", err)
	}
	m.UserKey = "server"
	cfg.Storage.MailCrypt = m
	if err := checkPasswordMode(cfg); err != nil {
		t.Fatalf("server mode with OAuth2: %v", err)
	}
}

// The bound on derivations: as configured, or a quarter of the memory limit
// over 32 MiB, read back from GOMEMLIMIT (90 % of the limit), at least 1.
func TestPasswordDerivationLimit(t *testing.T) {
	mi := int64(1 << 20)
	for _, tc := range []struct {
		set  int
		gml  int64
		want int
	}{
		{3, 0, 3},
		{0, 0, 1},
		{0, 1<<63 - 1, 1},
		{0, 1024 * mi / 10 * 9, 8}, // 1 GiB limit: 256 MiB / 32 MiB
		{0, 320 * mi / 10 * 9, 2},  // 320 MiB: 80 MiB / 32 MiB
		{0, 100 * mi / 10 * 9, 1},  // under 128 MiB: at least 1
	} {
		if got := (MailCryptConfig{PasswordDerivations: tc.set}).PasswordDerivationLimit(tc.gml); got != tc.want {
			t.Errorf("set %d, GOMEMLIMIT %d: %d, want %d", tc.set, tc.gml, got, tc.want)
		}
	}
}

// A master login under user_key: password is warned about at load, not
// refused: it is the operator's choice (MAILCRYPT §14.4).
func TestPasswordModeWarnsOfMasterLogins(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	cfg := &Config{Storage: StorageConfig{MailCrypt: MailCryptConfig{Keys: "folder", UserKey: "password"}},
		InternalTLS: InternalTLSConfig{Enabled: true}}
	if err := checkPasswordMode(cfg); err != nil || buf.Len() != 0 {
		t.Fatalf("no master logins: %v %q", err, buf.String())
	}
	cfg.Auth.MasterUsers.Enabled = true
	if err := checkPasswordMode(cfg); err != nil || !strings.Contains(buf.String(), "master") {
		t.Fatalf("master logins: %v %q", err, buf.String())
	}
}

// A public namespace is found at load, for the password-mode check
// (MAILCRYPT §14.7).
func TestAPublicNamespaceIsFoundAtLoad(t *testing.T) {
	cfg, err := loadYAML(t, "acl:\n  enabled: true\nnamespaces:\n  - {type: personal, prefix: \"\", separator: \"/\", inbox: true}\n  - {type: shared, prefix: \"Public/\", separator: \"/\", location: \"maildir:/srv/public\"}\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.MailCrypt.PublicNamespace != "Public/" {
		t.Fatalf("public namespace %q", cfg.Storage.MailCrypt.PublicNamespace)
	}
}

// key_type defaults to hybrid in Defaults() and in the chart's values
// (owner, 2026-12-07); TestFolderKeysAreCheckedAtLoad keeps x25519 valid.
func TestTheKeyTypeDefaultsToHybrid(t *testing.T) {
	if got := Defaults().Storage.MailCrypt.KeyType; got != "hybrid" {
		t.Fatalf("Defaults() key_type %q, want hybrid", got)
	}
	values, err := os.ReadFile("../../helm/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^    key_type: hybrid$`).Match(values) {
		t.Fatal("helm/values.yaml does not default key_type to hybrid")
	}
}

// user_key: password and none keep their rules under keys: global, where the
// folder keys a store already has are read with the user's key (MAILCRYPT
// §14.6): the login pods pass the password, and none needs the dict.
func TestUserKeyModesUnderKeysGlobal(t *testing.T) {
	m := MailCryptConfig{Write: "age", Keys: "global", UserKey: "password"}
	if !m.PasswordMode() {
		t.Fatal("keys: global, user_key: password is not password mode")
	}
	cfg := &Config{Storage: StorageConfig{MailCrypt: m}}
	if err := checkPasswordMode(cfg); err == nil || !strings.Contains(err.Error(), "internal_tls") {
		t.Fatalf("password under global without internal TLS: %v", err)
	}
	m.UserKey = "none"
	cfg.Storage.MailCrypt = m
	if err := checkUserKeyStore(cfg); err == nil || !strings.Contains(err.Error(), "dicts.metadata") {
		t.Fatalf("none under global without the dict: %v", err)
	}
}
