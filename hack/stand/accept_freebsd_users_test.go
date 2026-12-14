package stand

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each component's user is checked against the user its role has in the live
// yarilo.yaml, as yarctl config reads it: one user for all, or a login user of
// its own, both pass; a component under another role's user fails, lmtp-login
// on the delivery user included (bug 301181).
func TestEachComponentRunsAsItsRolesUser(t *testing.T) {
	ps := `0 0 /usr/local/sbin/yarilo-master run
801 801 /usr/local/sbin/yarilo-master log
801 801 /usr/local/libexec/yarilo/yarilo-auth
801 801 /usr/local/libexec/yarilo/yarilo-imap
LOGIN LOGIN /usr/local/libexec/yarilo/yarilo-imap-login
801 801 /usr/local/libexec/yarilo/yarilo-lmtp-login
LOGIN LOGIN /usr/local/libexec/yarilo/yarilo-submission-login (yarilo-submission-l)
`
	for _, r := range []struct {
		name, loginUID, loginUser, want string
	}{
		{"one user", "801", "yarilo", ""},
		{"a login user of its own", "2001", "yarilo-login", ""},
		{"login proxies under the service user", "801", "yarilo-login", "imap-login uid 801/801, master_login_user yarilo-login is 2001\nsubmission-login uid 801/801, master_login_user yarilo-login is 2001"},
		{"the config names a user the host lacks", "801", "nobody-here", "imap-login uid 801/801, master_login_user nobody-here is no user\nsubmission-login uid 801/801, master_login_user nobody-here is no user"},
	} {
		t.Run(r.name, func(t *testing.T) {
			dir := t.TempDir()
			stub := func(name, body string) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			stub("ps", "cat <<'PS'\n"+strings.ReplaceAll(ps, "LOGIN", r.loginUID)+"PS\n")
			stub("id", `case "$2" in yarilo) echo 801 ;; yarilo-login) echo 2001 ;; *) exit 1 ;; esac`+"\n")
			stub("yarctl", `echo "# yarilo dev $3"; case "$5" in master.master_login_user) echo `+r.loginUser+` ;; *) echo yarilo ;; esac`+"\n")
			script := "PATH=" + dir + ":$PATH; YARCTL=" + filepath.Join(dir, "yarctl") + "; CONF=/c.yaml\n" +
				acceptHelpers(t, "role_key", "role_user", "wrong_users") + "\nwrong_users"
			if got := strings.TrimSpace(runAcceptShell(t, script)); got != r.want {
				t.Errorf("wrong_users:\n%s\nwant:\n%s", got, r.want)
			}
		})
	}
}
