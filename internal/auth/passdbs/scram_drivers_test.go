package passdbs

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// config.SCRAMDrivers, which the loader checks auth.mechanisms against, names
// exactly the drivers whose passdb returns SCRAM verifiers: a driver that
// gains or loses them fails here, not in production (#2830).
func TestSCRAMDriversIsWhatTheDriversDo(t *testing.T) {
	dir := t.TempDir()
	passwd := filepath.Join(dir, "passwd")
	if err := os.WriteFile(passwd, []byte("alice@x:{PLAIN}secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries := map[string]config.PassdbEntry{
		"sqlite":      {Driver: "sqlite", DSN: filepath.Join(dir, "db.sqlite"), PasswordQuery: "SELECT password FROM users WHERE username = %u"},
		"passwd-file": {Driver: "passwd-file", PasswdFile: passwd},
		"static":      {Driver: "static", StaticPassword: "{PLAIN}secret"},
	}
	for name, e := range entries {
		dbs, _, err := Build([]config.PassdbEntry{e}, testLookupTimeout)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_, serves := dbs[0].(protocol.SCRAMSha256Lookup)
		if serves != slices.Contains(config.SCRAMDrivers, name) {
			t.Errorf("%s returns SCRAM verifiers: %v; config.SCRAMDrivers says %v", name, serves, !serves)
		}
	}
	// mysql and postgres share the sqlite branch of Build and its passdb
	// type; they cannot be opened here, and are held to it by name.
	for _, name := range []string{"mysql", "postgres"} {
		if _, _, err := Build([]config.PassdbEntry{{Driver: name, DSN: "x"}}, testLookupTimeout); err != nil && strings.Contains(err.Error(), "unknown passdb driver") {
			t.Errorf("%s is no longer a driver Build knows", name)
		}
		if !slices.Contains(config.SCRAMDrivers, name) {
			t.Errorf("%s, an SQL passdb like sqlite, is missing from config.SCRAMDrivers", name)
		}
	}
	// Every name in the list is a driver.
	for _, name := range config.SCRAMDrivers {
		if _, _, err := Build([]config.PassdbEntry{{Driver: name}}, testLookupTimeout); err != nil && strings.Contains(err.Error(), "unknown passdb driver") {
			t.Errorf("config.SCRAMDrivers names %q, which is no driver", name)
		}
	}
}
