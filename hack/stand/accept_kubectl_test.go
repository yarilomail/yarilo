package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Without kubectl in PATH accept.sh stops at once with exit 2 and a line that
// names kubectl, before it reads the password from a Secret.
func TestAcceptStopsWithoutKubectl(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		kubectl  bool
		wantLine bool
	}{
		{"no kubectl", false, true},
		{"kubectl in PATH", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			if tc.kubectl {
				if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), bash, "accept.sh", "tag", t.TempDir())
			cmd.Env = []string{"PATH=" + bin, "HOME=" + t.TempDir()}
			out, err := cmd.CombinedOutput()
			code := 0
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			line := strings.Contains(string(out), "accept: kubectl is not in PATH")
			if line != tc.wantLine || (tc.wantLine && code != 2) {
				t.Errorf("exit %d, kubectl line %v (want %v): %s", code, line, tc.wantLine, out)
			}
			if tc.wantLine && strings.Contains(string(out), "password") {
				t.Errorf("the run reached the password read: %s", out)
			}
		})
	}
}
