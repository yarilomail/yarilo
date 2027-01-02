package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The watch names the container and the file, and a container it could not
// watch to the end makes the run fail: no line from it is no answer (#3152).
func TestTheHoldersOfNFSFilesAreNamed(t *testing.T) {
	// ls answers for /proc: the imap container holds a deleted index file.
	const ls = `#!/usr/bin/env bash
case "$CTR" in
  yarilo-imap) echo 'lr-x 1 y y 64 Jan 2 17:00 7 -> /var/mail/nfs/d.test/u1@d.test/index/.nfs000a'
               echo 'lr-x 1 y y 64 Jan 2 17:00 8 -> /var/mail/nfs/d.test/u1@d.test/index/yarilo.index' ;;
esac
`
	const kubectl = `#!/usr/bin/env bash
case " $* " in
  *" get pods "*) printf '%s\n' "$PODS" ;;
  *" get pod yarilo-api "*) echo yarilo-backend-api ;;
  *" get pod yarilo-backend-0 "*) echo "yarilo-imap yarilo-fts" ;;
  *" get pod "*) echo not-asked-for ;;
  *" exec "*)
    while [ "$1" != -c ]; do shift; done
    export CTR=$2; shift 3
    [ "$CTR" = "$BROKEN" ] && { echo "container is gone" >&2; exit 1; }
    exec "$@" ;;
esac
`
	const pods = "yarilo-backend-0  yarilo-mail yarilo-mail-nfs \nyarilo-director-0 \nyarilo-api yarilo-mail-nfs"
	for _, tc := range []struct {
		name, pods, broken string
		code               int
		want               string
		holders            int
	}{
		{"every pod with the mount", pods, "", 0, "watched yarilo-backend-0.yarilo-imap yarilo-backend-0.yarilo-fts yarilo-api.yarilo-backend-api\nnfs-holders: 3 containers, 1 times one held", 1},
		{"one not watched", pods, "yarilo-fts", 2, "yarilo-backend-0.yarilo-fts was not watched to the end: container is gone", 1},
		{"no pod with the mount", "yarilo-director-0  yarilo-mail", "", 2, "no running pod mounts yarilo-mail-nfs", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			for name, body := range map[string]string{"kubectl": kubectl, "ls": ls} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			out := filepath.Join(bin, "holders.txt")
			cmd := exec.CommandContext(t.Context(), "bash", "nfs-holders.sh", "1", out)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "BROKEN="+tc.broken, "PODS="+tc.pods, "NFS_HOLDERS_EVERY=0.1")
			b, _ := cmd.CombinedOutput()
			if got := cmd.ProcessState.ExitCode(); got != tc.code || !strings.Contains(string(b), tc.want) {
				t.Errorf("exit %d, want %d with %q:\n%s", got, tc.code, tc.want, b)
			}
			if tc.holders == 0 {
				return
			}
			lines := strings.Split(strings.TrimSpace(read(t, out)), "\n")
			if len(lines) != 1 || !strings.HasSuffix(strings.TrimSpace(lines[0]), "Z yarilo-backend-0 yarilo-imap /var/mail/nfs/d.test/u1@d.test/index/.nfs000a") {
				t.Errorf("holders: %q", lines)
			}
		})
	}
}
