package stand

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestTwoBackendsMustBeTwoNFSClients(t *testing.T) {
	fn := acceptFunc(t, "nfs_clients_judge")
	for name, tc := range map[string]struct{ mounts, want string }{
		"two":           {"b-0 0:71 /var/mail/nfs\nb-1 0:72 /var/mail/nfs", "ok"},
		"one client":    {"b-0 0:71 /var/mail/nfs\nb-1 0:71 /var/mail/nfs", "fail superblock 0:71 is in two backends"},
		"twice in one":  {"b-0 0:71 /a\nb-0 0:71 /b\nb-1 0:72 /a", "ok"},
		"one has it":    {"b-0 0:71 /var/mail/nfs", "fail 1 backend has the mount"},
		"third is same": {"b-0 0:71 /a\nb-1 0:72 /a\nb-2 0:71 /a", "fail superblock 0:71"},
	} {
		if got := runAcceptFunc(t, fn, "printf '%s\\n' '"+tc.mounts+"' | nfs_clients_judge"); !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestTheDirectoryOfADomain(t *testing.T) {
	fn := "MDBOX_DOMAIN=d4 MAILDIR_DOMAIN=d5 SDBOX_DOMAIN=d6 ACCEPT_HOME_ROOT=/nfs\n" + acceptFunc(t, "domain_dir")
	for dom, want := range map[string]string{"d4": "/nfs/d4\n", "d5": "/nfs/d5\n", "d6": "/nfs/d6\n", "d1": "/var/mail/vhosts/d1\n", "d": "/var/mail/vhosts/d\n"} {
		if got := runAcceptFunc(t, fn, "domain_dir "+dom); got != want {
			t.Errorf("%s: %q, want %q", dom, got, want)
		}
	}
}

// fakeMysql answers the count query of nfs-accounts.sh and keeps the
// statements it was given.
const fakeMysql = `#!/usr/bin/env bash
case "$*" in *"-e SELECT"*) printf '%s' "$FAKE_COUNT" ;; *) cat >> "$FAKE_SQL" ;; esac
`

func TestTheNFSAccountsTouchNoOtherDomain(t *testing.T) {
	for name, tc := range map[string]struct {
		action, pairs, count string
		ok                   bool
		sql                  []string
	}{
		"add":            {"add", "", "mdbox /var/mail/nfs/ 50", true, []string{"SELECT CONCAT(m.local_part, '@d00006.test')", "'/var/mail/nfs/'"}},
		"too few":        {"add", "", "mdbox /var/mail/nfs/ 49", false, []string{"d00004.test"}},
		"on ext4":        {"add", "", "mdbox /var/mail/vhosts/ 50", false, []string{"d00004.test"}},
		"remove":         {"remove", "", "", true, []string{"DELETE FROM mailbox WHERE domain = 'd00004.test' AND home LIKE '/var/mail/nfs/%'"}},
		"still there":    {"remove", "", "mdbox /var/mail/nfs/ 1", false, []string{"DELETE"}},
		"an ext4 domain": {"remove", "d00001.test:d00002.test", "", false, nil},
		"a strange name": {"remove", "d00001.test:x'y", "", false, nil},
		"another word":   {"drop", "", "", false, nil},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(dir+"/kubectl", []byte(fakeMysql), 0o700); err != nil { //nolint:gosec // a command must be executable
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "bash", "nfs-accounts.sh", tc.action)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FAKE_SQL="+dir+"/sql", "FAKE_COUNT="+tc.count)
		if tc.pairs != "" {
			cmd.Env = append(cmd.Env, "NFS_DOMAINS="+tc.pairs)
		}
		out, err := cmd.CombinedOutput()
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
		sql, _ := os.ReadFile(dir + "/sql")
		if tc.sql == nil && len(sql) > 0 {
			t.Errorf("%s: statements were sent:\n%s", name, sql)
		}
		for _, want := range tc.sql {
			if !strings.Contains(string(sql), want) {
				t.Errorf("%s: no %q in\n%s", name, want, sql)
			}
		}
	}
}
