package main

import (
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The stand's acceptance pins how many checks one smoketest run passes
// (SMOKE_CHECKS in hack/stand/accept.sh) and which rows it skips by name. A
// row added here without moving the pin turned the run red with nothing
// failed (docs-internal#460). This registers the checks with the stand job's
// own arguments and holds the pin and the skip names to what they give.
// accept-freebsd.sh pins no count: it judges failures and named skips only.
func TestTheAcceptancePinMatchesTheStandJob(t *testing.T) {
	args, env := standJobArgs(t)
	src, err := os.ReadFile(filepath.Join("..", "..", "hack", "stand", "accept.sh"))
	if err != nil {
		t.Fatal(err)
	}
	pin := regexp.MustCompile(`(?m)^SMOKE_CHECKS=(\d+)$`).FindStringSubmatch(string(src))
	names := regexp.MustCompile(`(?ms)^SMOKE_OAUTH2_SKIPS='(.*?)'$`).FindStringSubmatch(string(src))
	if pin == nil || names == nil {
		t.Fatal("accept.sh lost SMOKE_CHECKS or SMOKE_OAUTH2_SKIPS")
	}
	want, _ := strconv.Atoi(pin[1])
	wantSkips := strings.Split(names[1], "\n")
	slices.Sort(wantSkips)

	// The flags are the package's globals: parse them in a child, so this
	// test leaves the others with their defaults.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRegisterWithStandArgs$")
	cmd.Env = append(os.Environ(), "SMOKE_STAND_ARGS="+strings.Join(args, "\x1f"))
	// What the pod's environment carries decides rows too (the director API
	// token, for one): the child gets each variable the job sets.
	for _, name := range env {
		cmd.Env = append(cmd.Env, name+"=x")
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("register in a child: %v\n%s", err, out)
	}
	line := regexp.MustCompile(`(?m)^REGISTERED (.*)$`).FindSubmatch(out)
	if line == nil {
		t.Fatalf("the child printed no count:\n%s", out)
	}
	var got struct {
		Enabled int      `json:"enabled"`
		Skipped []string `json:"skipped"`
	}
	if err := json.Unmarshal(line[1], &got); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got.Skipped)
	if got.Enabled != want {
		t.Errorf("the stand job registers %d enabled checks, accept.sh pins SMOKE_CHECKS=%d: move the pin with the row", got.Enabled, want)
	}
	if !slices.Equal(got.Skipped, wantSkips) {
		t.Errorf("the stand job skips %q, accept.sh expects %q", got.Skipped, wantSkips)
	}
}

// TestRegisterWithStandArgs is the child of the test above: it parses the
// stand job's arguments and prints what register makes of them.
func TestRegisterWithStandArgs(t *testing.T) {
	raw := os.Getenv("SMOKE_STAND_ARGS")
	if raw == "" {
		t.Skip("run by TestTheAcceptancePinMatchesTheStandJob")
	}
	if err := flag.CommandLine.Parse(strings.Split(raw, "\x1f")); err != nil {
		t.Fatal(err)
	}
	var res struct {
		Enabled int      `json:"enabled"`
		Skipped []string `json:"skipped"`
	}
	for _, c := range register() {
		if c.fn != nil {
			res.Enabled++
		} else {
			res.Skipped = append(res.Skipped, c.name)
		}
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("REGISTERED " + string(b) + "\n") //nolint:errcheck
}

// standJobArgs reads the smoketest's arguments from the stand job, with every
// $(VAR) from the pod's environment given a placeholder, and the names of the
// environment variables the job sets.
func standJobArgs(t *testing.T) ([]string, []string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "hack", "smoketest", "job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	item := regexp.MustCompile(`^\s+- (-\S.*)$`)
	podVar := regexp.MustCompile(`\$\([A-Z_]+\)`)
	var args []string
	in := false
	for _, l := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(l)
		switch {
		case trimmed == "args:":
			in = true
			continue
		case !in || strings.HasPrefix(trimmed, "#") || trimmed == "":
			continue
		}
		m := item.FindStringSubmatch(l)
		if m == nil {
			break
		}
		args = append(args, podVar.ReplaceAllString(strings.Trim(m[1], `"`), "x"))
	}
	if len(args) < 20 {
		t.Fatalf("read %d arguments from the stand job; the parse is broken", len(args))
	}
	var env []string
	for _, m := range regexp.MustCompile(`(?m)^\s+- name: ([A-Z][A-Z0-9_]*)$`).FindAllStringSubmatch(string(raw), -1) {
		env = append(env, m[1])
	}
	return args, env
}
