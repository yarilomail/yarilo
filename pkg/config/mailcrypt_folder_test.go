package config

import (
	"strings"
	"testing"
)

// The loader takes folder keys only as §14.1 and §14.4 allow them.
func TestFolderKeysAreCheckedAtLoad(t *testing.T) {
	ok := MailCryptConfig{Write: "age", Keys: "folder", KeyType: "x25519", UserKey: "server",
		ServerPublicKey: "/k/pub", ServerPrivateKeys: "/k/priv", PrivateKeys: "/g/priv"}
	none := func(m *MailCryptConfig) { m.UserKey = "none"; m.ServerPublicKey = "" }
	redis := map[string]DictConfig{"metadata": {Driver: "redis"}}
	fileAt := func(path string) map[string]DictConfig {
		return map[string]DictConfig{"metadata": {Driver: "file", Settings: map[string]any{"path": path}}}
	}
	for _, tc := range []struct {
		name  string
		edit  func(*MailCryptConfig)
		want  string // "" accepts
		dicts map[string]DictConfig
	}{
		{"folder with server keys", func(*MailCryptConfig) {}, "", nil},
		{"folder under none", func(m *MailCryptConfig) { m.UserKey = "none"; m.ServerPublicKey = "" }, "", nil},
		{"global as before", func(m *MailCryptConfig) { *m = MailCryptConfig{Write: "age", Keys: "global", PublicKey: "/g/pub"} }, "", nil},
		{"an unknown keys", func(m *MailCryptConfig) { m.Keys = "user" }, "neither global nor folder", nil},
		{"folder without age", func(m *MailCryptConfig) { m.Write = "off" }, "needs write: age", nil},
		{"folder beside a global public key", func(m *MailCryptConfig) { m.PublicKey = "/g/pub" }, "set public_key", nil},
		{"an unknown key type", func(m *MailCryptConfig) { m.KeyType = "rsa" }, "neither x25519 nor hybrid", nil},
		{"an unknown user key", func(m *MailCryptConfig) { m.UserKey = "password" }, "neither server nor none", nil},
		{"server without its keys", func(m *MailCryptConfig) { m.ServerPrivateKeys = "" }, "needs server_public_key", nil},
		{"none without a metadata dict", none, "there is none", map[string]DictConfig{}},
		{"none with a file dict under the mail root", none, "under storage.maildir_root", fileAt("/var/mail/meta/%u.json")},
		{"none with a file dict in the home", none, "in the user's home", fileAt("%h/metadata.json")},
		{"none with a file dict off the mail volume", none, "", fileAt("/var/lib/yarilo/meta/%u.json")},
		{"server with no metadata dict", func(*MailCryptConfig) {}, "", map[string]DictConfig{}},
	} {
		m := ok
		tc.edit(&m)
		if tc.dicts == nil {
			tc.dicts = redis
		}
		cfg := &Config{Dicts: tc.dicts, Storage: StorageConfig{MailCrypt: m, MaildirRoot: "/var/mail"}}
		err := checkFolderKeys(m)
		if err == nil {
			err = checkUserKeyStore(cfg)
		}
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err %v, want one saying %q", tc.name, err, tc.want)
		}
	}
}
