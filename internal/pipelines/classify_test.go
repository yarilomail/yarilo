package pipelines

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The gate's own classify, read out of gate.yml and run on lists of changed
// files: the stand scripts' job runs whenever they change, beside code too,
// as only it builds hack/stand/schedwait, a module of its own.
func TestTheStandScriptsJobRunsWheneverTheyChange(t *testing.T) {
	gate := readWorkflow(t, "gate.yml")
	fn := regexp.MustCompile(`(?ms)^( +)is_code\(\) .*?^ +classify\(\) \{\n.*?^ +\}\n`).FindString(gate)
	if fn == "" {
		t.Fatal("cannot find is_code … classify in gate.yml's changes job")
	}
	for _, r := range []struct {
		name    string
		changed []string
		want    string
	}{
		{"code beside schedwait", []string{"internal/pop3/session.go", "hack/stand/schedwait/main.go"}, "code=true tooling=true image=true"},
		{"code beside a stand script", []string{"internal/pop3/session.go", "hack/stand/session.sh"}, "code=true tooling=true image=true"},
		{"code alone", []string{"internal/pop3/session.go"}, "code=true tooling=false image=true"},
		{"stand scripts alone", []string{"hack/stand/schedwait/main.go"}, "code=false tooling=true image=false"},
		{"docs alone", []string{"README.md"}, "code=false tooling=false image=false"},
	} {
		t.Run(r.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			cmd := exec.CommandContext(t.Context(), "bash", "-c", fn+`classify "$CHANGED"`)
			cmd.Env = append(os.Environ(), "GITHUB_OUTPUT="+out, "CHANGED="+strings.Join(r.changed, "\n"))
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("classify: %v: %s", err, b)
			}
			b, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(strings.Fields(string(b)), " "); got != r.want {
				t.Errorf("%v: %s, want %s", r.changed, got, r.want)
			}
		})
	}
}
