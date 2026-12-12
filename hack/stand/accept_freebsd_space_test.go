package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// acceptHelpers returns the named one-line or block helpers of
// accept-freebsd.sh, to be run on their own.
func acceptHelpers(t *testing.T, names ...string) string {
	t.Helper()
	raw, err := os.ReadFile("accept-freebsd.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	var out []string
	for _, name := range names {
		fn := regexp.MustCompile(`(?ms)^(# shellcheck [^\n]*\n)?` + name + `\(\) \{(.*?\}$|\n.*?^\})`).FindString(src)
		if fn == "" {
			t.Fatalf("accept-freebsd.sh has no %s", name)
		}
		out = append(out, fn)
	}
	return strings.Join(out, "\n")
}

func spaceLimitMB(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile("accept-freebsd.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^SPACE_LOSS_MAX_MB="\$\{ACCEPT_SPACE_LOSS_MAX_MB:-(\d+)\}"$`).FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("accept-freebsd.sh sets no SPACE_LOSS_MAX_MB")
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func runAcceptShell(t *testing.T, script string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{"-c", "set -Eeuo pipefail\n" + script, "test"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

// The space row is what the files under SCAN_DIRS grew by, from the sizes in
// the two lists: up to the threshold passes, over it fails, and a growth
// below zero passes, as a run may remove files.
func TestTheSpaceRowIsTheGrowthOfTheListedFiles(t *testing.T) {
	limit := spaceLimitMB(t)
	fns := acceptHelpers(t, "size_sum", "growth_bytes", "space_kept")
	const mb = 1048576
	dir := t.TempDir()
	write := func(name string, lines ...string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	row := func(size int, path string) string { return strconv.Itoa(size) + "\t" + path }
	before := write("before", row(500*mb, "/usr/local/a"), row(7, "/home/support/b c"), row(3, "/tmp/tab\tname"))
	for _, c := range []struct {
		name  string
		after []string
		want  string
	}{
		{"below the threshold", []string{row(500*mb+(limit-1)*mb, "/usr/local/a"), row(7, "/home/support/b c"), row(3, "/tmp/tab\tname")}, "ok"},
		{"at the threshold", []string{row(500*mb+limit*mb, "/usr/local/a"), row(7, "/home/support/b c"), row(3, "/tmp/tab\tname")}, "ok"},
		{"over the threshold", []string{row(500*mb+limit*mb+1, "/usr/local/a"), row(7, "/home/support/b c"), row(3, "/tmp/tab\tname")}, "fail"},
		{"below zero", []string{row(100*mb, "/usr/local/a")}, "ok"},
		{"a path with a blank and a tab grows", []string{row(500*mb, "/usr/local/a"), row(7+limit*mb+1, "/home/support/b c"), row(3, "/tmp/tab\tname")}, "fail"},
	} {
		t.Run(c.name, func(t *testing.T) {
			after := write("after", c.after...)
			got := strings.TrimSpace(runAcceptShell(t, fns+"\nspace_kept \"$(growth_bytes \"$1\" \"$2\")\" "+strconv.Itoa(limit), before, after))
			if got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
		})
	}
}

// The list carries the size first and the whole path after it; a link counts
// its own size; the output directory is left out; a file gone between find
// and stat leaves no line, empty or not, and does not end the run.
func TestTheFileListCarriesSizes(t *testing.T) {
	if _, err := exec.LookPath("stat"); err != nil {
		t.Skip("no stat")
	}
	if out, err := exec.CommandContext(t.Context(), "stat", "-f", "%z", ".").CombinedOutput(); err != nil {
		t.Skipf("stat is not the BSD one the host has: %s", out)
	}
	fns := acceptHelpers(t, "list_sizes")
	dir := t.TempDir()
	d := filepath.Join(dir, "d")
	out := filepath.Join(d, "out")
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"a": "0123456789", "b c": "abcde", "tab\tname": "xyz", "gone": "12", "out/report": "r"}
	for n, body := range files {
		if err := os.WriteFile(filepath.Join(d, n), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(d, "a")
	if err := os.Symlink(target, filepath.Join(d, "link")); err != nil {
		t.Fatal(err)
	}
	// A stat in front of the real one removes "gone" first, so the file find
	// saw is not there when stat comes to it, and ends with an empty line.
	shim := filepath.Join(dir, "bin")
	if err := os.MkdirAll(shim, 0o700); err != nil {
		t.Fatal(err)
	}
	real, _ := exec.LookPath("stat")
	if err := os.WriteFile(filepath.Join(shim, "stat"), []byte("#!/bin/sh\nrm -f '"+filepath.Join(d, "gone")+"'\n"+real+" \"$@\"\nrc=$?\necho\nexit $rc\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	got := runAcceptShell(t, "export PATH=\""+shim+":$PATH\"\nOUT=\"$2\"\n"+fns+"\nlist_sizes \"$1\"", d, out)
	want := []string{
		"10\t" + filepath.Join(d, "a"),
		"5\t" + filepath.Join(d, "b c"),
		strconv.Itoa(len(target)) + "\t" + filepath.Join(d, "link"),
		"3\t" + filepath.Join(d, "tab\tname"),
	}
	if got != strings.Join(want, "\n")+"\n" {
		t.Errorf("list:\n%q\nwant:\n%q", got, strings.Join(want, "\n")+"\n")
	}
}

// New files are found by path, a path with a blank or a tab included, and a
// size that changed is not a new file.
func TestNewFilesAreFoundByPath(t *testing.T) {
	fns := acceptHelpers(t, "list_paths", "new_paths")
	dir := t.TempDir()
	b := filepath.Join(dir, "b")
	a := filepath.Join(dir, "a")
	if err := os.WriteFile(b, []byte("1\t/x/a\n2\t/x/b c\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a, []byte("9\t/x/a\n2\t/x/b c\n4\t/x/t\tn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runAcceptShell(t, fns+"\nnew_paths \"$1\" \"$2\"", b, a); got != "/x/t\tn\n" {
		t.Errorf("new paths %q, want only the tab one", got)
	}
}

// The port copy is removed with rm -rf, so the run refuses one that is the
// owner's port however it is spelled, inside it or around it, a link, or a
// directory the run did not make; its own earlier copy is accepted.
func TestThePortCopyIsNeverThePort(t *testing.T) {
	fns := acceptHelpers(t, "real_path", "copy_refused")
	root := t.TempDir()
	port := filepath.Join(root, "mail", "yarilo")
	if err := os.MkdirAll(port, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "mail", "link")
	if err := os.Symlink(port, link); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(root, "mail", "foreign")
	ours := filepath.Join(root, "mail", "ours")
	for _, d := range []string{foreign, ours} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ours, ".accept-freebsd-copy"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, copy string
		refused    bool
	}{
		{"the port", port, true},
		{"the port with a trailing slash", port + "/", true},
		{"the port by a relative path", "mail/../mail/yarilo", true},
		{"a link to the port", link, true},
		{"inside the port", filepath.Join(port, "work"), true},
		{"around the port", filepath.Join(root, "mail"), true},
		{"a directory the run did not make", foreign, true},
		{"the run's own earlier copy", ours, false},
		{"a new directory", filepath.Join(root, "mail", "yarilo-accept"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			why := strings.TrimSpace(runAcceptShell(t, fns+"\ncd \""+root+"\"\ncopy_refused \"$1\" \"$2\"", c.copy, port))
			if (why != "") != c.refused {
				t.Errorf("refused %q, want refused %v", why, c.refused)
			}
		})
	}
}

// Cleanup removes no new file inside the owner's port, however the port is
// reached; a new file elsewhere in the ports tree is still removed.
func TestCleanupLeavesTheOwnersPort(t *testing.T) {
	fns := acceptHelpers(t, "real_path", "outside_port")
	root := t.TempDir()
	port := filepath.Join(root, "mail", "yarilo")
	if err := os.MkdirAll(filepath.Join(port, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "distfiles", "yarilo", "x.tar.gz")
	in := strings.Join([]string{
		filepath.Join(port, "Makefile.local"),
		filepath.Join(port, "files", "patch-new"),
		filepath.Join(root, "mail", "..", "mail", "yarilo", "added"),
		other,
	}, "\n") + "\n"
	inFile := filepath.Join(root, "in")
	if err := os.WriteFile(inFile, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(runAcceptShell(t, fns+"\noutside_port \"$1/\" < \"$2\"", port, inFile))
	if got != other {
		t.Errorf("removable %q, want only %q", got, other)
	}
}
