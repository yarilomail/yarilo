package stand

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// svc_addr reads a client Service's address from the load balancer status, and
// from externalIPs when the load balancer does not serve it; a Service with
// neither leaves it empty, and the rows that need it fail naming the Service.
func TestServiceAddressFromStatusOrExternalIPs(t *testing.T) {
	raw, err := os.ReadFile("accept.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	fn := regexp.MustCompile(`(?ms)^svc_addr\(\) \{.*?^\}`).FindString(src)
	if fn == "" {
		t.Fatal("accept.sh has no svc_addr")
	}
	for _, tc := range []struct {
		name, kube, want string
	}{
		{"load balancer", `printf '10.50.80.29|'`, "10.50.80.29"},
		{"externalIPs", `printf '|10.50.80.29'`, "10.50.80.29"},
		{"both, the load balancer first", `printf '10.50.80.29|10.50.80.31'`, "10.50.80.29"},
		{"neither", `printf '|'`, ""},
		{"no such Service", `return 1`, ""},
	} {
		script := "kube() { " + tc.kube + "; }\n" + fn + "\nprintf '[%s]' \"$(svc_addr yarilo-jmap-login)\""
		out, err := exec.CommandContext(t.Context(), "bash", "-c", "set -Eeuo pipefail\n"+script).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", tc.name, err, out)
		}
		if got := string(out); got != "["+tc.want+"]" {
			t.Errorf("%s: %s, want [%s]", tc.name, got, tc.want)
		}
	}
	for _, line := range []string{
		`SUBMISSION_IP=$(svc_addr yarilo-submission-login)`,
		`JMAP_IP=$(svc_addr yarilo-jmap-login)`,
		`submission '$SUBMISSION_IP' (yarilo-submission-login), jmap '$JMAP_IP' (yarilo-jmap-login)`,
		`JMAP address '$JMAP_IP' of yarilo-jmap-login not read`,
	} {
		if !strings.Contains(src, line) {
			t.Errorf("accept.sh lacks %q", line)
		}
	}
}
