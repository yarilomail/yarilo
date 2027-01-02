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
  *" get pods "*) echo yarilo-backend-0 ;;
  *" get pod "*) echo "yarilo-imap yarilo-fts" ;;
  *" exec "*)
    while [ "$1" != -c ]; do shift; done
    export CTR=$2; shift 3
    [ "$CTR" = "$BROKEN" ] && { echo "container is gone" >&2; exit 1; }
    exec "$@" ;;
esac
`
	for _, tc := range []struct {
		name, broken string
		code         int
		want         string
	}{
		{"both watched", "", 0, "2 containers, 1 times one held"},
		{"one not watched", "yarilo-fts", 2, "yarilo-backend-0.yarilo-fts was not watched to the end: container is gone"},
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
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "BROKEN="+tc.broken, "NFS_HOLDERS_EVERY=0.1")
			b, _ := cmd.CombinedOutput()
			if got := cmd.ProcessState.ExitCode(); got != tc.code || !strings.Contains(string(b), tc.want) {
				t.Errorf("exit %d, want %d with %q:\n%s", got, tc.code, tc.want, b)
			}
			lines := strings.Split(strings.TrimSpace(read(t, out)), "\n")
			if len(lines) != 1 || !strings.HasSuffix(strings.TrimSpace(lines[0]), "Z yarilo-backend-0 yarilo-imap /var/mail/nfs/d.test/u1@d.test/index/.nfs000a") {
				t.Errorf("holders: %q", lines)
			}
		})
	}
}
