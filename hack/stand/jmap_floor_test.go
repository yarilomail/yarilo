package stand

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

func acceptDefault(t *testing.T, src, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + name + `="\$\{` + name + `:-([^}]*)\}"$`).FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("accept.sh sets no %s default", name)
	}
	return m[1]
}

// The JMAP row holds each store to JMAP_MIN_SHARE percent of its baseline:
// the operations are summed, the floor is rounded, a total at the floor
// passes and one below it does not, and a store the baseline does not name
// is never passed.
func TestTheJMAPRowIsHeldToTheBaselineFloor(t *testing.T) {
	raw, err := os.ReadFile("accept.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	fn := regexp.MustCompile(`(?ms)^jmap_floor\(\) \{.*?^\}`).FindString(src)
	if fn == "" {
		t.Fatal("accept.sh has no jmap_floor")
	}
	for _, tc := range []struct {
		name, base, share, dom, ops, want string
	}{
		{"at the floor", "a.test=1000 b.test=2000", "90", "b.test", "x=1000 y=800", "ok total=1800 baseline=2000 floor=1800"},
		{"one below", "a.test=1000 b.test=2000", "90", "b.test", "x=1000 y=799", "low total=1799 baseline=2000 floor=1800"},
		{"rounded floor", "a.test=1005", "90", "a.test", "x=904", "low total=904 baseline=1005 floor=905"},
		{"another share", "a.test=1000", "50", "a.test", "x=500", "ok total=500 baseline=1000 floor=500"},
		{"no baseline", "a.test=1000", "90", "c.test", "x=5000", "nobase total=5000"},
		{"a prefix is not the store", "a.test.1000", "90", "a.test", "x=5000", "nobase total=5000"},
	} {
		script := "JMAP_BASELINE='" + tc.base + "'\nJMAP_MIN_SHARE=" + tc.share + "\n" + fn + "\njmap_floor " + tc.dom + " '" + tc.ops + "'"
		out, err := exec.CommandContext(t.Context(), "bash", "-c", "set -Eeuo pipefail\n"+script).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", tc.name, err, out)
		}
		if got := strings.TrimSpace(string(out)); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The default baseline names a number for every store the JMAP step loads,
// and the share is a percentage.
func TestTheJMAPBaselineCoversEveryStore(t *testing.T) {
	raw, err := os.ReadFile("accept.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	base := " " + acceptDefault(t, src, "JMAP_BASELINE") + " "
	for _, spec := range strings.Fields(acceptDefault(t, src, "JMAP_RANGES")) {
		dom := strings.SplitN(spec, ":", 2)[0]
		if !regexp.MustCompile(` ` + regexp.QuoteMeta(dom) + `=[1-9][0-9]* `).MatchString(base) {
			t.Errorf("JMAP_BASELINE %q names no number for %s", base, dom)
		}
	}
	if share := acceptDefault(t, src, "JMAP_MIN_SHARE"); !regexp.MustCompile(`^([1-9][0-9]?|100)$`).MatchString(share) {
		t.Errorf("JMAP_MIN_SHARE %q is not a percentage", share)
	}
}

// A store's row passes only with the job succeeded, no errors, the full run
// time and the operations at the floor; each of the four alone fails it.
func TestTheJMAPRowNeedsAllFourConditions(t *testing.T) {
	raw, err := os.ReadFile("accept.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	var fns []string
	for _, name := range []string{"jmap_floor", "jmap_row"} {
		fn := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}`).FindString(src)
		if fn == "" {
			t.Fatalf("accept.sh has no %s", name)
		}
		fns = append(fns, fn)
	}
	for _, tc := range []struct {
		name, result, errors, ran, ops, want string
	}{
		{"all four", "succeeded", "0", "90.1", "x=1800", "ok total=1800 baseline=2000 floor=1800; ran 90.1s, 0 errors; x=1800"},
		{"below the floor", "succeeded", "0", "90.1", "x=1799", "fail low total=1799"},
		{"job failed", "failed", "0", "90.1", "x=1800", "fail ok total=1800"},
		{"errors", "succeeded", "2", "90.1", "x=1800", "fail ok total=1800"},
		{"short run", "succeeded", "0", "89.9", "x=1800", "fail ok total=1800"},
	} {
		script := "JMAP_BASELINE='b.test=2000'\nJMAP_MIN_SHARE=90\nJMAP_DURATION=90\n" + strings.Join(fns, "\n") +
			"\njmap_row b.test " + tc.result + " " + tc.errors + " " + tc.ran + " '" + tc.ops + "'"
		out, err := exec.CommandContext(t.Context(), "bash", "-c", "set -Eeuo pipefail\n"+script).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", tc.name, err, out)
		}
		if got := strings.TrimSpace(string(out)); !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: %q, want it to start %q", tc.name, got, tc.want)
		}
	}
}
