package config

import (
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	filedict "github.com/yarilomail/yarilo/v2/pkg/dict/file"
)

// MailCryptKeys is what storage.mail_crypt names, for mailcrypt.LoadKeys.
func (s StorageConfig) MailCryptKeys() mailcrypt.KeyFiles {
	return mailcrypt.KeyFiles{
		Write:         s.MailCrypt.Write,
		PublicKey:     s.MailCrypt.PublicKey,
		PrivateKeys:   s.MailCrypt.PrivateKeys,
		ReferenceKeys: s.MailCrypt.ReferenceKeys,

		Keys:              s.MailCrypt.Keys,
		KeyType:           s.MailCrypt.KeyType,
		UserKey:           s.MailCrypt.UserKey,
		ServerPublicKey:   s.MailCrypt.ServerPublicKey,
		ServerPrivateKeys: s.MailCrypt.ServerPrivateKeys,

		PasswordDerivations: s.MailCrypt.PasswordDerivationLimit(debug.SetMemoryLimit(-1)),

		PublicNamespace: s.MailCrypt.PublicNamespace,
	}
}

// PasswordMode reports whether user keys are wrapped with the login
// password (user_key: password): the login pods then pass the password to
// the backend, and nowhere else (MAILCRYPT §14.4). Under keys: global too,
// where the folder keys a store already has are read with it (§14.6).
func (m MailCryptConfig) PasswordMode() bool { return m.UserKey == "password" }

