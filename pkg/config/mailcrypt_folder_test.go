package config

import (
	"strings"
	"testing"
)

// The loader takes folder keys only as §14.1 and §14.4 allow them.
func TestFolderKeysAreCheckedAtLoad(t *testing.T) {
	ok := MailCryptConfig{Write: "age", Keys: "folder", KeyType: "x25519", UserKey: "server",
		ServerPublicKey: "/k/pub", ServerPrivateKeys: "/k/priv", PrivateKeys: "/g/priv"}
	for _, tc := range []struct {
		name string
		edit func(*MailCryptConfig)
		want string // "" accepts
	}{
		{"folder with server keys", func(*MailCryptConfig) {}, ""},
		{"folder under none", func(m *MailCryptConfig) { m.UserKey = "none"; m.ServerPublicKey = "" }, ""},
		{"global as before", func(m *MailCryptConfig) { *m = MailCryptConfig{Write: "age", Keys: "global", PublicKey: "/g/pub"} }, ""},
		{"an unknown keys", func(m *MailCryptConfig) { m.Keys = "user" }, "neither global nor folder"},
		{"folder without age", func(m *MailCryptConfig) { m.Write = "off" }, "needs write: age"},
		{"folder beside a global public key", func(m *MailCryptConfig) { m.PublicKey = "/g/pub" }, "set public_key"},
		{"an unknown key type", func(m *MailCryptConfig) { m.KeyType = "rsa" }, "neither x25519 nor hybrid"},
		{"an unknown user key", func(m *MailCryptConfig) { m.UserKey = "password" }, "neither server nor none"},
		{"server without its keys", func(m *MailCryptConfig) { m.ServerPrivateKeys = "" }, "needs server_public_key"},
	} {
		m := ok
		tc.edit(&m)
		err := checkFolderKeys(m)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err %v, want one saying %q", tc.name, err, tc.want)
		}
	}
}
