package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const liveCheckSecret = "SECRET-MARKER-must-never-show"

// manifest is a release of one ConfigMap, one Deployment at the tag and one
// Secret whose data carries the marker.
func manifest(tag, cm, secretName string) string {
	return `---
# Source: yarilo/templates/cm.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: yarilo-config
data:
  key: "` + cm + `"
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: yarilo-auth
  labels:
    name: not-the-name
spec:
  template:
    spec:
      containers:
        - name: auth
          image: ghcr.io/yarilomail/yarilo:` + tag + `
---
apiVersion: v1
kind: Secret
metadata:
  name: ` + secretName + `
data:
  tls.key: ` + liveCheckSecret + `-` + secretName + `

`
}

// runLiveCheck runs live-check.sh against a helm that answers get manifest
// with live and template with want.
func runLiveCheck(t *testing.T, live, want string) (string, int) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "live"), []byte(live), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "want"), []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	helm := "#!/bin/sh\ncase \" $* \" in *\" get manifest \"*) cat " + dir + "/live ;; *\" template \"*) cat " + dir + "/want ;; *) exit 9 ;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "helm"), []byte(helm), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bash", "live-check.sh", "2.4.9-dev.1", "chart")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "NS=ns", "TMPDIR="+dir)
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("live-check: %v\n%s", err, out)
		}
		code = ee.ExitCode()
	}
	// Nothing the script left behind, and nothing it printed, holds a
	// Secret's data.
	if strings.Contains(string(out), liveCheckSecret) {
		t.Fatalf("live-check printed a Secret's data:\n%s", out)
	}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || p == filepath.Join(dir, "live") || p == filepath.Join(dir, "want") || p == filepath.Join(dir, "helm") {
			return nil
		}
		t.Errorf("live-check left %s behind", p)
		return nil
	})
	return string(out), code
}

// A live release equal to the chart passes, though helm's comments and blank
// lines differ and the Secrets' generated data differs.
func TestTheLiveCheckPassesAnEqualRelease(t *testing.T) {
	live := strings.ReplaceAll(manifest("2.4.9-dev.1", "a", "yarilo-tls"), "# Source: yarilo/templates/cm.yaml\n", "")
	want := strings.ReplaceAll(manifest("2.4.9-dev.1", "a", "yarilo-tls"), liveCheckSecret, liveCheckSecret+"-regenerated")
	out, code := runLiveCheck(t, live, want)
	if code != 0 || !strings.Contains(out, "2 objects and 1 Secret names match") {
		t.Fatalf("an equal release: exit %d\n%s", code, out)
	}
}

// Each kind of difference is named by kind and name alone.
func TestTheLiveCheckNamesWhatDiffers(t *testing.T) {
	for _, c := range []struct{ what, live, want, line string }{
		{"another image", manifest("2.4.9-dev.2", "a", "yarilo-tls"), manifest("2.4.9-dev.1", "a", "yarilo-tls"), "differs: Deployment/yarilo-auth"},
		{"another value", manifest("2.4.9-dev.1", "b", "yarilo-tls"), manifest("2.4.9-dev.1", "a", "yarilo-tls"), "differs: ConfigMap/yarilo-config"},
		{"a Secret only live", manifest("2.4.9-dev.1", "a", "yarilo-old"), manifest("2.4.9-dev.1", "a", "yarilo-tls"), "only live: Secret/yarilo-old"},
	} {
		t.Run(c.what, func(t *testing.T) {
			out, code := runLiveCheck(t, c.live, c.want)
			if code != 1 || !strings.Contains(out, c.line) {
				t.Fatalf("exit %d, want 1 with %q:\n%s", code, c.line, out)
			}
		})
	}
}
