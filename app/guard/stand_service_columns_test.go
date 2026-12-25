package guard

import (
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	_ "modernc.org/sqlite"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	authsql "github.com/yarilomail/yarilo/v2/internal/auth/sql"
)

// standServices are the login services the stand's password query switches,
// by the name %s binds, and the column of each.
var standServices = []struct{ service, column string }{
	{"imap", "imap_enabled"}, {"pop3", "pop3_enabled"}, {"sieve", "sieve_enabled"},
	{"submission", "submission_enabled"}, {"smtp", "smtp_enabled"}, {"jmap", "jmap_enabled"},
}

// standMailboxQueries returns the password and user query of the passdb on
// the mailbox table in values-sandbox.yaml.
func standMailboxQueries(t *testing.T) (password, user string) {
	t.Helper()
	raw, err := os.ReadFile("../../helm_values/values-sandbox.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var walk func(any)
	walk = func(n any) {
		switch v := n.(type) {
		case map[string]any:
			if q, ok := v["password_query"].(string); ok && strings.Contains(q, "FROM mailbox") {
				password, _ = v["password_query"].(string)
				user, _ = v["user_query"].(string)
			}
			for _, c := range v {
				walk(c)
			}
		case []any:
			for _, c := range v {
				walk(c)
			}
		}
	}
	walk(doc)
	if password == "" || user == "" {
		t.Fatal("values-sandbox.yaml has no passdb on the mailbox table")
	}
	return password, user
}

// The stand's password query refuses a login whose service column is 0 and
// lets the others in; run on SQLite, whose CASE is the one MySQL and
// PostgreSQL have.
func TestTheStandPasswordQuerySwitchesEachService(t *testing.T) {
	query, _ := standMailboxQueries(t)
	if strings.Contains(query, "FIND_IN_SET") {
		t.Fatal("the password query uses FIND_IN_SET, which PostgreSQL does not have")
	}
	for _, off := range standServices {
		t.Run(off.column+"=0", func(t *testing.T) {
			dsn := filepath.Join(t.TempDir(), "stand.db")
			db, err := sql.Open("sqlite", dsn)
			if err != nil {
				t.Fatal(err)
			}
			cols := []string{"username TEXT", "password TEXT", "active INTEGER", "allow_nets TEXT", "nologin INTEGER"}
			vals := []string{"'u44@d00001.test'", "'{PLAIN}pw'", "1", "NULL", "0"}
			for _, s := range standServices {
				cols = append(cols, s.column+" INTEGER")
				vals = append(vals, map[bool]string{true: "0", false: "1"}[s.column == off.column])
			}
			for _, q := range []string{
				"CREATE TABLE mailbox (" + strings.Join(cols, ", ") + ")",
				"INSERT INTO mailbox VALUES (" + strings.Join(vals, ", ") + ")",
			} {
				if _, err := db.ExecContext(t.Context(), q); err != nil {
					t.Fatal(err)
				}
			}
			db.Close() //nolint:errcheck
			p, err := authsql.New(authsql.Config{LookupTimeout: 3 * time.Second, Driver: "sqlite", DSN: dsn,
				SkipSchema: true, PasswordQuery: query})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close() //nolint:errcheck
			for _, s := range standServices {
				res, err := p.Authenticate(&protocol.Request{Username: "u44@d00001.test", Password: "pw",
					Service: s.service, Fields: protocol.NewFields()})
				if err != nil {
					t.Fatal(err)
				}
				if got, want := res == protocol.ResultOK, s.column != off.column; got != want {
					t.Errorf("%s with %s=0: ok=%v, want %v", s.service, off.column, got, want)
				}
			}
		})
	}
}

// Every service column a stand query reads is in the mailbox table, and
// delivery is switched by lmtp_enabled in the user query.
func TestTheStandServiceColumnsAreInTheSchema(t *testing.T) {
	password, user := standMailboxQueries(t)
	if !strings.Contains(user, "CASE %s WHEN 'lmtp' THEN lmtp_enabled ELSE 1 END = 1") {
		t.Errorf("the user query does not switch lmtp by lmtp_enabled:\n%s", user)
	}
	raw, err := os.ReadFile("../../helm_values/mysql-sandbox.yaml")
	if err != nil {
		t.Fatal(err)
	}
	table := regexp.MustCompile(`(?s)CREATE TABLE IF NOT EXISTS mailbox \((.*?)\) ENGINE`).FindSubmatch(raw)
	if table == nil {
		t.Fatal("mysql-sandbox.yaml has no mailbox table")
	}
	for _, col := range regexp.MustCompile(`\b[a-z0-9]+_enabled\b`).FindAllString(password+user, -1) {
		if !regexp.MustCompile(`(?m)^\s*` + col + `\s+TINYINT\(1\)\s+NOT NULL DEFAULT 1,`).Match(table[1]) {
			t.Errorf("the stand queries read %s, which the mailbox table lacks (or not NOT NULL DEFAULT 1)", col)
		}
	}
}
