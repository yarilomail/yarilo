package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stubKubectl records every call and answers get pods as POD_SECRETS says:
// "fail" exits 1, anything else is printed as the pods' Secrets.
const stubKubectl = `#!/usr/bin/env bash
echo "$*" >> "$STUB_DIR/calls"
case "$*" in
  *"get pods"*)
    [ "$POD_SECRETS" = fail ] && { echo "the server is unreachable" >&2; exit 1; }
    printf '%s\n' "$POD_SECRETS" ;;
esac
exit 0
`

// delete keeps the key unless kubectl says no pod mounts it: a kubectl that
// fails says nothing about the mounts, and a pod that mounts it among others
// is found, whatever the length of the list (docs-internal#391).
func TestTheKeyIsKeptUnlessNoPodIsKnownToMountIt(t *testing.T) {
	for _, c := range []struct {
		name, pods string
	}{
		{"kubectl fails", "fail"},
		{"a pod mounts it", strings.Repeat("other-secret another\n", 5000) + "tls yarilo-mail-crypt-window cfg"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stubKubectl), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "bash", "mailcrypt-keys.sh", "delete")
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "STUB_DIR="+dir, "POD_SECRETS="+c.pods)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "Kept.") {
				t.Fatalf("delete with %s: %v: %s", c.name, err, out)
			}
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			if strings.Contains(string(calls), "delete secret") {
				t.Fatalf("the key was deleted with %s:\n%s", c.name, calls)
			}
		})
	}
}