// checkMailCrypt refuses at load what is wrong in the config itself: an
// unknown write mode, a cache size that does not parse, a temp directory on
// the mail volume. Key files are read where a store is built, not here: every
// binary loads this config, and only those that open mail hold the keys.
func checkMailCrypt(s StorageConfig) error {
	switch s.MailCrypt.Write {
	case "off", "age", "":
	default:
		return fmt.Errorf("config: storage.mail_crypt.write: %q is neither off nor age", s.MailCrypt.Write)
	}
	if err := checkFolderKeys(s.MailCrypt); err != nil {
		return err
	}
	if _, err := resolveSize("storage.mail_crypt.reference_cache_size", s.MailCrypt.ReferenceCacheSize); err != nil {
		return err
	}
	dir := s.MailTempDir
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("config: storage.mail_temp_dir: %q is not an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	// Every location that holds mail or its index; mail_volatile_path is meant
	// to be local and may hold this directory.
	locations := map[string]string{
		"maildir_root": s.MaildirRoot, "mail_home": s.MailHome, "mail_path": s.MailPath,
		"mail_inbox_path": s.MailInboxPath, "mail_index_path": s.MailIndexPath,
		"mail_control_path": s.MailControlPath, "mail_alt_path": s.MailAltPath,
	}
	for name, loc := range locations {
		if root := staticPrefix(loc); root != "" && mailcrypt.Under(dir, root) {
			return fmt.Errorf("config: storage.mail_temp_dir: %s is under storage.%s (%s): decrypted mail would land on the mail volume", dir, name, loc)
		}
	}
	return nil
}

// staticPrefix is the directory part of a location template before its
// first variable: "/var/mail/%d/%n" is "/var/mail"; a relative one has none.
func staticPrefix(loc string) string {
	if i := strings.IndexByte(loc, '%'); i >= 0 {
		loc = loc[:i]
		// "/var/mail/u-%d" names homes in /var/mail, not in /var/mail/u-.
		if !strings.HasSuffix(loc, "/") {
			loc = filepath.Dir(loc)
		}
	}
	if !filepath.IsAbs(loc) {
		return ""
	}
	return filepath.Clean(loc)
}

// checkFolderKeys refuses at load what §14.1 and §14.4 rule out: folder keys
// beside a global public key that new mail would also be sealed to, and an
// unknown key type or user key protection.
func checkFolderKeys(m MailCryptConfig) error {
	switch m.Keys {
	case "global", "":
		return nil
	case "folder":
	default:
		return fmt.Errorf("config: storage.mail_crypt.keys: %q is neither global nor folder", m.Keys)
	}
	if m.Write != "age" {
		return fmt.Errorf("config: storage.mail_crypt.keys: folder needs write: age")
	}
	// New mail seals to its folder's key; a global public key would also be
	// sealed to (§14.1, reviewer 2026-12-04). private_keys stays, to read mail
	// sealed before the move to folder keys.
	if m.PublicKey != "" {
		return fmt.Errorf("config: storage.mail_crypt.keys: folder with public_key %q: new mail would be sealed to the global key too; set public_key to \"\"", m.PublicKey)
	}
	switch m.KeyType {
	case "x25519", "hybrid", "":
	default:
		return fmt.Errorf("config: storage.mail_crypt.key_type: %q is neither x25519 nor hybrid", m.KeyType)
	}
	switch m.UserKey {
	case "server", "":
		if m.ServerPublicKey == "" || m.ServerPrivateKeys == "" {
			return fmt.Errorf("config: storage.mail_crypt.user_key: server needs server_public_key and server_private_keys")
		}
	case "password":
		if m.Keys == "folder" && m.PublicNamespace != "" && (m.ServerPublicKey == "" || m.ServerPrivateKeys == "") {
			return fmt.Errorf("config: storage.mail_crypt.user_key: password with the public namespace %q needs storage.mail_crypt.server_public_key and server_private_keys: the server key opens public folders, which have no password", m.PublicNamespace)
		}
	case "none":
	default:
		return fmt.Errorf("config: storage.mail_crypt.user_key: %q is none of server, none and password", m.UserKey)
	}
	return nil
}

// checkUserKeyStore refuses at load a user_key: none that §14.4 rules out: no
// METADATA dict to keep the user keys in, which would fail only at the first
// save, and a file dict on the mail volume, which would put the unwrapped
// user key beside the mail it opens.
func checkUserKeyStore(cfg *Config) error {
	if cfg.Storage.MailCrypt.UserKey != "none" {
		return nil
	}
	return cfg.UserKeyDictUnfit()
}

// UserKeyDictUnfit says why dicts.metadata cannot keep user keys, nil when it
// can: there is one, and it lies neither in the user's home nor under any
// path of the mail volume (MAILCRYPT §14.4). The loader refuses user_key: none
// on it; the ring reads no key from a dict it names unfit, under any user_key.
func (cfg *Config) UserKeyDictUnfit() error {
	dc, ok := cfg.Dicts["metadata"]
	if !ok {
		return fmt.Errorf("config: storage.mail_crypt.user_key: none keeps the user keys in dicts.metadata, and there is none")
	}
	if dc.Driver != filedict.DriverName {
		return nil
	}
	path, _ := dc.Settings["path"].(string)
	if strings.Contains(path, "%h") {
		return fmt.Errorf("config: storage.mail_crypt.user_key: none with dicts.metadata at %q, in the user's home: the user key would lie on the mail volume", path)
	}
	s := cfg.Storage
	locations := map[string]string{
		"maildir_root": s.MaildirRoot, "mail_home": s.MailHome, "mail_path": s.MailPath,
		"mail_inbox_path": s.MailInboxPath, "mail_index_path": s.MailIndexPath,
		"mail_control_path": s.MailControlPath, "mail_alt_path": s.MailAltPath,
	}
	dir := staticPrefix(path)
	for name, loc := range locations {
		if root := staticPrefix(loc); root != "" && dir != "" && mailcrypt.Under(dir, root) {
			return fmt.Errorf("config: storage.mail_crypt.user_key: none with dicts.metadata at %q, under storage.%s (%s): the user key would lie on the mail volume", path, name, loc)
		}
	}
	return nil
}

// checkPasswordMode refuses at load what user_key: password rules out
// (§14.4): OAuth2, whose users bring a token and never the password that
// opens their key, so they could never read their mail; and a bound on
// derivations below one.
func checkPasswordMode(cfg *Config) error {
	m := cfg.Storage.MailCrypt
	if !m.PasswordMode() {
		return nil
	}
	// The login password crosses from the login pods to the backends: never
	// in clear on the cluster network.
	if !cfg.InternalTLS.Enabled {
		return fmt.Errorf("config: storage.mail_crypt.user_key: password with internal_tls disabled: the login password would cross the cluster network in clear")
	}
	if len(cfg.Auth.OAuth2) > 0 {
		return fmt.Errorf("config: storage.mail_crypt.user_key: password with auth.oauth2 configured: an OAuth2 login carries no password, and its user could never read their mail")
	}
	// A master login carries the master's password, which opens no user key:
	// such a session writes, and reads nothing encrypted. An operator's choice,
	// so said, not refused.
	if cfg.Auth.MasterUsers.Enabled {
		slog.Warn("config: storage.mail_crypt.user_key: password with auth.master_users enabled: a master login cannot read the user's encrypted mail")
	}
	if m.PasswordDerivations < 0 {
		return fmt.Errorf("config: storage.mail_crypt.password_derivations: %d, want 0 (sized from the memory limit) or more", m.PasswordDerivations)
	}
	return nil
}

// derivationBytes is what one scrypt derivation at N = 2^15, r = 8 takes.
const derivationBytes = 32 << 20

// PasswordDerivationLimit is the bound on derivations at once: the configured
// value, or with 0 a quarter of the container's memory limit over 32 MiB, at
// least 1. The limit is read from GOMEMLIMIT, which the chart sets to 90 % of
// it in every container; without one the bound is 1.
func (m MailCryptConfig) PasswordDerivationLimit(gomemlimit int64) int {
	if m.PasswordDerivations > 0 {
		return m.PasswordDerivations
	}
	if gomemlimit <= 0 || gomemlimit == math.MaxInt64 {
		return 1
	}
	// GOMEMLIMIT is 90 % of the limit, rounded down by the chart: back to
	// the limit, rounded up to a whole MiB.
	const mib = 1 << 20
	limit := (gomemlimit/9*10 + mib - 1) / mib * mib
	if n := int(limit / 4 / derivationBytes); n > 1 {
		return n
	}
	return 1
}
