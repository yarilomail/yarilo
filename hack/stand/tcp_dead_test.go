package stand

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The kernel measurement runs with the two capabilities iptables needs, never
// privileged, on the project's alpine tag, with only the static binary
// mounted read-only; its DROP rules name the loopback interface.
func TestTheKernelMeasurementStaysInItsContainer(t *testing.T) {
	script, err := os.ReadFile("tcp-dead.sh")
	if err != nil {
		t.Fatal(err)
	}
	dockerfile, err := os.ReadFile("../../docker/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	tool, err := os.ReadFile("tcpdead/main.go")
	if err != nil {
		t.Fatal(err)
	}
	alpine := regexp.MustCompile(`alpine:[0-9]+\.[0-9]+`).FindString(string(dockerfile))
	if alpine == "" {
		t.Fatal("docker/Dockerfile names no alpine tag")
	}
	src := string(script)
	for _, want := range []string{
		`TCPDEAD_IMAGE="${TCPDEAD_IMAGE:-` + alpine + `}"`,
		`docker run --rm --cap-add=NET_ADMIN --cap-add=NET_RAW \`,
		`-v "$OUT/tcpdead:/tcpdead:ro" "$TCPDEAD_IMAGE"`,
		`(cd "$REPO" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$OUT/tcpdead" ./hack/stand/tcpdead)`,
		`TCPDEAD_CHECK_TIMEOUT="${TCPDEAD_CHECK_TIMEOUT:-2s}"`,
		`TCPDEAD_RUN_LIMIT="${TCPDEAD_RUN_LIMIT:-240s}"`,
		`TCPDEAD_TOTAL_LIMIT="${TCPDEAD_TOTAL_LIMIT:-300s}"`,
		`-run-limit=$TCPDEAD_RUN_LIMIT -total-limit=$TCPDEAD_TOTAL_LIMIT -check-timeout=$TCPDEAD_CHECK_TIMEOUT`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("tcp-dead.sh lacks %q", want)
		}
	}
	for _, bad := range []string{"--privileged", ":latest", "--network host", "--net=host"} {
		if strings.Contains(src, bad) {
			t.Errorf("tcp-dead.sh has %q", bad)
		}
	}
	if got := strings.Count(string(tool), `"iptables"`); got != 1 {
		t.Errorf("tcpdead runs iptables in %d places, want 1", got)
	}
	if !strings.Contains(string(tool), `exec.CommandContext(ctx, "iptables", "-A", "INPUT", "-i", "lo", "-p", "tcp", dir, p, "-j", "DROP")`) {
		t.Error("tcpdead's DROP rule does not name lo")
	}
}
