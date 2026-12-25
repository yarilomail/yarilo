package guard

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// standDB reads the documents of helm_values/mysql-sandbox.yaml.
func standDB(t *testing.T) []map[string]any {
	t.Helper()
	f, err := os.Open("../../helm_values/mysql-sandbox.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var docs []map[string]any
	dec := yaml.NewDecoder(f)
	for {
		var d map[string]any
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return docs
		} else if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, d)
	}
}

func standDBKind(t *testing.T, kind string) map[string]any {
	t.Helper()
	for _, d := range standDB(t) {
		if d["kind"] == kind {
			return d
		}
	}
	t.Fatalf("mysql-sandbox.yaml has no %s", kind)
	return nil
}

// The MySQL pod reads the policyd password from db/policyd-db-user as an
// optional env, so it starts as before when the Secret is not there.
func TestTheMySQLPodStartsWithoutThePolicydSecret(t *testing.T) {
	sts := standDBKind(t, "StatefulSet")
	spec := sts["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	c := spec["containers"].([]any)[0].(map[string]any)
	var found bool
	for _, e := range c["env"].([]any) {
		e := e.(map[string]any)
		if e["name"] != "POLICYD_DB_PASSWORD" {
			continue
		}
		found = true
		ref := e["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)
		if ref["name"] != "policyd-db-user" || ref["key"] != "password" || ref["optional"] != true {
			t.Errorf("POLICYD_DB_PASSWORD from %v, want policyd-db-user/password, optional", ref)
		}
	}
	if !found {
		t.Error("the MySQL container has no POLICYD_DB_PASSWORD")
	}
	from := c["envFrom"].([]any)
	if len(from) != 1 || from[0].(map[string]any)["secretRef"].(map[string]any)["name"] != "mysql" {
		t.Errorf("envFrom = %v, want only the mysql Secret", from)
	}
}

// fakeMySQL records each call's arguments, the option file it is given and
// its stdin, and answers the two queries the script reads.
const fakeMySQL = `#!/bin/bash
printf '%s\n' "$*" >> "$FAKE/argv"
for a in "$@"; do case "$a" in --defaults-extra-file=*) cat "${a#*=}" >> "$FAKE/optfile" ;; esac; done
sql=$(cat)
printf '%s\n' "$sql" >> "$FAKE/stdin"
case "$sql" in
  *information_schema*) echo "${HAS:-0}" ;;
  *"SHOW GRANTS"*) printf '%s\n' "$GRANTS" ;;
esac
`

const goodGrants = "GRANT USAGE ON *.* TO `policyd`@`%`\n" +
	"GRANT SELECT ON `yarilo`.`mailbox` TO `policyd`@`%`\n" +
	"GRANT SELECT ON `yarilo`.`policyd_limits` TO `policyd`@`%`\n" +
	"GRANT SELECT ON `yarilo`.`alias` TO `policyd`@`%`"

// 02-policyd.sh: sourced without the Secret it skips the user and lets the
// entrypoint go on; run by hand without it, it stops and names the Secret.
// With it, the password goes to mysql on stdin only, the root password in the
// option file only, and the output shows the grants and no password.
func TestThePolicydScriptOfTheStandDatabase(t *testing.T) {
	cm := standDBKind(t, "ConfigMap")
	script, _ := cm["data"].(map[string]any)["02-policyd.sh"].(string)
	if script == "" {
		t.Fatal("the mysql-init ConfigMap has no 02-policyd.sh")
	}
	const rootPW, userPW = "root-pw-9f3", `pol'pw\7`
	cases := []struct {
		name, run, password, grants, has string
		wantOK                           bool
		wantOut, wantErr                 string
		wantUser, wantAlter              bool
	}{
		{"sourced without the Secret", `. "$1"; echo entrypoint-goes-on`, "", "", "0", true, "entrypoint-goes-on", "Secret db/policyd-db-user (key password) is missing", false, true},
		{"run without the Secret", `bash "$1"`, "", "", "1", false, "", "Secret db/policyd-db-user (key password) is missing", false, false},
		{"run with the Secret", `bash "$1"`, userPW, goodGrants, "1", true, "GRANT SELECT ON `yarilo`.`policyd_limits` TO `policyd`@`%`", "", true, false},
		{"other grants", `bash "$1"`, userPW, goodGrants + "\nGRANT INSERT ON `yarilo`.`mailbox` TO `policyd`@`%`", "1", false, "", "not SELECT on alias, mailbox and policyd_limits only", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			fake := filepath.Join(dir, "fake")
			for _, d := range []string{bin, fake} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(bin, "mysql"), []byte(fakeMySQL), 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "02-policyd.sh")
			if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "bash", "-c", "set -eo pipefail; "+c.run, "run", path)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE="+fake,
				"MYSQL_ROOT_PASSWORD="+rootPW, "POLICYD_DB_PASSWORD="+c.password, "GRANTS="+c.grants, "HAS="+c.has)
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if (err == nil) != c.wantOK {
				t.Fatalf("exit %v, want ok=%v\nstdout: %s\nstderr: %s", err, c.wantOK, stdout.String(), stderr.String())
			}
			if !strings.Contains(stdout.String(), c.wantOut) || !strings.Contains(stderr.String(), c.wantErr) {
				t.Errorf("stdout %q, stderr %q; want %q and %q", stdout.String(), stderr.String(), c.wantOut, c.wantErr)
			}
			read := func(name string) string { b, _ := os.ReadFile(filepath.Join(fake, name)); return string(b) }
			argv, opt, stdin := read("argv"), read("optfile"), read("stdin")
			for _, pw := range []string{rootPW, userPW} {
				if strings.Contains(argv, pw) || strings.Contains(stdout.String()+stderr.String(), pw) {
					t.Errorf("a password is in an argument or the output:\nargv: %s\nout: %s%s", argv, stdout.String(), stderr.String())
				}
			}
			if !strings.Contains(opt, `password="`+rootPW+`"`) {
				t.Errorf("option file %q, want the root password", opt)
			}
			if got := strings.Contains(stdin, `IDENTIFIED BY 'pol''pw\\7'`); got != c.wantUser {
				t.Errorf("user SQL on stdin = %v, want %v:\n%s", got, c.wantUser, stdin)
			}
			for _, alter := range []string{
				"ALTER TABLE mailbox ADD COLUMN limits_enabled",
				"ALTER TABLE mailbox ADD COLUMN imap_enabled TINYINT(1) NOT NULL DEFAULT 1",
				"ALTER TABLE mailbox ADD COLUMN pop3_enabled TINYINT(1) NOT NULL DEFAULT 1",
				"ALTER TABLE mailbox ADD COLUMN sieve_enabled TINYINT(1) NOT NULL DEFAULT 1",
				"ALTER TABLE mailbox ADD COLUMN submission_enabled TINYINT(1) NOT NULL DEFAULT 1",
				"ALTER TABLE mailbox ADD COLUMN smtp_enabled TINYINT(1) NOT NULL DEFAULT 1",
				"ALTER TABLE mailbox ADD COLUMN jmap_enabled TINYINT(1) NOT NULL DEFAULT 1",
				"ALTER TABLE mailbox ADD COLUMN lmtp_enabled TINYINT(1) NOT NULL DEFAULT 1",
				"ALTER TABLE policyd_limits ADD COLUMN send_blocked",
			} {
				if got := strings.Contains(stdin, alter); got != c.wantAlter {
					t.Errorf("%s = %v, want %v", alter, got, c.wantAlter)
				}
			}
			// disabled_services was the stand's first form of the rule; a database that has it loses it.
			if got := strings.Contains(stdin, "ALTER TABLE mailbox DROP COLUMN disabled_services;"); got != (c.has == "1") {
				t.Errorf("disabled_services dropped = %v, want %v", got, c.has == "1")
			}
			if !strings.Contains(stdin, "CREATE TABLE IF NOT EXISTS policyd_limits") {
				t.Errorf("no policyd_limits table on stdin:\n%s", stdin)
			}
			// The catch-all of d00001.test takes the mail of a mailbox with no row to itself.
			for _, row := range []string{
				"policyd_limits (name, send_limit, receive_limit) VALUES ('u40@d00001.test', NULL, 3)",
				"alias (address, goto, domain, active) VALUES ('limit40@d00001.test', 'u40@d00001.test', 'd00001.test', 1)",
				"alias (address, goto, domain, active) VALUES ('u40@d00001.test', 'u40@d00001.test', 'd00001.test', 1)",
				"policyd_limits (name, send_limit, receive_limit) VALUES ('u41@d00001.test', 3, NULL)",
				"policyd_limits (name, send_limit, receive_limit) VALUES ('u42@d00001.test', NULL, 100)",
				"alias (address, goto, domain, active) VALUES ('limit42@d00001.test', 'u42@d00001.test', 'd00001.test', 1)",
				"alias (address, goto, domain, active) VALUES ('u42@d00001.test', 'u42@d00001.test', 'd00001.test', 1)",
				"policyd_limits (name, send_limit, receive_limit, send_blocked) VALUES ('u43@d00001.test', NULL, NULL, 1)",
			} {
				if !strings.Contains(stdin, "INSERT IGNORE INTO "+row+";") {
					t.Errorf("no row %s on stdin:\n%s", row, stdin)
				}
			}
		})
	}
}
