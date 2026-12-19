package sql_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	authsql "github.com/yarilomail/yarilo/v2/internal/auth/sql"
	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// LookupPassdb answers password_query's row: the scheme, never the hash, and
// the extra columns a login gets, a disabled row with its enabled column.
func TestLookupPassdbAnswersTheRow(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "p.db")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE users (username TEXT PRIMARY KEY, password TEXT, enabled INTEGER, proxy TEXT, svc TEXT, quota TEXT)`,
		`INSERT INTO users VALUES ('alice', '$6$salt$hash', 1, 'y', 'imap', '*:storage=1G')`,
		`INSERT INTO users VALUES ('off', '{PLAIN}pw', 0, '', 'imap', '')`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close() //nolint:errcheck
	p, err := authsql.New(authsql.Config{LookupTimeout: 3 * time.Second, Driver: "sqlite", DSN: dsn, SkipSchema: true,
		PasswordQuery: `SELECT password, enabled, proxy, quota AS userdb_quota_rule FROM users WHERE username = %u AND svc = %s`})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() }) //nolint:errcheck

	a, err := p.LookupPassdb("alice", sqlvars.Vars{Service: "imap"})
	if err != nil || a == nil {
		t.Fatalf("alice: %+v %v", a, err)
	}
	if a.Scheme != "SHA512-CRYPT" || a.Fields["proxy"] != "y" || a.Fields["enabled"] != "1" || a.Fields["password"] != "" {
		t.Errorf("alice: %+v", a)
	}
	if _, ok := a.Fields["userdb_quota_rule"]; ok {
		t.Errorf("alice: a userdb_ column in the passdb answer: %+v", a.Fields)
	}
	if a, err := p.LookupPassdb("alice", sqlvars.Vars{Service: "pop3"}); a != nil || err != nil {
		t.Errorf("another service: %+v %v, want the query's own answer, none", a, err)
	}
	if a, err := p.LookupPassdb("off", sqlvars.Vars{Service: "imap"}); err != nil || a == nil || a.Fields["enabled"] != "0" {
		t.Errorf("disabled: %+v %v, want the row with enabled=0", a, err)
	}
	if a, err := p.LookupPassdb("nobody", sqlvars.Vars{Service: "imap"}); a != nil || err != nil {
		t.Errorf("unknown: %+v %v", a, err)
	}
	p.Close() //nolint:errcheck
	if _, err := p.LookupPassdb("alice", sqlvars.Vars{Service: "imap"}); err == nil || errors.Is(err, sql.ErrNoRows) {
		t.Errorf("closed db: %v, want the error", err)
	}
}
