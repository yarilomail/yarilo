package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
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

// podsHere runs a command of a pod here, its /tmp in FAKE_TMP; the input of
// the one that names FAKE_CUT ends after 10 bytes and the answer stays 0.
const podsHere = `#!/usr/bin/env bash
case "$*" in *"get pods"*) printf 'b-0 b-1'; exit ;; esac
while [ "$1" != -- ]; do shift; done; shift
a=(); for x in "$@"; do a+=("${x//\/tmp\//$FAKE_TMP/}"); done
case "$*" in "sh -c"*"${FAKE_CUT:-none}"*) head -c 10 | "${a[@]}" ;; *) "${a[@]}" ;; esac
`

const fakeStorecheck = `#!/usr/bin/env bash
case "$1" in
  scan) echo '{"user":"u1@d.test","folder":"INBOX"}'; echo scanned; exit "${FAKE_SCAN:-0}" ;;
  compare) echo compared; exit "${FAKE_COMPARE:-0}" ;;
  read) echo read; exit "${FAKE_READ:-0}" ;;
esac
`

// A check that could not run must not look like one that found faults: a
// session goes on after faults.
func TestAStoreCheckSaysWhetherItRan(t *testing.T) {
	for name, tc := range map[string]struct {
		env  string
		code int
		last string
	}{
		"clean":                 {"", 0, "store-check: ok"},
		"a fault in a scan":     {"FAKE_SCAN=1", 1, "store-check: FAULTS"},
		"a fault between two":   {"FAKE_COMPARE=1", 1, "store-check: FAULTS"},
		"a fault in the read":   {"FAKE_READ=1", 1, "store-check: FAULTS"},
		"a read that broke":     {"FAKE_READ=2", 2, "store-check: NOT COMPLETE"},
		"a scan that broke":     {"FAKE_SCAN=2", 2, "store-check: NOT COMPLETE"},
		"a list that was cut":   {"FAKE_CUT=storecheck-list", 2, "bytes of"},
		"a binary that was cut": {"FAKE_CUT=storecheck", 2, "bytes of"},
	} {
		dir := t.TempDir()
		for f, body := range map[string]string{"kubectl": podsHere, "storecheck": fakeStorecheck} {
			if err := os.WriteFile(dir+"/"+f, []byte(body), 0o700); err != nil { //nolint:gosec // a command must be executable
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(dir+"/tmp", 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "bash", "store-check.sh", dir+"/out")
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FAKE_TMP="+dir+"/tmp", "YARILO_PASSWORD=x", "STORECHECK="+dir+"/storecheck", tc.env)
		out, _ := cmd.CombinedOutput()
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if got := cmd.ProcessState.ExitCode(); got != tc.code || !strings.Contains(lines[len(lines)-1], tc.last) {
			t.Errorf("%s: exit %d, want %d and %q\n%s", name, got, tc.code, tc.last, out)
		}
	}
}

// kubectl exec ends a bare "cat > file" before all of its input is written and
// answers 0: 30 of 30 copies came short on the stand.
func TestNoCopyIntoAPodGoesUncounted(t *testing.T) {
	bare := regexp.MustCompile(`sh -c ("cat > [^"&;|]*"|'cat > [^'&;|]*')`)
	if !bare.MatchString(`exec -i p -- sh -c 'cat > /tmp/x'`) || bare.MatchString(`sh -c 'cat > /tmp/x && wc -c < /tmp/x'`) {
		t.Fatal("the pattern does not tell the two forms apart")
	}
	files, err := filepath.Glob("../*/*.sh")
	if err != nil || len(files) == 0 {
		t.Fatalf("no scripts: %v", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f) //nolint:gosec // the scripts of this repository
		if err != nil {
			t.Fatal(err)
		}
		if m := bare.Find(b); m != nil {
			t.Errorf("%s: %s", f, m)
		}
	}
}

func TestOnlyTheAccountsOfTheLoadAreCopied(t *testing.T) {
	b, err := os.ReadFile("nfs-accounts.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`REGEXP '([^']+)'`).FindSubmatch(b)
	if m == nil {
		t.Fatal("no pattern")
	}
	re := regexp.MustCompile(string(m[1]))
	for n := range 400 {
		if got, want := re.MatchString("u"+strconv.Itoa(n)+"@d00001.test"), n >= 1 && n <= 150; got != want {
			t.Errorf("u%d: %v, want %v", n, got, want)
		}
	}
}
