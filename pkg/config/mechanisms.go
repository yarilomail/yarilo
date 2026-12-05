package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
)

// SCRAMDrivers are the passdb drivers that can return SCRAM verifiers; a
// test in internal/auth/passdbs builds each driver and holds this list to
// what it can do.
var SCRAMDrivers = []string{"sqlite", "mysql", "postgres", "passwd-file", "static"}

// checkMechanisms refuses an auth.mechanisms the server could not honour: an
// unknown name, an empty list, a mechanism nothing can serve, and SCRAM or
// OAuth under user_key: password, whose users could never read their mail.
func checkMechanisms(cfg *Config) error {
	names := cfg.Auth.Mechanisms
	if names == nil {
		return nil
	}
	if len(names) == 0 {
		return fmt.Errorf("config: auth.mechanisms: an empty list offers no way to log in; leave it unset for the derived list")
	}
	for _, n := range names {
		if strings.HasSuffix(strings.ToUpper(n), "-PLUS") {
			return fmt.Errorf("config: auth.mechanisms: %q: a -PLUS variant follows its base mechanism, list %s", n, protocol.BaseMechanism(n))
		}
		if !protocol.KnownMechanism(n) {
			return fmt.Errorf("config: auth.mechanisms: %q is not a mechanism this server serves (%s)", n, strings.Join(protocol.Mechanisms, ", "))
		}
	}
	listed := func(m string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, m) })
	}
	scram := listed(protocol.MechScramSha256) || listed(protocol.MechScramSha1)
	oauth := listed(protocol.MechOAuthBearer) || listed(protocol.MechXOAuth2)
	if scram && !slices.ContainsFunc(cfg.Auth.Passdb, func(e PassdbEntry) bool { return slices.Contains(SCRAMDrivers, e.Driver) }) {
		return fmt.Errorf("config: auth.mechanisms: SCRAM is listed and no passdb driver can return SCRAM verifiers")
	}
	if oauth && len(cfg.Auth.OAuth2) == 0 {
		return fmt.Errorf("config: auth.mechanisms: OAUTHBEARER or XOAUTH2 is listed without auth.oauth2")
	}
	if cfg.Storage.MailCrypt.PasswordMode() && (scram || oauth) {
		return fmt.Errorf("config: auth.mechanisms: SCRAM or OAuth listed under storage.mail_crypt.user_key: password: those logins bring no password, and their users could never read their mail")
	}
	return nil
}
