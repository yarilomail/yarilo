package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A stale backend is one on an older revision that is not Ready: one on the
// older revision that is Ready is a rollout still going, and one on the new
// revision that is not Ready yet is starting.
func TestStaleBackendsAreTheOldOnesNotReady(t *testing.T) {
	cases := []struct {
		name, want, pods, wantOut string
		wantOK                    bool
	}{
		{"all current", "rev-new", "yarilo-backend-0 rev-new True\nyarilo-backend-1 rev-new True", "", true},
		{"old and crashing", "rev-new", "yarilo-backend-0 rev-new True\nyarilo-backend-1 rev-old False", "yarilo-backend-1 rev-old rev-new", true},
		{"old and pending", "rev-new", "yarilo-backend-0 rev-new True\nyarilo-backend-1 rev-old", "yarilo-backend-1 rev-old rev-new", true},
		{"old and Ready", "rev-new", "yarilo-backend-0 rev-old True\nyarilo-backend-1 rev-new True", "", true},
		{"new and starting", "rev-new", "yarilo-backend-0 rev-new True\nyarilo-backend-1 rev-new False", "", true},
		{"no update revision", "", "yarilo-backend-0 rev-old False", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			script := `kube() { case "$*" in *updateRevision*) printf '%s' "$1" ;; *controller-revision-hash*) printf '%s\n' "$2" ;; esac; }
. ./deploy.sh; stand_stale_backends`
			script = strings.Replace(script, `"$1"`, `"$WANT"`, 1)
			script = strings.Replace(script, `"$2"`, `"$PODS"`, 1)
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "WANT="+c.want, "PODS="+c.pods)
			out, err := cmd.Output()
			if (err == nil) != c.wantOK {
				t.Fatalf("exit %v, want ok=%v (%q)", err, c.wantOK, out)
			}
			if got := strings.TrimSpace(string(out)); c.wantOK && got != c.wantOut {
				t.Errorf("stale = %q, want %q", got, c.wantOut)
			}
		})
	}
}

// helm's wait fails over a stale pod; the step deletes it, waits for the
// replacement, writes the line and passes. With helm failing and nothing stale
// it fails, and a pod still stale after the delete fails it too.
func TestTheRolloutStepReplacesAStalePod(t *testing.T) {
	cases := []struct {
		name       string
		helmFails  bool
		stale      bool
		staysStale bool
		wantOK     bool
	}{
		{"helm fails over a stale pod", true, true, false, true},
		{"helm fails with nothing stale", true, false, false, false},
		{"the pod stays stale", true, true, true, false},
		{"all settled", false, false, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bin, calls := fakeTools(t, "deployed")
			if c.helmFails {
				raw, _ := os.ReadFile(filepath.Join(bin, "helm"))
				body := strings.Replace(string(raw), "case \"$*\" in", "case \"$*\" in\n  *\" upgrade \"*) exit 1 ;;", 1)
				if err := os.WriteFile(filepath.Join(bin, "helm"), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if c.stale {
				if err := os.WriteFile(filepath.Join(bin, "pods"), []byte("yarilo-backend-0 rev-new True\nyarilo-backend-1 rev-old False\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if c.staysStale {
				raw, _ := os.ReadFile(filepath.Join(bin, "kubectl"))
				body := strings.Replace(string(raw), `rm -f "$(dirname "$0")/pods"`, `:`, 1)
				if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			out := t.TempDir()
			script := `set -u; NS=sb; KCFG=k; kube() { kubectl -n "$NS" "$@"; }; . ./deploy.sh; stand_deploy "$1" t1 /charts/x/helm -f v.yaml`
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script, "deploy", out)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "STAND_BAND=00:00-00:00", "STAND_ROUND_MINUTES=0")
			got, err := cmd.CombinedOutput()
			if (err == nil) != c.wantOK {
				t.Fatalf("exit %v, want ok=%v:\n%s", err, c.wantOK, got)
			}
			raw, _ := os.ReadFile(calls)
			deleted := strings.Contains(string(raw), "delete pod yarilo-backend-1")
			line := strings.Contains(string(got), "-- replaced yarilo-backend-1: the rollout left it on revision rev-old and not Ready, the StatefulSet is at rev-new")
			if deleted != c.stale || line != c.stale {
				t.Errorf("deleted=%v line=%v, want both %v:\n%s", deleted, line, c.stale, got)
			}
			if c.stale && !c.staysStale && !strings.Contains(string(raw), "wait --for=condition=Available deployment --all") {
				t.Errorf("no wait for the Deployments after the replacement:\n%s", raw)
			}
		})
	}
}
