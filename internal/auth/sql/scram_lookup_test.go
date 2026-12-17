package sql_test

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	_ "modernc.org/sqlite"

	authsql "github.com/yarilomail/yarilo/v2/internal/auth/sql"
)

// scramPassdb holds one user per case: a SHA-256 verifier, a SHA-1 one, a
// disabled account with a verifier, a plain password and an empty one.
func scramPassdb(t *testing.T) (*authsql.Passdb, *sasl.ScramCredentials, *sasl.ScramCredentials) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "scram.db")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	c256, err := sasl.GenerateScramSha256Credentials("pw", sasl.MinScramIterations)
	if err != nil {
		t.Fatal(err)
	}
	c1, err := sasl.GenerateScramSha1Credentials("pw", sasl.MinScramIterations)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE users (username TEXT PRIMARY KEY, password TEXT, enabled INTEGER)`,
		`INSERT INTO users VALUES ('s256', '{SCRAM-SHA-256}` + sasl.EncodeScramCredentials(c256) + `', 1)`,
		`INSERT INTO users VALUES ('s1', '{SCRAM-SHA-1}` + sasl.EncodeScramCredentials(c1) + `', 1)`,
		`INSERT INTO users VALUES ('off', '{SCRAM-SHA-256}` + sasl.EncodeScramCredentials(c256) + `', 0)`,
		`INSERT INTO users VALUES ('plain', '{PLAIN}pw', 1)`,
		`INSERT INTO users VALUES ('empty', '', 1)`,
		`INSERT INTO users VALUES ('broken', '{SCRAM-SHA-256}not-a-verifier', 1)`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close() //nolint:errcheck
	p, err := authsql.New(authsql.Config{LookupTimeout: 3 * time.Second,
		Driver: "sqlite", DSN: dsn, SkipSchema: true,
		PasswordQuery: `SELECT password, enabled FROM users WHERE username = %u`,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() }) //nolint:errcheck
	return p, c256, c1
}

// Each SCRAM lookup returns the verifier stored under its own scheme and
// nothing for another scheme, a disabled or unknown user, a plain or empty
// password, or a verifier that does not decode.
func TestSCRAMLookupsReturnOnlyTheirOwnVerifier(t *testing.T) {
	p, c256, c1 := scramPassdb(t)
	type lookup func(string) (*sasl.ScramCredentials, error)
	for _, tc := range []struct {
		name string
		fn   lookup
		user string
		want *sasl.ScramCredentials
	}{
		{"sha256 finds its verifier", p.LookupSCRAMSha256, "s256", c256},
		{"sha1 finds its verifier", p.LookupSCRAMSha1, "s1", c1},
		{"sha256 ignores a sha1 verifier", p.LookupSCRAMSha256, "s1", nil},
		{"sha1 ignores a sha256 verifier", p.LookupSCRAMSha1, "s256", nil},
		{"disabled", p.LookupSCRAMSha256, "off", nil},
		{"unknown", p.LookupSCRAMSha256, "nobody", nil},
		{"plain password", p.LookupSCRAMSha256, "plain", nil},
		{"empty password", p.LookupSCRAMSha256, "empty", nil},
		{"undecodable verifier", p.LookupSCRAMSha256, "broken", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.fn(tc.user)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.want == nil && got != nil:
				t.Errorf("got a verifier, want none")
			case tc.want != nil && (got == nil || sasl.EncodeScramCredentials(got) != sasl.EncodeScramCredentials(tc.want)):
				t.Errorf("got %v, want the stored verifier", got)
			}
		})
	}
}

// LookupCredentials answers whether the password query finds the user, with
// no password check; the driver name labels the passdb's metrics.
func TestLookupCredentialsAndDriverName(t *testing.T) {
	p, _, _ := scramPassdb(t)
	for user, want := range map[string]bool{"plain": true, "off": true, "nobody": false} {
		got, err := p.LookupCredentials(user)
		if err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", user, got, err, want)
		}
	}
	if d := p.DriverName(); d != "sqlite" {
		t.Errorf("DriverName %q, want sqlite", d)
	}
}
