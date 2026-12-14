package stand

import (
	"os/exec"
	"strings"
	"testing"
)

// first_pod takes the first of the listed names, and says on stderr why it
// has none, under the same set -euo pipefail the stand scripts run with.
func TestFirstPod(t *testing.T) {
	for _, c := range []struct {
		name, kube, out, errText string
		ok                       bool
	}{
		{"two pods", `printf 'yarilo-backend-0\nyarilo-backend-1\n'`, "yarilo-backend-0", "", true},
		{"no pod", `true`, "", "no running backend pod", false},
		{"listing failed", `echo refused >&2; return 1`, "", "listing the backend pods failed", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			script := "set -euo pipefail\nkube() { " + c.kube + "; }\n. ./pods.sh\nfirst_pod backend\n"
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if (err == nil) != c.ok {
				t.Fatalf("exit error %v, want ok=%v; stderr %q", err, c.ok, stderr.String())
			}
			if got := strings.TrimSpace(string(out)); got != c.out {
				t.Errorf("stdout %q, want %q", got, c.out)
			}
			if !strings.Contains(stderr.String(), c.errText) {
				t.Errorf("stderr %q, want it to say %q", stderr.String(), c.errText)
			}
		})
	}
}
